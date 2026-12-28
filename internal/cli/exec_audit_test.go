package cli

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/execstream"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// A password on the command line of kt exec reaches neither the master's nor
// the worker's log, whether the command succeeds, fails, or cannot run. Who,
// where, which program, and the result stay.
func TestExecLogsNoArguments(t *testing.T) {
	const password = "dummy-Passw0rd"
	master, worker := &logBuffer{}, &logBuffer{}
	log.SetOutput(master)
	defer log.SetOutput(os.Stderr)
	_, w, data, id := sessionEnv(t)

	// The command decides the result; its error quotes it, as a real one can.
	outcome := func(cmd []string) (code int, problem string) {
		switch cmd[len(cmd)-1] {
		case "fail":
			return 7, ""
		case "broken":
			return 255, fmt.Sprintf("cannot run %q", cmd)
		}
		return 0, ""
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances"), Log: worker,
		Exec: func(_ context.Context, r logrelay.ExecRequest) logrelay.ExecResult {
			code, problem := outcome(r.Command)
			return logrelay.ExecResult{ExitCode: code, Error: problem}
		},
		Session: func(_ context.Context, s execstream.Session, sio agent.SessionIO) execstream.Result {
			go func() {
				for range sio.Resize {
				}
			}()
			if sio.Stdin != nil {
				_, _ = io.Copy(io.Discard, sio.Stdin)
			}
			code, problem := outcome(s.Command)
			return execstream.Result{ExitCode: code, Error: problem}
		}}).Run(ctx)

	for _, c := range []struct {
		name    string
		args    []string // before the instance
		command []string
		code    int
		start   string // what the master logs, as patterns
		end     string
	}{
		{"succeeds", nil, []string{"mysql", "-p" + password, "ok"}, 0, `exec in ID on w1: "mysql"`, `exec in ID on w1: "mysql" ended after \d+s: exit 0`},
		{"fails", nil, []string{"mysql", "-p" + password, "fail"}, 7, `exec in ID on w1: "mysql"`, `exec in ID on w1: "mysql" ended after \d+s: exit 7`},
		{"cannot run", nil, []string{"mysql", "-p" + password, "broken"}, -1, `exec in ID on w1: "mysql"`, `exec in ID on w1: "mysql" ended after \d+s: could not run`},
		{"one argument", nil, []string{"mysql -p" + password}, 0, `exec in ID on w1: "mysql"`, `exec in ID on w1: "mysql" ended after \d+s: exit 0`},
		{"session succeeds", []string{"-i"}, []string{"psql", password, "ok"}, 0, `exec session \w+ in ID on w1 \(stdin\): "psql"`, `exec session \w+ in ID on w1 ended after \d+s: exit 0`},
		{"session fails", []string{"-i"}, []string{"psql", password, "fail"}, 7, `exec session \w+ in ID on w1 \(stdin\): "psql"`, `exec session \w+ in ID on w1 ended after \d+s: exit 7`},
		{"session cannot run", []string{"-i"}, []string{"psql", password, "broken"}, 255, `exec session \w+ in ID on w1 \(stdin\): "psql"`, `exec session \w+ in ID on w1 ended after \d+s: exit 255 \(could not run\)`},
	} {
		master.reset()
		worker.reset()
		withStdin(t, strings.NewReader(password+"\n")) // typed input is not logged either
		code, _, stderr := run(append(append(append([]string{"exec"}, c.args...), id, "--"), c.command...)...)
		if (c.code >= 0 && code != c.code) || (c.code < 0 && code == 0) {
			t.Errorf("%s: exit %d, want %d: %s", c.name, code, c.code, stderr)
		}
		if strings.Contains(c.name, "cannot run") && !strings.Contains(stderr, "cannot run") {
			t.Errorf("%s: the caller does not see why: %q", c.name, stderr)
		}
		// The end of a session is logged just after the client has its answer.
		waitUntil(t, func() bool { return strings.Contains(master.String(), "ended after") })
		for _, want := range []string{c.start, c.end} {
			re := regexp.MustCompile(`(?m)^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d audit: ` + strings.ReplaceAll(want, "ID", id) + ` by [\w-]+ \(kontiner:operators\)$`)
			if !re.MatchString(master.String()) {
				t.Errorf("%s: the master's log does not match %s:\n%s", c.name, re, master)
			}
		}
		if !strings.Contains(worker.String(), "in "+id+": ") {
			t.Errorf("%s: the worker logs nothing: %q", c.name, worker)
		}
		for who, l := range map[string]*logBuffer{"master": master, "worker": worker} {
			if strings.Contains(l.String(), password) {
				t.Errorf("%s: the %s's log has the password:\n%s", c.name, who, l)
			}
		}
	}

	// A refused command is not quoted either.
	master.reset()
	if code, _, _ := run("exec", "nope-1", "--", "mysql", "-p"+password); code == 0 {
		t.Error("an unknown instance is accepted")
	}
	if l := master.String(); strings.Contains(l, password) || !strings.Contains(l, "POST /api/v1/exec -> 404 by ") {
		t.Errorf("refused: %q", l)
	}
}

func (l *logBuffer) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not within 5 s")
		}
	}
}
