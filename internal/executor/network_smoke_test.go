package executor

// Real instance-network smoke test (KON-3.4/3.5 acceptance). Needs root,
// runc, nft, nsenter, and unshare; runs only when asked:
//
//	sudo KONTINER_RUNC_SMOKE=1 KONTINER_SMOKE_DIR=/mnt/btrfs/smoke \
//	    go test ./internal/executor -run TestNetworkSmoke -v
//
// It re-runs itself in a private network namespace, so the bridge,
// firewall, and NodePorts it creates never touch the host's (or a running
// worker's kontiner0).

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/podnet"
)

const netSmokeInner = "KONTINER_NET_SMOKE_INNER"

func TestNetworkSmoke(t *testing.T) {
	if os.Getenv(netSmokeInner) != "1" {
		if os.Getenv("KONTINER_RUNC_SMOKE") != "1" {
			t.Skip("set KONTINER_RUNC_SMOKE=1 (as root, with runc, nft, nsenter) to run the real network smoke test")
		}
		// Built out here: the private namespace has no network for modules.
		kt := buildKT(t)
		cmd := exec.Command("unshare", "--net", "--", os.Args[0], "-test.run", "^TestNetworkSmoke$", "-test.v", "-test.count=1")
		cmd.Env = append(os.Environ(), netSmokeInner+"=1", "KONTINER_NET_SMOKE_KT="+kt)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("network smoke (in a private network namespace): %v", err)
		}
		return
	}
	// In the private namespace: the loopback the test registry uses.
	if out, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Fatalf("lo up: %v %s", err, out)
	}
	env := newSmokeEnv(t)
	kt := os.Getenv("KONTINER_NET_SMOKE_KT")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pn, err := podnet.New(ctx, podnet.Options{Dir: filepath.Join(env.dir, "net"), HookBinary: kt, Log: env.log})
	if err != nil {
		t.Fatal(err)
	}
	plan := podnet.Plan{ClusterCIDR: "10.88.0.0/16", Subnet: "10.88.5.0/24"}
	if err := pn.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg
	cfg.Net = pn
	e := New(cfg)
	t.Cleanup(func() {
		for _, st := range e.Instances() {
			_ = e.Stop(context.Background(), st.InstanceID)
		}
		for _, st := range e.Instances() {
			waitPhaseLong(t, e, st.InstanceID, instance.PhaseStopped, instance.PhaseFailed)
		}
	})

	start := func(id, box string) (ip string, pid int) {
		a := master.Assignment{Box: box, Workload: "app",
			Assignment: cluster.Assignment{InstanceID: id, ImageDigest: env.digest, Resources: cluster.Resources{CPUMillis: 250, MemBytes: 64 << 20}},
			Image:      env.host + "/smoke/app:1",
			Spec: manifest.WorkloadSpec{Image: env.host + "/smoke/app:1", Replicas: 1,
				Resources: manifest.Resources{Limits: manifest.ResourceList{CPU: "500m", PIDs: 128}},
				Readiness: &manifest.Probe{Path: "/healthz", Port: 8080}},
		}
		if err := e.Start(ctx, a); err != nil {
			t.Fatal(err)
		}
		st := waitPhaseLong(t, e, id, instance.PhaseReady, instance.PhaseFailed)
		if st.Phase != instance.PhaseReady {
			t.Fatalf("%s: %+v\nlogs:\n%s", id, st, tailLogs(env.dir, id))
		}
		state, err := env.rc.State(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return st.IP, state.Pid
	}
	ipA, pidA := start("net-a", "smoke")
	ipB, _ := start("net-b", "smoke")
	ipC, pidC := start("net-c", "other") // same bridge, another Box
	t.Logf("instances: net-a %s, net-b %s (Box smoke), net-c %s (Box other)", ipA, ipB, ipC)
	if ipA != "10.88.5.2" || ipB != "10.88.5.3" {
		t.Errorf("addresses %s %s, want the first two of 10.88.5.0/24", ipA, ipB)
	}

	// resolv.conf inside the container points at the bridge.
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/root/etc/resolv.conf", pidA)); err != nil || !strings.Contains(string(b), "nameserver 10.88.5.1") {
		t.Errorf("container resolv.conf: %q %v", b, err)
	}

	get := func(dial func(ctx context.Context, network, addr string) (net.Conn, error), url string) (string, error) {
		c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: dial}}
		resp, err := c.Get(url)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b), nil
	}
	fromA := dialInNetns(pidA)

	fromC := dialInNetns(pidC)
	// Same Box: open. Another Box, even on the same bridge: closed.
	if body, err := get(fromA, "http://"+ipB+":8080/healthz"); err != nil || body != "ok" {
		t.Errorf("net-a -> net-b (same Box): %q %v", body, err)
	}
	if _, err := get(fromC, "http://"+ipB+":8080/healthz"); err == nil {
		t.Error("net-c (Box other) reached net-b (Box smoke)")
	}
	if _, err := get(fromA, "http://"+ipC+":8080/healthz"); err == nil {
		t.Error("net-a (Box smoke) reached net-c (Box other)")
	}
	// Host to instance: closed.
	if _, err := get((&net.Dialer{}).DialContext, "http://"+ipB+":8080/healthz"); err == nil {
		t.Error("the host reached an instance directly; the firewall should drop it")
	}
	// Host to instance with the NodePort proxy's mark: open.
	if body, err := get(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return markedDialer().DialContext(ctx, network, addr)
	},
		"http://"+ipB+":8080/healthz"); err != nil || body != "ok" {
		t.Errorf("marked host -> net-b: %q %v", body, err)
	}

	// Names and NodePort, as the master would send them.
	plan.Names = map[string][]string{"app.smoke": {ipA, ipB}, "app.other": {ipC}}
	plan.NodePorts = []podnet.NodePort{{Port: 30080, Box: "smoke", Service: "app", Endpoints: []string{ipA + ":8080", ipB + ":8080"}}}
	if err := pn.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if ips := dnsLookup(t, fromA, "10.88.5.1:53", "app.smoke"); strings.Join(ips, ",") != ipA+","+ipB {
		t.Errorf("app.smoke from net-a resolves to %v", ips)
	}
	if ips := dnsLookup(t, fromA, "10.88.5.1:53", "app.smoke.kontiner.internal"); len(ips) != 2 {
		t.Errorf("app.smoke.kontiner.internal resolves to %v", ips)
	}
	if ips := dnsLookup(t, fromA, "10.88.5.1:53", "app.kontiner.internal"); len(ips) != 2 {
		t.Errorf("short name app (own Box) resolves to %v", ips)
	}
	if ips := dnsLookup(t, fromC, "10.88.5.1:53", "app.smoke.kontiner.internal"); len(ips) != 0 {
		t.Errorf("Box other resolved Box smoke's name: %v", ips)
	}
	if ips := dnsLookup(t, fromC, "10.88.5.1:53", "app.kontiner.internal"); strings.Join(ips, ",") != ipC {
		t.Errorf("Box other's short name app resolves to %v, want only its own %s", ips, ipC)
	}
	for i := 0; i < 4; i++ {
		if body, err := get((&net.Dialer{}).DialContext, "http://127.0.0.1:30080/healthz"); err != nil || body != "ok" {
			t.Errorf("NodePort 30080 from the host: %q %v", body, err)
		}
	}

	// Teardown removes the link and frees the address.
	_ = e.Stop(ctx, "net-b")
	waitPhaseLong(t, e, "net-b", instance.PhaseStopped, instance.PhaseFailed)
	if out, err := exec.Command("ip", "link", "show", podnet.VethName("net-b")).CombinedOutput(); err == nil {
		t.Errorf("veth of a stopped instance left: %s", out)
	}
	if ip, ok := pn.IP("net-b"); ok {
		t.Errorf("address %s still leased after stop", ip)
	}
}

