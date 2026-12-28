package podnet

import (
	"bufio"
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestRulesetIngress(t *testing.T) {
	f := Firewall{ClusterCIDR: "10.88.0.0/16", Subnet: "10.88.1.0/24",
		Boxes:   map[string][]string{"shop": {"10.88.2.4"}, "traefik": {"10.88.1.5"}},
		Ingress: &IngressAccess{Sources: []string{"10.88.1.5"}, Backends: []string{"10.88.2.4:8080", "10.88.2.4:8080"}}}
	rs := Ruleset(f)
	for _, want := range []string{
		"set ingress_src {\n\t\ttype ipv4_addr\n\t\tcomment \"ingress controller\"\n\t\telements = { 10.88.1.5 }",
		"set ingress_dst {\n\t\ttype ipv4_addr . inet_service\n\t\tcomment \"ingress backends\"\n\t\telements = { 10.88.2.4 . 8080 }",
		// Routed (another worker) and bridged (this one), before the drops.
		"ip saddr @ingress_src ip daddr . tcp dport @ingress_dst accept\n\t\tip saddr . tcp sport @ingress_dst ip daddr @ingress_src ct state established,related ct direction reply accept\n\t\tip daddr 10.88.0.0/16 drop",
		"ip saddr . tcp sport @ingress_dst ip daddr @ingress_src ct state established,related ct direction reply accept\n\t\tip saddr 10.88.0.0/16 ip daddr 10.88.0.0/16 drop",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("ruleset lacks %q:\n%s", want, rs)
		}
	}
	// No backends: no exception at all.
	f.Ingress.Backends = nil
	if rs := Ruleset(f); strings.Contains(rs, "ingress") {
		t.Errorf("empty ingress access still in the ruleset:\n%s", rs)
	}
}

