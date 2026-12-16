package podnet

import (
	"bufio"
	"context"
	"net"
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
		"ip saddr @ingress_src ip daddr . tcp dport @ingress_dst accept\n\t\tip saddr . tcp sport @ingress_dst ip daddr @ingress_src accept\n\t\tip daddr 10.88.0.0/16 drop",
		"ip saddr . tcp sport @ingress_dst ip daddr @ingress_src accept\n\t\tip saddr 10.88.0.0/16 ip daddr 10.88.0.0/16 drop",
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
