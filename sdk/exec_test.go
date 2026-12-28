package sdk_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/execstream"
	"github.com/savana-id/kontiner/internal/logrelay"
	"github.com/savana-id/kontiner/sdk"
)

// runOnWorker applies the shop Box, answers commands with run and session,
// and returns the ID of an instance.
func (c *cluster_) runOnWorker(t *testing.T, op *sdk.Client, run func(context.Context, logrelay.ExecRequest) logrelay.ExecResult,
	session func(context.Context, execstream.Session, agent.SessionIO) execstream.Result) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "1.0", 1)), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	wl, err := op.GetWorkload(ctx, "shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	lctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&agent.LogServer{API: c.worker, Dir: filepath.Join(c.workerDir, "instances"), Exec: run, Session: session}).Run(lctx)
	}()
	t.Cleanup(func() { stop(); <-done })
	return wl.Instances[0].ID
}

func TestExec(t *testing.T) {
	cl := startCluster(t)
	op, ci := cl.client(t, "alice", ca.RoleOperator), cl.client(t, "ci", ca.RoleDeployer)
	begun, release := make(chan struct{}), make(chan struct{})
	id := cl.runOnWorker(t, op, func(_ context.Context, r logrelay.ExecRequest) logrelay.ExecResult {
		switch r.Command[0] {
		case "gone":
			return logrelay.ExecResult{Error: "no such program"}
		case "slow":
			return logrelay.ExecResult{ExitCode: 137, TimedOut: r.TimeoutSeconds == 2, Truncated: true}
		case "hang":
			close(begun)
			<-release
		}
		return logrelay.ExecResult{ExitCode: 3, Stdout: []byte(strings.Join(r.Command, "|")), Stderr: []byte{0xff, 0}}
	}, nil)
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	r, err := op.Exec(ctx, id, []string{"echo", "a b", ""}, sdk.ExecOptions{})
	if err != nil || r.Instance != id || r.Node != "w1" || r.ExitCode != 3 || string(r.Stdout) != "echo|a b|" || !bytes.Equal(r.Stderr, []byte{0xff, 0}) || r.TimedOut || r.Truncated {
		t.Errorf("exec: %+v %v", r, err)
	}
	if r, err := op.Exec(ctx, id, []string{"slow"}, sdk.ExecOptions{Timeout: 2 * time.Second}); err != nil || !r.TimedOut || !r.Truncated {
		t.Errorf("a timeout: %+v %v", r, err)
	}
	if _, err := op.Exec(ctx, id, []string{"gone"}, sdk.ExecOptions{}); !errors.Is(err, sdk.ErrConflict) || !strings.Contains(err.Error(), "no such program") {
		t.Errorf("could not run: %v", err)
	}
	if _, err := ci.Exec(ctx, id, []string{"id"}, sdk.ExecOptions{}); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("a deployer: %v", err)
	}
	if _, err := op.Exec(ctx, "shop-web-nope", []string{"id"}, sdk.ExecOptions{}); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("no such instance: %v", err)
	}
	for _, x := range []struct {
		command []string
		timeout time.Duration
	}{{nil, 0}, {[]string{""}, 0}, {[]string{"a\x00"}, 0}, {[]string{"id"}, 11 * time.Minute}, {[]string{"id"}, -time.Second}, {[]string{"id"}, 1500 * time.Millisecond}} {
		if _, err := op.Exec(ctx, id, x.command, sdk.ExecOptions{Timeout: x.timeout}); !errors.Is(err, sdk.ErrInvalid) {
			t.Errorf("%q for %s: %v", x.command, x.timeout, err)
		}
	}
	hctx, leave := context.WithCancel(ctx)
	go func() { <-begun; leave() }()
	if _, err := op.Exec(hctx, id, []string{"hang"}, sdk.ExecOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// A command whose answer is lost is not run again.
func TestExecOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()
	c, err := sdk.New(sdk.Config{Server: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatal(err)
	}
	var te *sdk.TransportError
	if _, err := c.Exec(context.Background(), "a", []string{"id"}, sdk.ExecOptions{}); !errors.As(err, &te) {
		t.Errorf("exec: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.StartSession(ctx, "a", []string{"id"}, sdk.SessionOptions{Stdin: true}); err == nil {
		t.Error("a session without an answer")
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("%d calls, want 2", n)
	}
}

func TestSession(t *testing.T) {
	cl := startCluster(t)
	op, ci := cl.client(t, "alice", ca.RoleOperator), cl.client(t, "ci", ca.RoleDeployer)
	started, stopped := make(chan execstream.Session, 8), make(chan struct{}, 8)
	id := cl.runOnWorker(t, op, nil, func(ctx context.Context, s execstream.Session, sio agent.SessionIO) execstream.Result {
		started <- s
		switch s.Command[0] {
		case "gone":
			return execstream.Result{ExitCode: 255, Error: "no such program"}
		case "hang":
			io.WriteString(sio.Stdout, "ready")
			<-ctx.Done()
			stopped <- struct{}{}
			return execstream.Result{ExitCode: 129}
		case "upper":
			if sio.Stdin != nil {
				in, _ := io.ReadAll(sio.Stdin)
				sio.Stdout.Write(bytes.ToUpper(in))
			}
			io.WriteString(sio.Stderr, "warn")
			return execstream.Result{ExitCode: 7}
		}
		cmd := exec.CommandContext(ctx, "sh", "-c", `stty size; echo "TERM=$TERM"; read x; stty size; echo "got:$x"; exit 4`)
		cmd.Env = append(os.Environ(), "TERM="+s.Term)
		return agent.RunSession(ctx, cmd, s, sio)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	// Input of more than one frame, both outputs, and the exit code.
	var out, errs bytes.Buffer
	s, err := op.StartSession(ctx, id, []string{"upper", "x y"}, sdk.SessionOptions{Stdin: true, Stdout: &out, Stderr: &errs})
	if err != nil {
		t.Fatal(err)
	}
	if got := <-started; got.Instance != id || !slices.Equal(got.Command, []string{"upper", "x y"}) || !got.Stdin || got.TTY {
		t.Errorf("the worker got %+v", got)
	}
	in := bytes.Repeat([]byte("abcdefg\n"), 20_000)
	go func() {
		if n, err := s.Write(in); err != nil || n != len(in) {
			t.Errorf("write: %d %v", n, err)
		}
		s.CloseStdin()
	}()
	if code, err := s.Wait(); code != 7 || err != nil || !bytes.Equal(out.Bytes(), bytes.ToUpper(in)) || errs.String() != "warn" {
		t.Errorf("wait: %d %v, %d bytes, %q", code, err, out.Len(), errs.String())
	}
	if _, err := s.Write([]byte("more")); err == nil {
		t.Error("wrote to a session that has ended")
	}
	if err := s.Close(); err != nil {
		t.Errorf("close again: %v", err)
	}

	// No input, and nobody reads the output.
	if s, err = op.StartSession(ctx, id, []string{"upper"}, sdk.SessionOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := <-started; got.Stdin {
		t.Error("input was offered")
	}
	if code, err := s.Wait(); code != 7 || err != nil {
		t.Errorf("no input: %d %v", code, err)
	}

	if s, err = op.StartSession(ctx, id, []string{"gone"}, sdk.SessionOptions{}); err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := s.Wait(); err == nil || err.Error() != "no such program" {
		t.Errorf("could not run: %v", err)
	}

	// Refused before a worker is asked.
	if _, err := ci.StartSession(ctx, id, []string{"sh"}, sdk.SessionOptions{}); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("a deployer: %v", err)
	}
	if _, err := op.StartSession(ctx, "shop-web-nope", []string{"sh"}, sdk.SessionOptions{}); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("no such instance: %v", err)
	}
	for _, x := range [][]string{nil, {"sh", strings.Repeat("x", 40<<10)}} {
		if _, err := op.StartSession(ctx, id, x, sdk.SessionOptions{}); !errors.Is(err, sdk.ErrInvalid) {
			t.Errorf("a bad command: %v", err)
		}
	}
	if _, err := op.StartSession(ctx, id, []string{"sh"}, sdk.SessionOptions{Term: "a b"}); !errors.Is(err, sdk.ErrInvalid) {
		t.Errorf("a bad TERM: %v", err)
	}
	if len(started) != 0 {
		t.Error("the worker ran a refused command")
	}

	// The end of ctx, and Close, stop the command.
	for _, how := range []string{"ctx", "close"} {
		hctx, leave := context.WithCancel(ctx)
		defer leave()
		ready := make(chan struct{})
		s, err := op.StartSession(hctx, id, []string{"hang"}, sdk.SessionOptions{Stdin: true, Stdout: writer(func([]byte) { close(ready) })})
		if err != nil {
			t.Fatal(err)
		}
		<-started
		go func() {
			<-ready
			if how == "ctx" {
				leave()
			} else {
				s.Close()
			}
		}()
		if _, err := s.Wait(); err == nil {
			t.Errorf("%s: Wait has no error", how)
		}
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the command still runs", how)
		}
	}

	// A terminal, whose size changes.
	out.Reset()
	seen := make(chan struct{})
	s, err = op.StartSession(ctx, id, []string{"sh"}, sdk.SessionOptions{Stdin: true, TTY: true, Cols: 111, Rows: 33, Term: "xterm-256color", Stdout: writer(func(p []byte) {
		had := strings.Contains(out.String(), "TERM=")
		out.Write(p)
		if !had && strings.Contains(out.String(), "TERM=") {
			close(seen)
		}
	})})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	go func() {
		<-seen
		s.Resize(90, 20)
		time.Sleep(200 * time.Millisecond)
		s.Write([]byte("hi\r"))
	}()
	code, err := s.Wait()
	if code != 4 || err != nil {
		t.Errorf("terminal: %d %v", code, err)
	}
	for _, want := range []string{"33 111", "TERM=xterm-256color", "20 90", "got:hi"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in %q", want, out.String())
		}
	}
}

// Answers that no master of ours sends must not hang or fill the memory.
func TestSessionBrokenStream(t *testing.T) {
	frame := func(typ byte, n uint32, p string) string {
		return string(binary.BigEndian.AppendUint32([]byte{typ}, n)) + p
	}
	for name, stream := range map[string]string{"nothing": "", "half a header": "\x10\x00", "half a frame": frame(16, 9, "abc"),
		"too large": frame(16, 1<<31, ""), "exit without JSON": frame(18, 1, "x")} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NewResponseController(w).EnableFullDuplex()
			io.WriteString(w, stream)
		}))
		c, err := sdk.New(sdk.Config{Server: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.StartSession(context.Background(), "a", []string{"sh"}, sdk.SessionOptions{})
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if code, err := s.Wait(); err == nil {
			t.Errorf("%s: exit code %d", name, code)
		}
		srv.Close()
	}
}

type writer func([]byte)

func (w writer) Write(p []byte) (int, error) { w(p); return len(p), nil }
