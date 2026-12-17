package master

import (
	"slices"
	"strings"
	"testing"
)

func TestForwardTargets(t *testing.T) {
	l := newLab(t, node("a", 4000))
	l.until(l.apply("1", 2).ID, nil)
	svc, err := l.m.ForwardTargets("service", "web", "", 80)
	if err != nil || svc.Port != 8080 || len(svc.IDs) != 2 || !slices.IsSorted(svc.IDs) {
		t.Fatalf("%+v %v", svc, err)
	}
	w, err := l.m.ForwardTargets("workload", "web", "shop", 9000)
	if err != nil || w.Port != 9000 || !slices.Equal(w.IDs, svc.IDs) {
		t.Fatalf("%+v %v", w, err)
	}
	i, err := l.m.ForwardTargets("instance", w.IDs[1], "", 9000)
	if err != nil || !slices.Equal(i.IDs, w.IDs[1:]) {
		t.Fatalf("%+v %v", i, err)
	}
	if _, err = l.m.ForwardTargets("service", "web", "", 8080); err == nil {
		t.Fatal("accepted targetPort as service port")
	}
	l.until(l.apply("1", 1).ID, nil)
	svc, err = l.m.ForwardTargets("service", "web", "shop", 80)
	if err != nil || len(svc.IDs) != 1 {
		t.Fatalf("after scale: %+v %v", svc, err)
	}
	l.until(l.applyDoc(strings.Replace(shop("1", 1, ""), "name: shop", "name: other", 1)).ID, nil)
	if _, err = l.m.ForwardTargets("service", "web", "", 80); err == nil || !strings.Contains(err.Error(), "--box") {
		t.Fatalf("ambiguous: %v", err)
	}
}
