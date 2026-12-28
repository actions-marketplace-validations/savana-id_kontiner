package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// breaking is a worker's connection that can break at the worst moments.
type breaking struct {
	http.RoundTripper
	// loseAnswer: the master has sent an answer with a request in it, which
	// never arrives. The master cannot see that.
	loseAnswer atomic.Bool
	// refusePoll: the next poll that names a received request does not
	// reach the master.
	refusePoll atomic.Bool
	refused    atomic.Int32
	// old: the worker does not say what it received.
	old bool
}

var errBroken = errors.New("connection broken by the test")

func (b *breaking) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/log-requests") {
		return b.RoundTripper.RoundTrip(r)
	}
	if r.URL.Query().Get("received") != "" && b.refusePoll.CompareAndSwap(true, false) {
		b.refused.Add(1)
		return nil, errBroken
	}
	if b.old {
		r = r.Clone(r.Context())
		r.URL.RawQuery = "wait=20s"
	}
	resp, err := b.RoundTripper.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	if bytes.Contains(body, []byte(`"id"`)) && b.loseAnswer.CompareAndSwap(true, false) {
		return nil, errBroken
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// A worker's connection breaks while the master gives it a request. The
// caller gets an answer or an error soon, and no command runs twice.
func TestConnectionBreaksAtHandover(t *testing.T) {
	l := newLab(t)
	dir := t.TempDir()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatal(err)
	}
	syncer := syncerFor(t, dir, newFakeExec(), nil)
	if phase := l.converge(l.apply("1.0"), syncer); phase != "Succeeded" {
		t.Fatalf("apply = %s", phase)
	}
	ins, err := l.m.ListInstances()
	if err != nil || len(ins) == 0 {
		t.Fatalf("instances = %v, %v", ins, err)
	}
	id := ins[0].ID
	cert, key, _ := l.m.CA.IssueClient("alice", ca.RoleOperator)
	pair, _ := tls.X509KeyPair(cert, key)
	pool := x509.NewCertPool()
	pool.AddCert(l.m.CA.Cert)
	op := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: pool, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}}}
	exec := func(t *testing.T) (int, string) {
		t.Helper()
		if err := syncer.Sync(t.Context()); err != nil { // a fresh heartbeat
			t.Fatal(err)
		}
		b, _ := json.Marshal(api.ExecRequest{Instance: id, Command: []string{"backup"}})
		resp, err := op.Post(l.srv.URL+"/api/v1/exec", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("the caller got neither a result nor an error: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	start := func(t *testing.T, b *breaking, run func()) *atomic.Int32 {
		t.Helper()
		m, err := ConnectMaster(dir)
		if err != nil {
			t.Fatal(err)
		}
		b.RoundTripper = m.HTTP.Transport
		m.HTTP.Transport = b
		ran := new(atomic.Int32)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			(&LogServer{API: m, Dir: dir, Exec: func(context.Context, logrelay.ExecRequest) logrelay.ExecResult {
				ran.Add(1)
				if run != nil {
					run()
				}
				return logrelay.ExecResult{ExitCode: 7}
			}}).Run(ctx)
		}()
		t.Cleanup(func() { cancel(); <-done })
		return ran
	}

	t.Run("the request never arrives", func(t *testing.T) {
		b := &breaking{}
		b.loseAnswer.Store(true)
		ran := start(t, b, nil)
		code, body := exec(t)
		if code != http.StatusBadGateway || !strings.Contains(body, "not sent again") {
			t.Errorf("lost: %d %s", code, body)
		}
		if n := ran.Load(); n != 0 {
			t.Errorf("a command whose caller got an error ran %d times", n)
		}
		if code, body = exec(t); code != http.StatusOK || !strings.Contains(body, `"exitCode":7`) || ran.Load() != 1 {
			t.Errorf("the next command: %d %s, ran %d", code, body, ran.Load())
		}
	})
	t.Run("logs never asked for", func(t *testing.T) {
		b := &breaking{}
		b.loseAnswer.Store(true)
		start(t, b, nil)
		resp, err := op.Get(l.srv.URL + "/api/v1/logs?instance=" + id)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if body, _ := io.ReadAll(resp.Body); !strings.Contains(string(body), "broke; try again") {
			t.Errorf("logs: %s", body)
		}
	})
	t.Run("the connection breaks while the command runs", func(t *testing.T) {
		b := &breaking{}
		b.refusePoll.Store(true)
		ran := start(t, b, func() { time.Sleep(1500 * time.Millisecond) }) // past the poll after the broken one
		if code, body := exec(t); code != http.StatusOK || !strings.Contains(body, `"exitCode":7`) {
			t.Errorf("%d %s", code, body)
		}
		if ran.Load() != 1 || b.refused.Load() != 1 {
			t.Errorf("ran %d times, %d polls refused", ran.Load(), b.refused.Load())
		}
	})
	t.Run("an older worker", func(t *testing.T) {
		ran := start(t, &breaking{old: true}, nil)
		for range 2 {
			if code, body := exec(t); code != http.StatusOK {
				t.Errorf("%d %s", code, body)
			}
		}
		if ran.Load() != 2 {
			t.Errorf("ran %d times, want 2", ran.Load())
		}
	})
}
