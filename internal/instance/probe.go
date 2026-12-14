package instance

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// HTTPGet describes an HTTP readiness check.
type HTTPGet struct {
	Host string // defaults to 127.0.0.1
	Port int
	Path string
}

// Prober reports readiness: a nil error means ready.
type Prober interface {
	Probe(ctx context.Context) error
}

// Doer performs an HTTP request; *http.Client satisfies it.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// HTTPProber probes readiness with an HTTP GET; a 2xx/3xx response is ready.
type HTTPProber struct {
	Get HTTPGet
	Do  Doer
}

// Probe performs one readiness check.
func (p HTTPProber) Probe(ctx context.Context) error {
	host := p.Get.Host
	if host == "" {
		host = "127.0.0.1"
	}
	path := p.Get.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	url := fmt.Sprintf("http://%s:%d%s", host, p.Get.Port, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := p.Do.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("readiness probe returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// WaitReady probes until the instance is ready or the context is cancelled,
// polling every interval. It returns nil once ready.
func WaitReady(ctx context.Context, p Prober, interval time.Duration) error {
	if err := p.Probe(ctx); err == nil {
		return nil
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := p.Probe(ctx); err == nil {
				return nil
			}
		}
	}
}
