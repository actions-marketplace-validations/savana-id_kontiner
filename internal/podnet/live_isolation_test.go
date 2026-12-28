package podnet

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// nsRunner runs every host command inside the given network namespace PID.
// Its user namespace must already be the current process's (via unshare -Ur).
type nsRunner struct {
	pid int
}

func (r nsRunner) Run(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	full := append([]string{"--net=/proc/" + strconv.Itoa(r.pid) + "/ns/net", "--", name}, args...)
	cmd := exec.CommandContext(ctx, "nsenter", full...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("nsenter(%d) %s %v: %w: %s", r.pid, name, args, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func spawnNetNS(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("unshare", "--net", "--", "sleep", "120")
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn netns: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	// Wait until the child has its own netns.
	self, _ := os.Readlink("/proc/self/ns/net")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", pid))
		if err == nil && got != "" && got != self {
			_ = runInNS(pid, "ip", "link", "set", "lo", "up")
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child %d did not enter new netns", pid)
	return 0
}

func runInNS(pid int, name string, args ...string) error {
	_, err := (nsRunner{pid: pid}).Run(context.Background(), "", name, args...)
	return err
}

func mustRunInNS(t *testing.T, pid int, name string, args ...string) {
	t.Helper()
	if err := runInNS(pid, name, args...); err != nil {
		t.Fatal(err)
	}
}

// runTCP executes a short Python script inside pid's netns (avoids Go
// OS-thread netns switching complexity).
func runTCP(pid int, timeout time.Duration, py string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nsenter", "--net=/proc/"+strconv.Itoa(pid)+"/ns/net", "--", "python3", "-c", py)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func startServer(t *testing.T, pid int, port int, reply string) {
	t.Helper()
	py := fmt.Sprintf(`
import socket, sys
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("0.0.0.0", %d))
s.listen(32)
print("READY", flush=True)
while True:
    c, addr = s.accept()
    try:
        data = c.recv(64)
        c.sendall(%q.encode())
    except Exception:
        pass
    finally:
        c.close()
`, port, reply)
	cmd := exec.Command("nsenter", "--net=/proc/"+strconv.Itoa(pid)+"/ns/net", "--", "python3", "-u", "-c", py)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	buf := make([]byte, 16)
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAtLeast(stdout, buf, 5)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil || !strings.HasPrefix(string(buf), "READY") {
			t.Fatalf("server pid=%d port=%d failed to start: %q %v", pid, port, string(buf), err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("server pid=%d port=%d timed out", pid, port)
	}
}

func tryConnect(pid int, dstIP string, dstPort, srcPort int, wantReply string) error {
	bindLine := ""
	if srcPort > 0 {
		bindLine = fmt.Sprintf(`s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(("0.0.0.0", %d))`, srcPort)
	}
	py := fmt.Sprintf(`
import socket
s = socket.socket()
s.settimeout(1.2)
%s
s.connect((%q, %d))
s.sendall(b"hi")
print(s.recv(64).decode(), end="")
s.close()
`, bindLine, dstIP, dstPort)
	out, err := runTCP(pid, 3*time.Second, py)
	if err != nil {
		return fmt.Errorf("%v (%s)", err, out)
	}
	if wantReply != "" && out != wantReply {
		return fmt.Errorf("got reply %q, want %q", out, wantReply)
	}
	return nil
}

func TestLiveTwoWorkerIsolation(t *testing.T) {
	const innerEnv = "KONTINER_LIVE_ISO_INNER"
	if os.Getenv(innerEnv) != "1" {
		if _, err := exec.LookPath("unshare"); err != nil {
			t.Skip("no unshare")
		}
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("no python3")
		}
		if _, err := exec.LookPath("nft"); err != nil {
			t.Skip("no nft")
		}
		if err := exec.Command("unshare", "-Urn", "--", "sh", "-c", "ip link set lo up && nft list tables").Run(); err != nil {
			t.Skipf("unprivileged network namespace + nft unavailable: %v", err)
		}
		cmd := exec.Command("unshare", "-Ur", "--", os.Args[0], "-test.run", "^TestLiveTwoWorkerIsolation$", "-test.v", "-test.count=1")
		cmd.Env = append(os.Environ(), innerEnv+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("live isolation test failed:\n%s\n%v", out, err)
		}
		t.Log(string(out))
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Two worker network namespaces connected by a direct veth pair.
	wA := spawnNetNS(t)
	wB := spawnNetNS(t)
	mustRunInNS(t, wA, "sysctl", "-q", "-w", "net.ipv4.ip_forward=1")
	mustRunInNS(t, wB, "sysctl", "-q", "-w", "net.ipv4.ip_forward=1")
	// Create worker link in wA and move one end into wB.
	mustRunInNS(t, wA, "ip", "link", "add", "eth0", "type", "veth", "peer", "name", "ethb")
	mustRunInNS(t, wA, "ip", "link", "set", "ethb", "netns", strconv.Itoa(wB))
	mustRunInNS(t, wB, "ip", "link", "set", "ethb", "name", "eth0")
	mustRunInNS(t, wA, "ip", "addr", "add", "192.168.50.1/24", "dev", "eth0")
	mustRunInNS(t, wA, "ip", "link", "set", "eth0", "up")
	mustRunInNS(t, wB, "ip", "addr", "add", "192.168.50.2/24", "dev", "eth0")
	mustRunInNS(t, wB, "ip", "link", "set", "eth0", "up")

	newNet := func(pid int) *Network {
		n, err := New(ctx, Options{
			Dir:        t.TempDir(),
			HookBinary: "/bin/true",
			Runner:     nsRunner{pid: pid},
			ListenDNS: func(addr string) (net.PacketConn, error) {
				return net.ListenPacket("udp4", "127.0.0.1:0")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	netA := newNet(wA)
	netB := newNet(wB)

	planA := Plan{
		ClusterCIDR: "10.88.0.0/16",
		Subnet:      "10.88.1.0/24",
		Peers:       []Peer{{Node: "b", Address: "192.168.50.2", Subnet: "10.88.2.0/24"}},
	}
	planB := Plan{
		ClusterCIDR: "10.88.0.0/16",
		Subnet:      "10.88.2.0/24",
		Peers:       []Peer{{Node: "a", Address: "192.168.50.1", Subnet: "10.88.1.0/24"}},
	}
	if err := netA.Apply(ctx, planA); err != nil {
		t.Fatal(err)
	}
	if err := netB.Apply(ctx, planB); err != nil {
		t.Fatal(err)
	}

	// Attach helper wires a real netns onto the worker's bridge using the
	// exact Attachment produced by Network.Attach.
	attachInst := func(workerPID int, n *Network, id, box string) (int, Attachment) {
		att, err := n.Attach(id, box, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		instPID := spawnNetNS(t)
		peer := "kp" + strings.TrimPrefix(att.HostVeth, "kv")
		mustRunInNS(t, workerPID, "ip", "link", "add", att.HostVeth, "type", "veth", "peer", "name", peer, "address", hardwareAddr(att.IP.Addr()))
		mustRunInNS(t, workerPID, "ip", "link", "set", att.HostVeth, "master", Bridge, "up")
		mustRunInNS(t, workerPID, "ip", "link", "set", peer, "netns", strconv.Itoa(instPID))
		mustRunInNS(t, instPID, "ip", "link", "set", peer, "name", "eth0")
		mustRunInNS(t, instPID, "ip", "addr", "add", att.IP.String(), "dev", "eth0")
		mustRunInNS(t, instPID, "ip", "link", "set", "eth0", "up")
		mustRunInNS(t, instPID, "ip", "route", "add", "default", "via", att.Gateway.String())
		return instPID, att
	}

	// Worker A instances: portal-1 (.1.2), portal-same (.1.3), prom-local (.1.4)
	portal1PID, portal1 := attachInst(wA, netA, "portal-1", "portal")
	portalSamePID, portalSame := attachInst(wA, netA, "portal-same", "portal")
	promLocalPID, promLocal := attachInst(wA, netA, "prom-local", "monitoring")

	// Worker B instances: prom-remote (.2.2), portal-remote (.2.3), open-remote (.2.4), shop-remote (.2.5)
	promRemotePID, promRemote := attachInst(wB, netB, "prom-remote", "monitoring")
	portalRemotePID, portalRemote := attachInst(wB, netB, "portal-remote", "portal")
	openRemotePID, openRemote := attachInst(wB, netB, "open-remote", "shared")
	ingressBackendPID, ingressBackend := attachInst(wB, netB, "ing-backend", "web")
	_, shopRemote := attachInst(wB, netB, "shop-remote", "shop")

	// Build consistent plan v1 for both workers.
	boxes := map[string][]string{
		"portal":     {portal1.IP.Addr().String(), portalSame.IP.Addr().String(), portalRemote.IP.Addr().String()},
		"monitoring": {promLocal.IP.Addr().String(), promRemote.IP.Addr().String()},
		"shared":     {openRemote.IP.Addr().String()},
		"web":        {ingressBackend.IP.Addr().String()},
		"shop":       {shopRemote.IP.Addr().String()},
	}
	shared := []SharedService{
		{Box: "monitoring", Service: "prometheus", Port: 9090, Clients: []string{"portal"},
			Addresses: []string{promLocal.IP.Addr().String(), promRemote.IP.Addr().String()},
			Ready:     []string{promLocal.IP.Addr().String(), promRemote.IP.Addr().String()}},
		{Box: "shared", Service: "cache", Port: 6379, Clients: []string{AllBoxes},
			Addresses: []string{openRemote.IP.Addr().String()},
			Ready:     []string{openRemote.IP.Addr().String()}},
	}
	ingress := &IngressAccess{
		Sources:  []string{portal1.IP.Addr().String()},
		Backends: []string{ingressBackend.IP.Addr().String() + ":8080"},
	}
	planA.Boxes, planA.Shared, planA.Ingress = boxes, shared, ingress
	planB.Boxes, planB.Shared, planB.Ingress = boxes, shared, ingress
	if err := netA.Apply(ctx, planA); err != nil {
		t.Fatal(err)
	}
	if err := netB.Apply(ctx, planB); err != nil {
		t.Fatal(err)
	}

	// Start TCP servers.
	startServer(t, promLocalPID, 9090, "prom-local")
	startServer(t, promRemotePID, 9090, "prom-remote")
	startServer(t, openRemotePID, 6379, "open-remote")
	startServer(t, portal1PID, 8080, "portal-1")
	startServer(t, portalSamePID, 8080, "portal-same")
	startServer(t, portalRemotePID, 8080, "portal-remote")
	startServer(t, ingressBackendPID, 8080, "ing-backend")

	// 1. Legitimate traffic works (including replies over bridge and inet).
	if err := tryConnect(portal1PID, promRemote.IP.Addr().String(), 9090, 0, "prom-remote"); err != nil {
		t.Fatalf("portal-1 -> prom-remote:9090 failed: %v", err)
	}
	if err := tryConnect(portal1PID, promLocal.IP.Addr().String(), 9090, 0, "prom-local"); err != nil {
		t.Fatalf("portal-1 -> prom-local:9090 (bridge) failed: %v", err)
	}
	if err := tryConnect(portal1PID, openRemote.IP.Addr().String(), 6379, 0, "open-remote"); err != nil {
		t.Fatalf("portal-1 -> open-remote:6379 failed: %v", err)
	}
	if err := tryConnect(portal1PID, portalRemote.IP.Addr().String(), 8080, 0, "portal-remote"); err != nil {
		t.Fatalf("portal-1 -> portal-remote:8080 failed: %v", err)
	}
	if err := tryConnect(portal1PID, portalSame.IP.Addr().String(), 8080, 0, "portal-same"); err != nil {
		t.Fatalf("portal-1 -> portal-same:8080 (bridge) failed: %v", err)
	}
	if err := tryConnect(portal1PID, ingressBackend.IP.Addr().String(), 8080, 0, "ing-backend"); err != nil {
		t.Fatalf("ingress src -> backend:8080 failed: %v", err)
	}

	// 2. Finding 3: reverse-direction NEW connections using service source port MUST fail!
	if err := tryConnect(promRemotePID, portal1.IP.Addr().String(), 8080, 9090, ""); err == nil {
		t.Fatal("FINDING 3: prom-remote (sport 9090) opened NEW connection to portal-1:8080 across workers")
	}
	if err := tryConnect(promLocalPID, portal1.IP.Addr().String(), 8080, 9090, ""); err == nil {
		t.Fatal("FINDING 3: prom-local (sport 9090) opened NEW connection to portal-1:8080 on bridge")
	}
	if err := tryConnect(openRemotePID, portal1.IP.Addr().String(), 8080, 6379, ""); err == nil {
		t.Fatal("FINDING 3: open-remote (sport 6379) opened NEW connection to portal-1:8080")
	}
	if err := tryConnect(ingressBackendPID, portal1.IP.Addr().String(), 8080, 8080, ""); err == nil {
		t.Fatal("FINDING 3: ingress backend (sport 8080) opened NEW connection to ingress src:8080")
	}

	// 3. Finding 2: IP reuse across workers while BOTH plans lag behind!
	if err := netA.Detach(ctx, "portal-1"); err != nil {
		t.Fatal(err)
	}
	// Replace portal-1 with other-1 on worker A, reusing the exact same IP 10.88.1.2!
	other1PID, other1 := attachInst(wA, netA, "other-1", "other")
	if other1.IP.Addr() != portal1.IP.Addr() {
		t.Fatalf("expected IP reuse: got %s, want %s", other1.IP.Addr(), portal1.IP.Addr())
	}
	startServer(t, other1PID, 8080, "other-1")

	// Note: neither netA nor netB received a new plan! netB still thinks 10.88.1.2 is portal.
	if err := tryConnect(other1PID, promRemote.IP.Addr().String(), 9090, 0, ""); err == nil {
		t.Fatal("FINDING 2: other-1 (reused portal IP) reached prom-remote:9090 with stale plan")
	}
	if err := tryConnect(other1PID, promLocal.IP.Addr().String(), 9090, 0, ""); err == nil {
		t.Fatal("FINDING 2: other-1 (reused portal IP) reached prom-local:9090 on bridge")
	}
	if err := tryConnect(other1PID, portalRemote.IP.Addr().String(), 8080, 0, ""); err == nil {
		t.Fatal("FINDING 2: other-1 (reused portal IP) reached portal-remote:8080")
	}
	if err := tryConnect(other1PID, portalSame.IP.Addr().String(), 8080, 0, ""); err == nil {
		t.Fatal("FINDING 2: other-1 (reused portal IP) reached portal-same:8080")
	}
	if err := tryConnect(portalRemotePID, other1.IP.Addr().String(), 8080, 0, ""); err == nil {
		t.Fatal("FINDING 2: portal-remote reached other-1 (reused portal IP) with stale plan on wB")
	}
	if err := tryConnect(portalSamePID, other1.IP.Addr().String(), 8080, 0, ""); err == nil {
		t.Fatal("FINDING 2: portal-same reached other-1 (reused portal IP) on bridge")
	}
	if err := tryConnect(other1PID, ingressBackend.IP.Addr().String(), 8080, 0, ""); err == nil {
		t.Fatal("FINDING 2: other-1 (reused ingress IP) reached ingress backend:8080")
	}
	// shared_open is for every Box, so other-1 can reach it.
	if err := tryConnect(other1PID, openRemote.IP.Addr().String(), 6379, 0, "open-remote"); err != nil {
		t.Fatalf("other-1 -> open-remote:6379 failed: %v", err)
	}
	// Remaining portal instances keep working!
	if err := tryConnect(portalSamePID, promRemote.IP.Addr().String(), 9090, 0, "prom-remote"); err != nil {
		t.Fatalf("portal-same -> prom-remote:9090 failed after sibling reuse: %v", err)
	}
	if err := tryConnect(portalSamePID, promLocal.IP.Addr().String(), 9090, 0, "prom-local"); err != nil {
		t.Fatalf("portal-same -> prom-local:9090 failed after sibling reuse: %v", err)
	}

	// 4. Reverse reuse: shared service IP on worker B reused by Box other while worker A's plan is stale!
	if err := netB.Detach(ctx, "prom-remote"); err != nil {
		t.Fatal(err)
	}
	other2PID, other2 := attachInst(wB, netB, "other-2", "other")
	if other2.IP.Addr() != promRemote.IP.Addr() {
		t.Fatalf("expected IP reuse on wB: got %s, want %s", other2.IP.Addr(), promRemote.IP.Addr())
	}
	startServer(t, other2PID, 9090, "other-2")
	if err := tryConnect(portalSamePID, other2.IP.Addr().String(), 9090, 0, ""); err == nil {
		t.Fatal("FINDING 2: portal-same reached other-2 (reused prom-remote IP) with stale plan on wA")
	}
	t.Log("ALL LIVE TWO-WORKER ISOLATION CHECKS PASSED")
}
