package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/internal/traefik"
)

// IngressAcker confirms the ingress controller's progress to the master:
// when a Traefik instance of the ingress Box runs on this worker, it reads
// from Traefik's API which configuration generation Traefik has loaded and
// acknowledges it, so Ingress rollouts finish only once their routes are
// live.
type IngressAcker struct {
	// Get fetches a URL on the instance network (default: HTTP over the
	// marked dialer that may reach instances from the host).
	Get func(ctx context.Context, url string) ([]byte, error)
	// Ack reports the loaded generation (default: the master API).
	Ack func(ctx context.Context, generation uint64) error

	acked uint64
}

// Check acknowledges the generation the local Traefik has loaded, if it
// is newer than the last one acknowledged. Without a ready local Traefik
// it does nothing.
func (a *IngressAcker) Check(ctx context.Context, items []master.Assignment, local []ExecStatus) error {
	byID := map[string]ExecStatus{}
	for _, st := range local {
		byID[st.InstanceID] = st
	}
	for _, as := range items {
		if as.Box != master.IngressBox || as.Workload != master.IngressWorkload || as.Stop {
			continue
		}
		st, ok := byID[as.InstanceID]
		if !ok || !st.Ready || st.IP == "" {
			continue
		}
		// The read gets its own timeout: the ack below must not reuse a
		// context that is already canceled.
		getCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		body, err := a.Get(getCtx, traefik.GenerationURL(st.IP))
		cancel()
		if errors.Is(err, errNotLoaded) {
			return nil // Traefik has not fetched its first configuration yet
		}
		if err != nil {
			return fmt.Errorf("ingress: read loaded generation: %w", err)
		}
		gen, err := traefik.LoadedGeneration(body)
		if err != nil {
			return fmt.Errorf("ingress: %w", err)
		}
		if gen <= a.acked {
			return nil
		}
		if err := a.Ack(ctx, gen); err != nil {
			return fmt.Errorf("ingress: acknowledge generation %d: %w", gen, err)
		}
		a.acked = gen
		return nil
	}
	return nil
}

// NewIngressAcker wires an acker to the master client m.
func NewIngressAcker(m *Master) *IngressAcker {
	return &IngressAcker{Get: markedGet, Ack: m.AckIngress}
}

// AckIngress reports the generation the ingress controller loaded.
func (m *Master) AckIngress(ctx context.Context, generation uint64) error {
	b, _ := json.Marshal(api.IngressAck{Generation: generation})
	return call(ctx, m.HTTP, http.MethodPost, m.Server+"/api/v1/ingress/ack", b, nil)
}

var errNotLoaded = errors.New("not loaded")

var markedClient = &http.Client{
	Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, addr string) (net.Conn, error) { return podnet.MarkedDial(ctx, addr) },
		DisableKeepAlives: true,
	},
	CheckRedirect: noRedirect,
}

func markedGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := markedClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusNotFound {
		return nil, errNotLoaded
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return body, nil
}
