package podnet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"sort"
	"strings"
)

// Bridge is the worker's instance bridge.
const Bridge = "kontiner0"

// ProxyMark is the packet mark of NodePort proxy connections: the firewall
// lets them (and only them) open connections from the host to instances.
const ProxyMark = 0x4b4e

// routeProto tags the routes to other workers' subnets, so stale ones can
// be found and removed without touching anyone else's routes.
const routeProto = "201"

// Runner runs a host command (ip, nft, nsenter); stdin may be nil.
type Runner interface {
	Run(ctx context.Context, stdin string, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands on the host.
type ExecRunner struct{}

// Run runs name with args and returns its output; a failure includes stderr.
func (ExecRunner) Run(ctx context.Context, stdin string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Firewall is what the kontiner tables enforce.
type Firewall struct {
	ClusterCIDR string
	Subnet      string              // this worker's
	Peers       []string            // other workers' addresses
	Boxes       map[string][]string // Box -> its instances' addresses, cluster-wide
}

// key identifies a firewall, so an unchanged one is not reloaded.
func (f Firewall) key() string { return Ruleset(f) }

// Ruleset is the nftables tables that isolate instances. Applying it
// replaces both tables in one transaction.
//
//   - an instance reaches only instances of its own Box: on this worker
//     (the bridge table filters frames between bridge ports) and on others
//     (the inet table filters routed packets);
//   - other workers reach this worker's instances (NodePort proxy hops);
//   - instances reach other networks through masquerade;
//   - nothing else opens connections to instances: not this host (except
//     the marked NodePort proxy), not other networks.
func Ruleset(f Firewall) string {
	peers := append([]string(nil), f.Peers...)
	sort.Strings(peers)
	boxes := make([]string, 0, len(f.Boxes))
	for b, ips := range f.Boxes {
		if len(ips) > 0 {
			boxes = append(boxes, b)
		}
	}
	sort.Strings(boxes)
	var sets, sameBox strings.Builder
	for i, b := range boxes {
		ips := append([]string(nil), f.Boxes[b]...)
		sort.Strings(ips)
		ips = slices.Compact(ips)
		fmt.Fprintf(&sets, "\tset box%d {\n\t\ttype ipv4_addr\n\t\tcomment \"box %s\"\n\t\telements = { %s }\n\t}\n", i, b, strings.Join(ips, ", "))
		fmt.Fprintf(&sameBox, "\t\tip saddr @box%d ip daddr @box%d accept\n", i, i)
	}
	elements := ""
	if len(peers) > 0 {
		elements = "\n\t\telements = { " + strings.Join(peers, ", ") + " }"
	}
	c := f.ClusterCIDR
	return fmt.Sprintf(`table inet kontiner
delete table inet kontiner
table inet kontiner {
	set peers {
		type ipv4_addr%[4]s
	}
%[5]s	chain forward {
		type filter hook forward priority filter; policy accept;
		ip daddr %[1]s ct state established,related accept
		ip saddr @peers ip daddr %[2]s accept
%[6]s		ip daddr %[1]s drop
	}
	chain output {
		type filter hook output priority filter; policy accept;
		ip daddr %[1]s ct state established,related accept
		fib daddr type local accept
		meta mark %[3]d ip daddr %[1]s accept
		ip daddr %[1]s drop
	}
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr %[1]s ip daddr != %[1]s masquerade
	}
}
table bridge kontiner
delete table bridge kontiner
table bridge kontiner {
%[5]s	chain forward {
		type filter hook forward priority filter; policy accept;
		ether type ip6 drop
%[6]s		ip saddr %[1]s ip daddr %[1]s drop
	}
}
`, c, f.Subnet, ProxyMark, elements, sets.String(), sameBox.String())
}

// applyHost brings the bridge and routes in line with p.
func applyHost(ctx context.Context, r Runner, p Plan) error {
	subnet := netip.MustParsePrefix(p.Subnet)
	gw := netip.PrefixFrom(Gateway(subnet), subnet.Bits())
	if _, err := r.Run(ctx, "", "ip", "link", "show", Bridge); err != nil {
		if _, err := r.Run(ctx, "", "ip", "link", "add", Bridge, "type", "bridge"); err != nil {
			return err
		}
	}
	if _, err := r.Run(ctx, "", "ip", "addr", "replace", gw.String(), "dev", Bridge); err != nil {
		return err
	}
	if _, err := r.Run(ctx, "", "ip", "link", "set", Bridge, "up"); err != nil {
		return err
	}
	want := map[string]string{}
	for _, peer := range p.Peers {
		want[peer.Subnet] = peer.Address
	}
	if err := syncRoutes(ctx, r, want); err != nil {
		return err
	}
	return allowThroughDocker(ctx, r, p.ClusterCIDR)
}

// applyFirewall loads f, replacing the kontiner tables.
func applyFirewall(ctx context.Context, r Runner, f Firewall) error {
	if _, err := r.Run(ctx, Ruleset(f), "nft", "-f", "-"); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	return nil
}

// allowThroughDocker lets instance traffic through Docker's iptables
// FORWARD chain (policy DROP) on hosts that run Docker, using the
// DOCKER-USER chain Docker leaves for this. Every base chain must accept a
// packet, so the kontiner table still decides what reaches instances.
func allowThroughDocker(ctx context.Context, r Runner, clusterCIDR string) error {
	if _, err := r.Run(ctx, "", "iptables", "-n", "-L", "DOCKER-USER"); err != nil {
		return nil // no Docker (or no iptables): nothing to do
	}
	for _, rule := range [][]string{{"-s", clusterCIDR, "-j", "ACCEPT"}, {"-d", clusterCIDR, "-j", "ACCEPT"}} {
		if _, err := r.Run(ctx, "", "iptables", append([]string{"-C", "DOCKER-USER"}, rule...)...); err == nil {
			continue
		}
		if _, err := r.Run(ctx, "", "iptables", append([]string{"-I", "DOCKER-USER"}, rule...)...); err != nil {
			return fmt.Errorf("allow instance traffic through Docker's FORWARD chain: %w", err)
		}
	}
	return nil
}

// syncRoutes routes each peer subnet via its worker and removes the routes
// this agent added for subnets no longer in the plan.
func syncRoutes(ctx context.Context, r Runner, want map[string]string) error {
	out, err := r.Run(ctx, "", "ip", "-j", "route", "show", "proto", routeProto)
	if err != nil {
		return err
	}
	var have []struct {
		Dst     string `json:"dst"`
		Gateway string `json:"gateway"`
	}
	if len(strings.TrimSpace(string(out))) > 0 {
		if err := json.Unmarshal(out, &have); err != nil {
			return fmt.Errorf("read routes: %w", err)
		}
	}
	for _, rt := range have {
		if gw, ok := want[rt.Dst]; !ok || gw != rt.Gateway {
			if _, err := r.Run(ctx, "", "ip", "route", "del", rt.Dst, "proto", routeProto); err != nil {
				return err
			}
		}
	}
	subnets := make([]string, 0, len(want))
	for s := range want {
		subnets = append(subnets, s)
	}
	sort.Strings(subnets)
	for _, s := range subnets {
		if _, err := r.Run(ctx, "", "ip", "route", "replace", s, "via", want[s], "proto", routeProto); err != nil {
			return err
		}
	}
	return nil
}

// Attach is run by the runc createRuntime hook, in the host's namespaces,
// once the container's network namespace exists and before its process
// starts: it links the namespace of pid to the bridge with a veth pair and
// gives it ip, with the bridge as default route. On failure it removes
// what it created, so the container fails to start and nothing leaks.
func Attach(ctx context.Context, r Runner, pid int, hostVeth string, ip netip.Prefix, gateway netip.Addr) (err error) {
	peer := "kp" + strings.TrimPrefix(hostVeth, "kv")
	ns := fmt.Sprintf("--net=/proc/%d/ns/net", pid)
	steps := [][]string{
		{"ip", "link", "add", hostVeth, "type", "veth", "peer", "name", peer},
		{"ip", "link", "set", hostVeth, "master", Bridge, "up"},
		{"ip", "link", "set", peer, "netns", fmt.Sprint(pid)},
		{"nsenter", ns, "ip", "link", "set", peer, "name", "eth0"},
		{"nsenter", ns, "ip", "addr", "add", ip.String(), "dev", "eth0"},
		{"nsenter", ns, "ip", "link", "set", "eth0", "up"},
		{"nsenter", ns, "ip", "link", "set", "lo", "up"},
		{"nsenter", ns, "ip", "route", "add", "default", "via", gateway.String()},
	}
	defer func() {
		if err != nil {
			// The host end goes with its peer, wherever the peer is.
			_, _ = r.Run(context.Background(), "", "ip", "link", "del", hostVeth)
		}
	}()
	for _, s := range steps {
		if _, err := r.Run(ctx, "", s[0], s[1:]...); err != nil {
			return err
		}
	}
	return nil
}

// Detach removes an instance's host veth if it is still there (the
// container's exit normally removes the pair with its namespace).
func Detach(ctx context.Context, r Runner, hostVeth string) {
	if _, err := r.Run(ctx, "", "ip", "link", "show", hostVeth); err == nil {
		_, _ = r.Run(ctx, "", "ip", "link", "del", hostVeth)
	}
}