// buildKT builds the kt binary runc runs as the network hook.
func buildKT(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "kt-hook-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	out := filepath.Join(dir, "kt")
	cmd := exec.Command("go", "build", "-o", out, "github.com/savana-id/kontiner/cmd/kt")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build kt: %v\n%s", err, b)
	}
	return out
}

func markedDialer() *net.Dialer {
	return &net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		var serr error
		_ = rc.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_MARK, podnet.ProxyMark)
		})
		return serr
	}}
}

// dnsLookup asks server for name's A records over dial.
func dnsLookup(t *testing.T, dial func(ctx context.Context, network, addr string) (net.Conn, error), server, name string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := dial(ctx, "udp", server)
	if err != nil {
		t.Fatalf("dns dial: %v", err)
	}
	defer c.Close()
	q := []byte{0xbe, 0xef, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, l := range strings.Split(name, ".") {
		q = append(q, byte(len(l)))
		q = append(q, l...)
	}
	q = append(q, 0, 0, 1, 0, 1)
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(q); err != nil {
		t.Fatalf("dns write: %v", err)
	}
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("dns read: %v", err)
	}
	r := buf[:n]
	var ips []string
	for i, off := 0, len(q); i < int(binary.BigEndian.Uint16(r[6:])); i++ {
		off += 12 // name pointer, type, class, ttl, rdlength
		ips = append(ips, netip.AddrFrom4([4]byte(r[off:off+4])).String())
		off += 4
	}
	return ips
}
