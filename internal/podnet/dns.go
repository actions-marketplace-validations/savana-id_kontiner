package podnet

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

// DNS answers A queries for internal names from the latest plan and relays
// every other query, unchanged, to the host's resolvers. It listens on the
// bridge gateway, which is every instance's nameserver.
//
// An instance only sees its own Box: WORKLOAD and WORKLOAD.BOX (either
// with the .kontiner.internal suffix) resolve when BOX is the asking
// instance's Box. Another Box's names are answered as if they did not
// exist, so a Box cannot even learn which others run. The exception is a
// shared Service: SERVICE.BOX resolves for the Boxes it is shared with.
type DNS struct {
	// Upstreams are host resolvers ("ip:53"); empty fails other names.
	Upstreams []string
	mu        sync.RWMutex
	names     map[string][]netip.Addr // WORKLOAD.BOX -> ready addresses
	boxOf     map[netip.Addr]string   // instance address -> its Box
	shared    map[string]sharedName   // SERVICE.BOX -> who may resolve it
}

type sharedName struct {
	svc   SharedService
	addrs []netip.Addr
}

// SetView replaces the internal names (WORKLOAD.BOX -> addresses), which
// Box each instance address belongs to, and the shared Services.
func (d *DNS) SetView(names map[string][]string, boxOf map[netip.Addr]string, shared []SharedService) {
	m := make(map[string][]netip.Addr, len(names))
	for n, ips := range names {
		for _, ip := range ips {
			if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
				m[n] = append(m[n], a)
			}
		}
	}
	sh := make(map[string]sharedName, len(shared))
	for _, svc := range shared {
		n := sharedName{svc: svc}
		for _, ip := range svc.Ready {
			if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
				n.addrs = append(n.addrs, a)
			}
		}
		sh[svc.Name()] = n
	}
	d.mu.Lock()
	d.names, d.boxOf, d.shared = m, boxOf, sh
	d.mu.Unlock()
}

// Serve answers queries on conn until ctx ends.
func (d *DNS) Serve(ctx context.Context, conn net.PacketConn) error {
	go func() { <-ctx.Done(); conn.Close() }()
	buf := make([]byte, 1500)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		q := append([]byte(nil), buf[:n]...)
		var src netip.Addr
		if ua, ok := from.(*net.UDPAddr); ok {
			src, _ = netip.AddrFromSlice(ua.IP)
			src = src.Unmap()
		}
		go func() {
			if resp := d.answer(ctx, q, src); resp != nil {
				_, _ = conn.WriteTo(resp, from)
			}
		}()
	}
}

const (
	typeA       = 1
	classIN     = 1
	rcodeOK     = 0
	rcodeFail   = 2
	rcodeNXName = 3
	answerTTL   = 5 // seconds: instances come and go
)

// answer returns the response to query q from address src, or nil to drop
// it.
func (d *DNS) answer(ctx context.Context, q []byte, src netip.Addr) []byte {
	name, qtype, qclass, qend, ok := parseQuestion(q)
	if !ok {
		return nil
	}
	lookup, internal := strings.CutSuffix(name, "."+Domain)
	d.mu.RLock()
	box := d.boxOf[src]
	key := ""
	if workload, rest, two := strings.Cut(lookup, "."); box != "" && !two {
		key = Name(lookup, box) // WORKLOAD: in the asker's Box
	} else if box != "" && rest == box && !strings.Contains(rest, ".") {
		key = Name(workload, box) // WORKLOAD.BOX of the asker's own Box
	}
	ips, known := d.names[key]
	if sh, ok := d.shared[lookup]; !known && ok && sh.svc.Allows(box) {
		ips, known = sh.addrs, true // SERVICE.BOX shared with the asker's Box
	}
	d.mu.RUnlock()
	switch {
	case known && qclass == classIN:
		var addrs []netip.Addr
		if qtype == typeA {
			addrs = ips // other types: the name exists, no such record
		}
		return reply(q, qend, rcodeOK, addrs)
	case internal || name == Domain:
		return reply(q, qend, rcodeNXName, nil)
	}
	resp, err := d.forward(ctx, q)
	if err != nil {
		return reply(q, qend, rcodeFail, nil)
	}
	return resp
}

// forward relays q to the first upstream that answers.
func (d *DNS) forward(ctx context.Context, q []byte) ([]byte, error) {
	err := errors.New("no upstream resolver")
	for _, up := range d.Upstreams {
		var c net.Conn
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		c, err = (&net.Dialer{}).DialContext(dctx, "udp", up)
		cancel()
		if err != nil {
			continue
		}
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 4096)
		var n int
		if _, err = c.Write(q); err == nil {
			n, err = c.Read(buf)
		}
		c.Close()
		if err == nil && n >= 2 && buf[0] == q[0] && buf[1] == q[1] {
			return buf[:n], nil
		}
		if err == nil {
			err = errors.New("mismatched reply")
		}
	}
	return nil, err
}

// parseQuestion reads the single question of a standard query: its name
// (lowercase, no trailing dot), type, class, and where it ends.
func parseQuestion(q []byte) (name string, qtype, qclass uint16, end int, ok bool) {
	if len(q) < 12 || q[2]&0x80 != 0 || q[2]&0x78 != 0 || binary.BigEndian.Uint16(q[4:6]) != 1 {
		return "", 0, 0, 0, false // a response, not a QUERY, or not one question
	}
	var labels []string
	i := 12
	for {
		if i >= len(q) {
			return "", 0, 0, 0, false
		}
		l := int(q[i])
		i++
		if l == 0 {
			break
		}
		if l > 63 || i+l > len(q) { // compression is not used in questions
			return "", 0, 0, 0, false
		}
		labels = append(labels, strings.ToLower(string(q[i:i+l])))
		i += l
	}
	if i+4 > len(q) {
		return "", 0, 0, 0, false
	}
	return strings.Join(labels, "."), binary.BigEndian.Uint16(q[i:]), binary.BigEndian.Uint16(q[i+2:]), i + 4, true
}

// reply builds a response to q with the given rcode and A answers.
func reply(q []byte, qend int, rcode byte, addrs []netip.Addr) []byte {
	r := make([]byte, 0, qend+16*len(addrs))
	r = append(r, q[:qend]...)
	r[2] = 0x80 | (q[2] & 0x79) | 0x04 // QR, opcode and RD kept, AA
	r[3] = 0x80 | rcode                // RA
	binary.BigEndian.PutUint16(r[6:], uint16(len(addrs)))
	binary.BigEndian.PutUint16(r[8:], 0)  // no authority
	binary.BigEndian.PutUint16(r[10:], 0) // no additional (drops any EDNS OPT)
	for _, a := range addrs {
		ip := a.As4()
		r = append(r, 0xc0, 0x0c, 0, typeA, 0, classIN, 0, 0, 0, answerTTL, 0, 4)
		r = append(r, ip[:]...)
	}
	return r
}

// HostResolvers reads the nameservers of the host's resolv.conf as
// "ip:53". The agent runs in the host's namespaces, so a local stub
// (systemd-resolved's 127.0.0.53) works too.
func HostResolvers(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if a, err := netip.ParseAddr(fields[1]); err == nil {
				out = append(out, netip.AddrPortFrom(a.Unmap(), 53).String())
			}
		}
	}
	return out
}

// ResolvConf is the resolv.conf of every instance: the bridge gateway as
// nameserver, and the internal domain searched.
func ResolvConf(gateway netip.Addr) string {
	return "nameserver " + gateway.String() + "\nsearch " + Domain + "\noptions ndots:1\n"
}
