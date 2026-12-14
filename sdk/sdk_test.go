package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/sdk"
)

func scripted(t *testing.T, h http.HandlerFunc) (*sdk.Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	c, err := sdk.New(sdk.Config{Server: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

// A transport failure after the request reached the master is retried with
// the same idempotency key, so the master can answer with the same
// operation instead of applying twice.
func TestApplyRetryKeepsKey(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	var bodies []string
	total := 0
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		bodies = append(bodies, string(b))
		total++
		n := total
		mu.Unlock()
		if n == 1 { // processed, but the reply is lost
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"operationId":"op-1","box":"shop","revision":1,"phase":"Pending","changed":true}`)
	})
	res, err := c.Apply(context.Background(), []byte("kind: Box"), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] || res.IdempotencyKey != keys[0] {
		t.Errorf("keys %q, result key %q", keys, res.IdempotencyKey)
	}
	if bodies[0] != "kind: Box" || bodies[1] != "kind: Box" {
		t.Errorf("bodies %q", bodies)
	}
	// Separate calls get separate keys.
	mu.Lock()
	keys = nil
	mu.Unlock()
	c.Apply(context.Background(), []byte("x"), sdk.ApplyOptions{})
	c.Apply(context.Background(), []byte("x"), sdk.ApplyOptions{})
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] == keys[1] {
		t.Errorf("two applies shared a key: %q", keys)
	}
}

// API errors are typed and never retried.
func TestAPIErrors(t *testing.T) {
	calls := 0
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/api/v1/boxes/busy":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":{"code":"conflict","message":"another operation is in progress"}}`)
		case "/api/v1/boxes/teapot":
			w.WriteHeader(http.StatusTeapot)
			io.WriteString(w, `not json`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"code":"unauthenticated","message":"no client certificate"}}`)
		}
	})
	ctx := context.Background()
	_, err := c.GetBox(ctx, "busy")
	var ae *sdk.APIError
	if !errors.Is(err, sdk.ErrConflict) || errors.Is(err, sdk.ErrNotFound) || !errors.As(err, &ae) || ae.Status != 409 || ae.Message != "another operation is in progress" {
		t.Errorf("conflict: %v", err)
	}
	if _, err := c.GetBox(ctx, "teapot"); !errors.As(err, &ae) || ae.Status != 418 || ae.Code != "unknown" {
		t.Errorf("non-JSON error: %v", err)
	}
	if _, err := c.ListNodes(ctx); !errors.Is(err, sdk.ErrUnauthenticated) {
		t.Errorf("unauthenticated: %v", err)
	}
	if calls != 3 {
		t.Errorf("%d calls for 3 requests: API errors were retried", calls)
	}
	// Names are path-escaped, never interpreted as paths.
	if _, err := c.GetBox(ctx, "../nodes"); !errors.Is(err, sdk.ErrUnauthenticated) {
		t.Errorf("escaped name: %v", err)
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	hits := 0
	c, srv := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	_ = srv
	if _, err := c.ListNodes(context.Background()); err == nil {
		t.Error("redirect accepted")
	}
	if hits != 1 {
		t.Errorf("redirect followed: %d requests", hits)
	}
}

// A wait survives transport failures while polling.
func TestWaitRidesOutTransportErrors(t *testing.T) {
	n := 0
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		switch {
		case n <= 3: // the first call and its two retries fail
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
		case n < 6:
			io.WriteString(w, `{"operationId":"op-1","box":"shop","phase":"Running"}`)
		default:
			io.WriteString(w, `{"operationId":"op-1","box":"shop","phase":"Failed","reason":"image pull failed"}`)
		}
	})
	r, err := c.WaitOperation(context.Background(), "op-1", sdk.WaitOptions{PollInterval: time.Millisecond})
	if err != nil || r.Phase != sdk.PhaseFailed || r.Reason != "image pull failed" {
		t.Errorf("wait = %+v, %v", r, err)
	}
}

func TestConfigValidation(t *testing.T) {
	for _, s := range []string{"http://h:1", "https://", "https://h/api", "https://u:p@h", "h:6443", "https://h?x=1"} {
		if _, err := sdk.New(sdk.Config{Server: s, CACertPEM: []byte("x")}); err == nil || !strings.Contains(err.Error(), "https://host") {
			t.Errorf("%q: %v", s, err)
		}
	}
	if _, err := sdk.New(sdk.Config{Server: "https://h:6443", CACertPEM: []byte("junk")}); err == nil {
		t.Error("accepted a CA without a certificate")
	}
	if _, err := sdk.ConfigFromFiles("https://h", "/nonexistent/ca.crt", "c", "k"); err == nil {
		t.Error("missing files accepted")
	}
	if _, err := (&sdk.Client{}).Apply(context.Background(), nil, sdk.ApplyOptions{IdempotencyKey: strings.Repeat("k", 129)}); err == nil {
		t.Error("129-character key accepted")
	}
}
