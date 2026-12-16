package podnet

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// Proxy opens every NodePort on this worker and forwards each TCP
// connection to one of the Service's ready endpoints, round robin, trying
// the next one if a dial fails. Listeners follow the plan: a port no longer
// in it is closed (open connections finish on their own).
type Proxy struct {
	// ListenHost is the address ports are opened on ("" = all).
	ListenHost string
	// Dial opens a connection to an endpoint (default: TCP with the
	// ProxyMark packet mark, which the firewall lets reach instances).
	Dial func(ctx context.Context, addr string) (net.Conn, error)
	Log  io.Writer

	mu    sync.Mutex
	ports map[int]*listener
}

type listener struct {
	ln        net.Listener
	mu        sync.Mutex
	endpoints []string
	next      int
	name      string
	proxyHdr  bool // send a PROXY protocol v1 header first
}

// Sync opens, updates, and closes listeners to match nodePorts. A port that
// cannot be opened is reported and retried on the next sync.
func (p *Proxy) Sync(nodePorts []NodePort) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ports == nil {
		p.ports = map[int]*listener{}
	}
	want := map[int]NodePort{}
	for _, np := range nodePorts {
		want[np.Port] = np
	}
	for port, l := range p.ports {
		if _, ok := want[port]; !ok {
			l.ln.Close()
			delete(p.ports, port)
			p.logf("nodeport: closed %d (%s)", port, l.name)
		}
	}
	var errs []string
	ports := make([]int, 0, len(want))
	for port := range want {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	for _, port := range ports {
		np := want[port]
		eps := append([]string(nil), np.Endpoints...)
		sort.Strings(eps)
		name := np.Box + "/" + np.Service
		if l, ok := p.ports[port]; ok {
			l.mu.Lock()
			l.endpoints, l.name, l.proxyHdr = eps, name, np.ProxyProtocol
			l.mu.Unlock()
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(p.ListenHost, strconv.Itoa(port)))
		if err != nil {
			errs = append(errs, fmt.Sprintf("nodePort %d (%s): %v", port, name, err))
			continue
		}
		l := &listener{ln: ln, endpoints: eps, name: name, proxyHdr: np.ProxyProtocol}
		p.ports[port] = l
		p.logf("nodeport: %d -> %s", port, name)
		go p.serve(l)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%v", errs)
	}
	return nil
}

// Close closes every listener.
func (p *Proxy) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for port, l := range p.ports {
		l.ln.Close()
		delete(p.ports, port)
	}
}

// Ports lists the open NodePorts.
func (p *Proxy) Ports() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]int, 0, len(p.ports))
	for port := range p.ports {
		out = append(out, port)
	}
	sort.Ints(out)
	return out
}

func (p *Proxy) serve(l *listener) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return // closed
		}
		go p.forward(l, c)
	}
}

func (p *Proxy) forward(l *listener, c net.Conn) {
	defer c.Close()
	l.mu.Lock()
	eps, proxyHdr := l.endpoints, l.proxyHdr
	start := l.next
	l.next++
	l.mu.Unlock()
	dial := p.Dial
	if dial == nil {
		dial = MarkedDial
	}
	var up net.Conn
	for i := range eps {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		conn, err := dial(ctx, eps[(start+i)%len(eps)])
		cancel()
		if err == nil {
			up = conn
			break
		}
	}
	if up == nil {
		return // no ready endpoint answers: close the client connection
	}
	defer up.Close()
	if proxyHdr {
		if _, err := io.WriteString(up, ProxyHeader(c.RemoteAddr(), c.LocalAddr())); err != nil {
			return
		}
	}
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(up, c)
	go pipe(c, up)
	<-done
	<-done
}

// ProxyHeader is the PROXY protocol v1 line for a connection from src to
// dst (https://www.haproxy.org/download/2.9/doc/proxy-protocol.txt).
func ProxyHeader(src, dst net.Addr) string {
	s, okS := src.(*net.TCPAddr)
	d, okD := dst.(*net.TCPAddr)
	if !okS || !okD {
		return "PROXY UNKNOWN\r\n"
	}
	sa, _ := netip.AddrFromSlice(s.IP)
	da, _ := netip.AddrFromSlice(d.IP)
	sa, da = sa.Unmap(), da.Unmap()
	switch {
	case sa.Is4() && da.Is4():
		return fmt.Sprintf("PROXY TCP4 %s %s %d %d\r\n", sa, da, s.Port, d.Port)
	case sa.Is6() && da.Is6():
		return fmt.Sprintf("PROXY TCP6 %s %s %d %d\r\n", sa, da, s.Port, d.Port)
	}
	return "PROXY UNKNOWN\r\n"
}

// MarkedDial connects with SO_MARK set to ProxyMark (needs CAP_NET_ADMIN;
// the agent runs as root): the firewall lets such connections reach
// instances from the host.
func MarkedDial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		var serr error
		if err := rc.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_MARK, ProxyMark)
		}); err != nil {
			return err
		}
		return serr
	}}
	return d.DialContext(ctx, "tcp", addr)
}

func (p *Proxy) logf(format string, args ...any) {
	if p.Log != nil {
		fmt.Fprintf(p.Log, format+"\n", args...)
	}
}
