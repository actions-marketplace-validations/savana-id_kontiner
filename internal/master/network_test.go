package master

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/podnet"
)

func TestNodeSubnets(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000), node("c", 4000))
	seen := map[string]string{}
	for _, n := range []string{"a", "b", "c", "a"} {
		sn, err := l.m.NodeSubnet(n)
		if err != nil {
			t.Fatal(err)
		}
		if prev, ok := seen[n]; ok && prev != sn {
			t.Errorf("%s moved from %s to %s", n, prev, sn)
		}
		for other, s := range seen {
			if other != n && s == sn {
				t.Errorf("%s and %s share %s", n, other, sn)
			}
		}
		seen[n] = sn
	}
	if seen["a"] != "10.88.0.0/24" || seen["b"] != "10.88.1.0/24" || seen["c"] != "10.88.2.0/24" {
		t.Errorf("subnets %v", seen)
	}
}

// web is a Box with a NodePort Service.
func web(box, nodePort string) string {
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: ` + box + `}
spec: {members: [{kind: Workload, name: web}, {kind: Service, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 2
  resources: {requests: {cpu: 100m, memory: 64Mi}}
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: web}
spec: {workload: web, protocol: tcp, port: 80, targetPort: 8080, type: NodePort` + nodePort + `}
`
}

func TestNetworkPlan(t *testing.T) {
	a, b := node("a", 4000), node("b", 4000)
	a.Address, b.Address = "192.168.1.20", "192.168.1.21"
	l := newLab(t, a, b)
	if op := l.until(l.applyDoc(web("shop", "")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply: %s %s", op.Phase, op.Reason)
	}
	p, err := l.m.NetworkPlan("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("plan does not validate: %v\n%+v", err, p)
	}
	if p.Subnet != "10.88.0.0/24" || !reflect.DeepEqual(p.Peers, []podnet.Peer{{Node: "b", Address: "192.168.1.21", Subnet: "10.88.1.0/24"}}) {
		t.Errorf("subnet %s peers %+v", p.Subnet, p.Peers)
	}
	ips := p.Names["web.shop"]
	if len(ips) != 2 {
		t.Fatalf("names %v", p.Names)
	}
	if len(p.NodePorts) != 1 || p.NodePorts[0].Port != podnet.NodePortMin || len(p.NodePorts[0].Endpoints) != 2 ||
		!strings.HasSuffix(p.NodePorts[0].Endpoints[0], ":8080") {
		t.Errorf("nodePorts %+v", p.NodePorts)
	}
	if got := p.Boxes["shop"]; !reflect.DeepEqual(got, ips) {
		t.Errorf("box membership %v, want the instances %v", p.Boxes, ips)
	}
	// Every worker opens the NodePort, wherever the instances run.
	if pb, _ := l.m.NetworkPlan("b"); len(pb.NodePorts) != 1 || pb.Peers[0].Node != "a" {
		t.Errorf("b's plan %+v", pb)
	}
	// The listing shows addresses and the port.
	insts, _ := l.m.ListInstances()
	for _, in := range insts {
		if in.IP == "" {
			t.Errorf("instance %s has no IP in the listing", in.ID)
		}
	}
	svcs, _ := l.m.ListServices()
	if len(svcs) != 1 || svcs[0].Type != "NodePort" || svcs[0].NodePort != podnet.NodePortMin {
		t.Errorf("services %+v", svcs)
	}

	// A stopped instance leaves the name at once.
	all, revs, _ := l.m.assignments()
	for id, as := range all {
		_ = l.m.stop(as, revs[id])
		break
	}
	if p, _ := l.m.NetworkPlan("a"); len(p.Names["web.shop"]) != 1 || len(p.NodePorts[0].Endpoints) != 1 {
		t.Errorf("stopping instance still served: %v %v", p.Names, p.NodePorts)
	}
}

func TestNodePortReservation(t *testing.T) {
	l := newLab(t, node("a", 8000))
	if op := l.until(l.applyDoc(web("one", ", nodePort: 30080")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply one: %s %s", op.Phase, op.Reason)
	}
	// Another Box asking for the same port fails, naming the owner.
	op := l.until(l.applyDoc(web("two", ", nodePort: 30080")).ID, nil)
	if op.Phase != operation.Failed || !strings.Contains(op.Reason, "nodePort 30080 is used by Service one/web") {
		t.Fatalf("conflict: %s %s", op.Phase, op.Reason)
	}
	// Without a port it gets the lowest free one.
	if op := l.until(l.applyDoc(web("two", "")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply two: %s %s", op.Phase, op.Reason)
	}
	ports, _ := l.m.nodePorts()
	if !reflect.DeepEqual(ports, map[string]int{"one/web": 30080, "two/web": 30000}) {
		t.Fatalf("ports %v", ports)
	}
	// The port stays across updates; changing it frees the old one.
	l.until(l.applyDoc(web("two", "")).ID, nil)
	l.until(l.applyDoc(web("one", ", nodePort: 30090")).ID, nil)
	if ports, _ = l.m.nodePorts(); !reflect.DeepEqual(ports, map[string]int{"one/web": 30090, "two/web": 30000}) {
		t.Fatalf("after change %v", ports)
	}
	// No longer NodePort: freed. Box deleted: freed.
	l.until(l.applyDoc(strings.Replace(web("one", ""), ", type: NodePort", "", 1)).ID, nil)
	del, err := l.m.DeleteBox("two", "", "ops")
	if err != nil {
		t.Fatal(err)
	}
	l.until(del.ID, nil)
	if ports, _ = l.m.nodePorts(); len(ports) != 0 {
		t.Errorf("ports left %v", ports)
	}
}

// Node addresses must be reported before a worker is routed to.
func TestNetworkPlanSkipsPeersWithoutAddress(t *testing.T) {
	l := newLab(t, node("a", 4000), cluster.Node{Name: "b", Allocatable: cluster.Resources{CPUMillis: 1000, MemBytes: 1 << 30}})
	_, _ = l.m.NodeSubnet("b")
	if p, err := l.m.NetworkPlan("a"); err != nil || len(p.Peers) != 0 {
		t.Errorf("peer without an address routed: %+v %v", p.Peers, err)
	}
}

// Two Boxes: each instance address is in exactly its own Box's set, and
// a not-yet-ready instance is a member (it must reach its database) but
// has no name.
func TestNetworkPlanBoxMembership(t *testing.T) {
	l := newLab(t, node("a", 8000))
	if op := l.until(l.applyDoc(web("one", "")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("apply one: %s %s", op.Phase, op.Reason)
	}
	l.behave["slow"] = "slow" // never ready
	l.applyDoc(strings.Replace(web("two", ""), "web:1", "web:slow", 1))
	for i := 0; i < 4; i++ {
		l.step()
	}
	p, err := l.m.NetworkPlan("a")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Boxes["one"]) != 2 || len(p.Boxes["two"]) != 2 {
		t.Fatalf("boxes %v", p.Boxes)
	}
	for _, ip := range p.Boxes["one"] {
		if slices.Contains(p.Boxes["two"], ip) {
			t.Errorf("%s in both Boxes", ip)
		}
	}
	if _, ok := p.Names["web.two"]; ok {
		t.Errorf("not-ready instances named: %v", p.Names)
	}
}