func TestValidateHostPortsAndIngress(t *testing.T) {
	ok := plan()
	ok.HostPorts = []NodePort{{Port: 443, Box: "traefik", Service: "websecure", Endpoints: []string{"10.88.1.5:8443"}, ProxyProtocol: true}}
	ok.Ingress = &IngressAccess{Sources: []string{"10.88.1.5"}, Backends: []string{"10.88.2.4:8080"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(p *Plan){
		"host port endpoint outside": func(p *Plan) { p.HostPorts[0].Endpoints = []string{"192.168.1.1:443"} },
		"host port zero":             func(p *Plan) { p.HostPorts[0].Port = 0 },
		"ingress source outside":     func(p *Plan) { p.Ingress.Sources = []string{"192.168.1.1"} },
		"ingress backend no port":    func(p *Plan) { p.Ingress.Backends = []string{"10.88.2.4"} },
		"ingress backend outside":    func(p *Plan) { p.Ingress.Backends = []string{"8.8.8.8:53"} },
	} {
		p := plan()
		p.HostPorts = append([]NodePort(nil), ok.HostPorts...)
		in := *ok.Ingress
		p.Ingress = &in
		mod(&p)
		if p.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestProxyProtocolHeader(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		got <- line
	}()
	p := &Proxy{ListenHost: "127.0.0.1", Dial: func(ctx context.Context, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}
	defer p.Close()
	port := freePort(t)
	if err := p.Sync([]NodePort{{Port: port, Box: "traefik", Service: "web", Endpoints: []string{ln.Addr().String()}, ProxyProtocol: true}}); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, sport, _ := net.SplitHostPort(c.LocalAddr().String())
	select {
	case line := <-got:
		want := "PROXY TCP4 127.0.0.1 127.0.0.1 " + sport + " " + itoa(port) + "\r\n"
		if line != want {
			t.Errorf("header %q, want %q", line, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no header")
	}
}

func TestRulesetShared(t *testing.T) {
	f := Firewall{ClusterCIDR: "10.88.0.0/16", Subnet: "10.88.1.0/24",
		Boxes: map[string][]string{"data": {"10.88.2.4", "10.88.2.5"}, "shop": {"10.88.1.7"}, "blog": {"10.88.1.8"}},
		Shared: []SharedService{
			{Box: "data", Service: "db", Port: 5432, Clients: []string{"shop", "data"}, Addresses: []string{"10.88.2.4"}},
			{Box: "data", Service: "cache", Port: 6379, Clients: []string{AllBoxes}, Addresses: []string{"10.88.2.5"}},
		}}
	rs := Ruleset(f)
	for _, want := range []string{
		"set shared_open {\n\t\ttype ipv4_addr . inet_service\n\t\tcomment \"services shared with every box\"\n\t\telements = { 10.88.2.5 . 6379 }",
		// shop only; blog is not a client, data is the owner.
		"set shared_pairs {\n\t\ttype ipv4_addr . ipv4_addr . inet_service\n\t\tcomment \"client . shared service\"\n\t\telements = { 10.88.1.7 . 10.88.2.4 . 5432 }",
		// Routed (another worker) and bridged (this one), before the drops.
		"ip saddr . ip daddr . tcp dport @shared_pairs accept\n\t\tip daddr . ip saddr . tcp sport @shared_pairs ct state established,related ct direction reply accept\n\t\tip daddr 10.88.0.0/16 drop",
		"ip daddr . ip saddr . tcp sport @shared_pairs ct state established,related ct direction reply accept\n\t\tip saddr 10.88.0.0/16 ip daddr 10.88.0.0/16 drop",
		"ip saddr 10.88.0.0/16 ip daddr . tcp dport @shared_open accept\n\t\tip saddr . tcp sport @shared_open ip daddr 10.88.0.0/16 ct state established,related ct direction reply accept\n",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("ruleset lacks %q:\n%s", want, rs)
		}
	}
	// A client Box with no instances yet, and no instances behind the
	// Service: no exception at all.
	f.Boxes = map[string][]string{"data": {"10.88.2.4"}}
	f.Shared[1].Addresses = nil
	if rs := Ruleset(f); strings.Contains(rs, "shared") {
		t.Errorf("empty shared access still in the ruleset:\n%s", rs)
	}
}

func TestValidateShared(t *testing.T) {
	ok := plan()
	ok.Shared = []SharedService{{Box: "data", Service: "db", Port: 5432, Clients: []string{"shop"}, Addresses: []string{"10.88.2.4"}, Ready: []string{"10.88.2.4"}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(s *SharedService){
		"bad service name": func(s *SharedService) { s.Service = "Db" },
		"no port":          func(s *SharedService) { s.Port = 0 },
		"bad client":       func(s *SharedService) { s.Clients = []string{"shop; drop"} },
		"address outside":  func(s *SharedService) { s.Addresses = []string{"192.168.1.1"} },
		"ready outside":    func(s *SharedService) { s.Ready = []string{"8.8.8.8"} },
	} {
		p := plan()
		sh := ok.Shared[0]
		mod(&sh)
		p.Shared = []SharedService{sh}
		if p.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDNSShared(t *testing.T) {
	d := &DNS{}
	shop, blog, data, stranger := netip.MustParseAddr("10.88.1.7"), netip.MustParseAddr("10.88.1.8"), netip.MustParseAddr("10.88.2.5"), netip.MustParseAddr("10.88.1.50")
	d.SetView(map[string][]string{"postgres.data": {"10.88.2.4"}, "web.shop": {"10.88.1.7"}},
		map[netip.Addr]string{shop: "shop", blog: "blog", data: "data"},
		[]SharedService{
			{Box: "data", Service: "db", Port: 5432, Clients: []string{"shop"}, Ready: []string{"10.88.2.4"}},
			{Box: "data", Service: "cache", Port: 6379, Clients: []string{AllBoxes}, Ready: []string{"10.88.2.5", "10.88.2.6"}},
		})
	ctx := context.Background()
	for _, c := range []struct {
		from    netip.Addr
		name    string
		rcode   byte
		answers int
	}{
		{shop, "db.data", rcodeOK, 1},
		{shop, "DB.data.kontiner.internal", rcodeOK, 1},
		{shop, "postgres.data.kontiner.internal", rcodeNXName, 0},  // workload names stay private
		{blog, "db.data.kontiner.internal", rcodeNXName, 0},        // not a client
		{data, "db.data", rcodeOK, 1},                              // its own Box
		{blog, "cache.data", rcodeOK, 2},                           // shared with every Box
		{stranger, "cache.data.kontiner.internal", rcodeNXName, 0}, // not an instance
	} {
		r := d.answer(ctx, query(1, c.name, typeA), c.from)
		if len(r) < 12 || r[3]&0x0f != c.rcode || int(r[7]) != c.answers {
			t.Errorf("%s from %s: reply %x, want rcode %d with %d answers", c.name, c.from, r, c.rcode, c.answers)
		}
	}
}

func TestAddressReuseOverridesStalePlan(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{links: map[string]bool{}}
	n, _ := newTestNetwork(t, r)
	dir := t.TempDir()
	stale := Plan{
		ClusterCIDR: "10.88.0.0/16",
		Subnet:      "10.88.1.0/24",
		Peers:       []Peer{{Node: "b", Address: "192.168.1.21", Subnet: "10.88.2.0/24"}},
		Boxes: map[string][]string{
			"portal":     {"10.88.1.2", "10.88.1.3"},
			"monitoring": {"10.88.2.5"},
			"shop":       {"10.88.2.7"},
		},
		Names: map[string][]string{
			"app.portal": {"10.88.1.2", "10.88.1.3"},
		},
		Ingress: &IngressAccess{
			Sources:  []string{"10.88.1.2"},
			Backends: []string{"10.88.1.2:8080", "10.88.1.3:8080"},
		},
		Shared: []SharedService{
			{Box: "monitoring", Service: "prometheus", Port: 9090, Clients: []string{"portal"}, Addresses: []string{"10.88.2.5"}, Ready: []string{"10.88.2.5"}},
			{Box: "portal", Service: "api", Port: 8080, Clients: []string{"shop"}, Addresses: []string{"10.88.1.2", "10.88.1.3"}, Ready: []string{"10.88.1.2", "10.88.1.3"}},
		},
	}
	if err := n.Apply(ctx, stale); err != nil {
		t.Fatal(err)
	}
	a, err := n.Attach("portal-1", "portal", dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.IP.Addr().String() != "10.88.1.2" {
		t.Fatalf("portal-1 got %s, want 10.88.1.2", a.IP.Addr())
	}
	// Detach portal-1 while the plan still lists 10.88.1.2 under portal.
	if err := n.Detach(ctx, "portal-1"); err != nil {
		t.Fatal(err)
	}
	fw := r.lastFirewall()
	for _, bad := range []string{
		"10.88.1.2 . 10.88.2.5 . 9090",
		"10.88.2.7 . 10.88.1.2 . 8080",
		"ingress_src",
	} {
		if strings.Contains(fw, bad) {
			t.Errorf("detached IP kept %q in firewall:\n%s", bad, fw)
		}
	}
	if !strings.Contains(fw, "10.88.1.3 . 10.88.2.5 . 9090") {
		t.Errorf("remaining portal instance lost shared access:\n%s", fw)
	}
	// Another Box immediately reuses 10.88.1.2.
	b, err := n.Attach("other-1", "other", dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.IP.Addr().String() != "10.88.1.2" {
		t.Fatalf("other-1 got %s, want reused 10.88.1.2", b.IP.Addr())
	}
	// Re-applying the stale plan must not restore portal's access for 10.88.1.2.
	if err := n.Apply(ctx, stale); err != nil {
		t.Fatal(err)
	}
	fw = r.lastFirewall()
	if !strings.Contains(fw, "comment \"box other\"\n\t\telements = { 10.88.1.2 }") {
		t.Errorf("other-1 missing from box other:\n%s", fw)
	}
	if strings.Contains(fw, "comment \"box portal\"\n\t\telements = { 10.88.1.2") || strings.Contains(fw, "10.88.1.2 . 10.88.2.5 . 9090") || strings.Contains(fw, "10.88.2.7 . 10.88.1.2 . 8080") || strings.Contains(fw, "ingress_src") {
		t.Errorf("reused IP kept portal/shared/ingress access:\n%s", fw)
	}
	// DNS must see 10.88.1.2 as Box other, not portal.
	if rep := n.dns.answer(ctx, query(1, "prometheus.monitoring.kontiner.internal", typeA), netip.MustParseAddr("10.88.1.2")); rep[3]&0x0f != rcodeNXName {
		t.Errorf("DNS answered prometheus.monitoring for reused IP in Box other: %x", rep)
	}
	if rep := n.dns.answer(ctx, query(1, "app.portal.kontiner.internal", typeA), netip.MustParseAddr("10.88.1.2")); rep[3]&0x0f != rcodeNXName {
		t.Errorf("DNS answered app.portal for reused IP in Box other: %x", rep)
	}
	// A fresh plan that drops 10.88.1.2 from portal clears the detached marker.
	fresh := stale
	fresh.Boxes = map[string][]string{
		"portal":     {"10.88.1.3"},
		"monitoring": {"10.88.2.5"},
		"shop":       {"10.88.2.7"},
		"other":      {"10.88.1.2"},
	}
	fresh.Ingress = &IngressAccess{
		Sources:  []string{"10.88.1.2"},
		Backends: []string{"10.88.1.3:8080"},
	}
	fresh.Shared = []SharedService{
		{Box: "monitoring", Service: "prometheus", Port: 9090, Clients: []string{"portal"}, Addresses: []string{"10.88.2.5"}, Ready: []string{"10.88.2.5"}},
		{Box: "other", Service: "metrics", Port: 9100, Clients: []string{"shop"}, Addresses: []string{"10.88.1.2"}, Ready: []string{"10.88.1.2"}},
	}
	if err := n.Apply(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	fw = r.lastFirewall()
	if !strings.Contains(fw, "10.88.2.7 . 10.88.1.2 . 9100") {
		t.Errorf("fresh plan did not allow other's own shared service:\n%s", fw)
	}
	if !strings.Contains(fw, "ingress_src") {
		t.Errorf("fresh plan did not restore ingress after detached marker cleared:\n%s", fw)
	}
}

func TestAttachFailureRestoresDetached(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{links: map[string]bool{}}
	n, _ := newTestNetwork(t, r)
	dir := t.TempDir()
	p := Plan{
		ClusterCIDR: "10.88.0.0/16",
		Subnet:      "10.88.1.0/24",
		Boxes:       map[string][]string{"portal": {"10.88.1.2"}},
	}
	if err := n.Apply(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Attach("portal-1", "portal", dir); err != nil {
		t.Fatal(err)
	}
	if err := n.Detach(ctx, "portal-1"); err != nil {
		t.Fatal(err)
	}
	r.fail = "nft"
	if _, err := n.Attach("portal-2", "portal", dir); err == nil {
		t.Fatal("expected attach failure")
	}
	r.fail = ""
	// Add a peer so Apply is forced to reload the firewall.
	p.Peers = []Peer{{Node: "b", Address: "192.168.1.21", Subnet: "10.88.2.0/24"}}
	if err := n.Apply(ctx, p); err != nil {
		t.Fatal(err)
	}
	if fw := r.lastFirewall(); strings.Contains(fw, "10.88.1.2") {
		t.Errorf("failed re-attach cleared detached marker:\n%s", fw)
	}
}
