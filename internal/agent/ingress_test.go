package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/traefik"
)

func TestIngressAcker(t *testing.T) {
	gen := `{"headers":{"customRequestHeaders":{"X-Kontiner-Generation":"4"}}}`
	var asked []string
	var acked []uint64
	a := &IngressAcker{
		Get: func(_ context.Context, url string) ([]byte, error) {
			asked = append(asked, url)
			if gen == "" {
				return nil, errNotLoaded
			}
			return []byte(gen), nil
		},
		Ack: func(_ context.Context, g uint64) error { acked = append(acked, g); return nil },
	}
	items := []master.Assignment{
		{Assignment: cluster.Assignment{InstanceID: "shop-1"}, Box: "shop", Workload: "web"},
		{Assignment: cluster.Assignment{InstanceID: "tr-1"}, Box: master.IngressBox, Workload: master.IngressWorkload},
	}
	ready := []ExecStatus{{InstanceID: "shop-1", Ready: true, IP: "10.88.1.2"}, {InstanceID: "tr-1", Ready: true, IP: "10.88.1.5"}}
	ctx := context.Background()

	// Not ready: Traefik is not asked.
	if err := a.Check(ctx, items, []ExecStatus{{InstanceID: "tr-1", IP: "10.88.1.5"}}); err != nil || len(asked) != 0 {
		t.Fatalf("asked a Traefik that is not ready: %v %v", err, asked)
	}
	if err := a.Check(ctx, items, ready); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0] != traefik.GenerationURL("10.88.1.5") || len(acked) != 1 || acked[0] != 4 {
		t.Fatalf("asked %v acked %v", asked, acked)
	}
	// Same generation: no second ack.
	_ = a.Check(ctx, items, ready)
	if len(acked) != 1 {
		t.Errorf("acked again: %v", acked)
	}
	// Before Traefik loaded anything: quiet.
	gen = ""
	if err := a.Check(ctx, items, ready); err != nil {
		t.Errorf("not loaded yet: %v", err)
	}
	// A failed ack is retried next round.
	gen = `{"headers":{"customRequestHeaders":{"X-Kontiner-Generation":"5"}}}`
	a.Ack = func(context.Context, uint64) error { return errors.New("master down") }
	if err := a.Check(ctx, items, ready); err == nil {
		t.Error("ack failure not reported")
	}
	a.Ack = func(_ context.Context, g uint64) error { acked = append(acked, g); return nil }
	_ = a.Check(ctx, items, ready)
	if acked[len(acked)-1] != 5 {
		t.Errorf("acked %v", acked)
	}
}

// The ack is sent with a live context, not the one of the finished read.
func TestIngressAckerAckContextLive(t *testing.T) {
	a := &IngressAcker{
		Get: func(context.Context, string) ([]byte, error) {
			return []byte(`{"headers":{"customRequestHeaders":{"X-Kontiner-Generation":"7"}}}`), nil
		},
		Ack: func(ctx context.Context, _ uint64) error { return ctx.Err() },
	}
	items := []master.Assignment{{Assignment: cluster.Assignment{InstanceID: "tr-1"}, Box: master.IngressBox, Workload: master.IngressWorkload}}
	if err := a.Check(context.Background(), items, []ExecStatus{{InstanceID: "tr-1", Ready: true, IP: "10.88.1.5"}}); err != nil {
		t.Fatalf("ack with a canceled context: %v", err)
	}
}
