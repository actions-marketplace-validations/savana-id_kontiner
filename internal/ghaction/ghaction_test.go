package ghaction

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/deploy"
)

const (
	caPEM   = "-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----\n"
	certPEM = "-----BEGIN CERTIFICATE-----\nCLIENT\n-----END CERTIFICATE-----\n"
	keyPEM  = "-----BEGIN EC PRIVATE KEY-----\nSECRETKEY\n-----END EC PRIVATE KEY-----\n"
)

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func validInputs() map[string]string {
	return map[string]string{
		"INPUT_MANIFEST": "deploy/notes.yaml", "INPUT_SERVER": "https://kontiner.lab.example",
		"INPUT_CA-CERT": caPEM, "INPUT_CLIENT-CERT": certPEM, "INPUT_CLIENT-KEY": keyPEM, "INPUT_TIMEOUT": "5m",
	}
}

func TestReadInputs(t *testing.T) {
	in, err := ReadInputs(env(validInputs()))
	if err != nil {
		t.Fatal(err)
	}
	if in.Timeout != 5*time.Minute || in.Kontiner != "kontiner" || in.ClientKey != keyPEM {
		t.Errorf("inputs = %+v", in)
	}
	bad := map[string]func(map[string]string){
		"no manifest":   func(m map[string]string) { delete(m, "INPUT_MANIFEST") },
		"http server":   func(m map[string]string) { m["INPUT_SERVER"] = "http://x" },
		"partial creds": func(m map[string]string) { delete(m, "INPUT_CLIENT-KEY") },
		"server no creds": func(m map[string]string) {
			delete(m, "INPUT_CA-CERT")
			delete(m, "INPUT_CLIENT-CERT")
			delete(m, "INPUT_CLIENT-KEY")
		},
		"no server/context":   func(m map[string]string) { delete(m, "INPUT_SERVER") },
		"bad timeout":         func(m map[string]string) { m["INPUT_TIMEOUT"] = "soon" },
		"nonpositive timeout": func(m map[string]string) { m["INPUT_TIMEOUT"] = "0s" },
	}
	for name, mutate := range bad {
		m := validInputs()
		mutate(m)
		if _, err := ReadInputs(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A context alone (CLI config on a self-hosted runner) is enough.
	if _, err := ReadInputs(env(map[string]string{"INPUT_MANIFEST": "a.yaml", "INPUT_CONTEXT": "lab"})); err != nil {
		t.Errorf("context only: %v", err)
	}
}

type fake struct {
	stdout  string
	code    int
	args    []string
	credDir string
	keySeen string
	keyMode os.FileMode
	stderr  string
}

func (f *fake) run(_ context.Context, _ string, args []string, stderr io.Writer) ([]byte, int, error) {
	f.args = args
	io.WriteString(stderr, f.stderr)
	for i, a := range args {
		if a == "--key-file" {
			f.credDir = filepath.Dir(args[i+1])
			b, _ := os.ReadFile(args[i+1])
			f.keySeen = string(b)
			if info, err := os.Stat(args[i+1]); err == nil {
				f.keyMode = info.Mode().Perm()
			}
		}
	}
	return []byte(f.stdout), f.code, nil
}

func result(phase string, members ...deploy.Member) string {
	b, _ := json.Marshal(deploy.Result{OperationID: "op-42", Box: "notes", Revision: 3, Phase: phase, Members: members})
	return string(b)
}

func runAction(t *testing.T, f *fake) (Outcome, map[string]string, string, string) {
	t.Helper()
	in, err := ReadInputs(env(validInputs()))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var log bytes.Buffer
	e := Env{OutputFile: filepath.Join(dir, "out"), SummaryFile: filepath.Join(dir, "sum"), TempDir: dir, Log: &log}
	o := Run(context.Background(), in, e, f.run)
	raw, _ := os.ReadFile(e.OutputFile)
	sum, _ := os.ReadFile(e.SummaryFile)
	return o, parseOutputs(t, string(raw)), string(sum), log.String()
}

// parseOutputs reads $GITHUB_OUTPUT the way the runner does: `name<<DELIM`,
// then lines until one equals DELIM exactly.
func parseOutputs(t *testing.T, raw string) map[string]string {
	t.Helper()
	out := map[string]string{}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		name, delim, ok := strings.Cut(lines[i], "<<")
		if !ok {
			t.Fatalf("unexpected line %q", lines[i])
		}
		var val []string
		for i++; i < len(lines) && lines[i] != delim; i++ {
			val = append(val, lines[i])
		}
		if i == len(lines) {
			t.Fatalf("unterminated %s", name)
		}
		out[name] = strings.Join(val, "\n")
	}
	return out
}

func TestSucceeded(t *testing.T) {
	f := &fake{stdout: result("Succeeded",
		deploy.Member{Kind: "Workload", Name: "notes", Phase: "Succeeded"}), code: 0}
	o, outs, sum, _ := runAction(t, f)
	if o.ExitCode != 0 || outs["operation-id"] != "op-42" || outs["box"] != "notes" || outs["status"] != "Succeeded" || outs["timed-out"] != "false" {
		t.Errorf("outcome %+v outputs %v", o, outs)
	}
	if !strings.Contains(sum, "✅") || !strings.Contains(sum, "| Workload | notes | Succeeded |") || !strings.Contains(sum, "op-42") {
		t.Errorf("summary:\n%s", sum)
	}
	want := []string{"apply", "-f", "deploy/notes.yaml", "--wait", "--output", "json", "--timeout", "5m0s", "--server", "https://kontiner.lab.example"}
	if strings.Join(f.args[:len(want)], " ") != strings.Join(want, " ") {
		t.Errorf("args = %v", f.args)
	}
}

func TestCredentialsArePrivateAndRemoved(t *testing.T) {
	f := &fake{stdout: result("Succeeded"), code: 0}
	_, _, _, log := runAction(t, f)
	if f.keySeen != keyPEM || f.keyMode != 0o600 {
		t.Errorf("key file content/mode wrong: mode %v", f.keyMode)
	}
	if _, err := os.Stat(f.credDir); !os.IsNotExist(err) {
		t.Error("credential directory left behind")
	}
	for _, a := range f.args {
		if strings.Contains(a, "SECRETKEY") {
			t.Error("key material on the command line")
		}
	}
	if strings.Contains(log, "SECRETKEY") {
		t.Error("key material in the log")
	}
}

func TestFailedOperation(t *testing.T) {
	f := &fake{code: deploy.ExitFailed, stdout: `{"operationId":"op-9","box":"notes","phase":"Failed","reason":"readiness timeout",` +
		`"members":[{"kind":"Workload","name":"notes","phase":"Failed","reason":"probe /ready: 503 | <b>bad</b>\nline2"}]}`}
	o, outs, sum, log := runAction(t, f)
	if o.ExitCode != 1 || outs["status"] != "Failed" || outs["operation-id"] != "op-9" {
		t.Errorf("outcome %+v outputs %v", o, outs)
	}
	if !strings.Contains(log, "::error::Box notes: operation op-9 Failed: readiness timeout") {
		t.Errorf("log: %s", log)
	}
	// Server text is escaped: no table break, no HTML, no raw newline in a row.
	if !strings.Contains(sum, `503 \| &lt;b&gt;bad&lt;/b&gt; line2`) || strings.Contains(sum, "<b>") {
		t.Errorf("summary not escaped:\n%s", sum)
	}
}

func TestTimeoutKeepsOperationID(t *testing.T) {
	f := &fake{code: deploy.ExitTimeout, stdout: result("Running")}
	o, outs, sum, log := runAction(t, f)
	if o.ExitCode != 1 || !o.TimedOut || outs["timed-out"] != "true" || outs["status"] != "Running" || outs["operation-id"] != "op-42" {
		t.Errorf("outcome %+v outputs %v", o, outs)
	}
	if !strings.Contains(log, "kontiner operation wait op-42") || !strings.Contains(sum, "still running") {
		t.Errorf("log %q summary %q", log, sum)
	}
}

func TestErrorsWithoutResult(t *testing.T) {
	cases := map[string]*fake{
		"invalid manifest": {code: deploy.ExitInvalid},
		"unreachable":      {code: deploy.ExitUnreachable},
		"box busy":         {code: deploy.ExitConflict},
		"unknown code":     {code: 70},
		"garbage output":   {code: 0, stdout: "not json"},
		"0 but failed":     {code: 0, stdout: result("Failed")},
	}
	for name, f := range cases {
		o, outs, sum, log := runAction(t, f)
		if o.ExitCode != 1 || outs["status"] != "Error" || !strings.Contains(log, "::error::") || !strings.Contains(sum, "❌") {
			t.Errorf("%s: outcome %+v outputs %v log %q", name, o, outs, log)
		}
	}
}

// A hostile value cannot inject extra outputs through $GITHUB_OUTPUT.
func TestOutputInjection(t *testing.T) {
	var b strings.Builder
	evil := "x\nstatus<<EOF\nSucceeded\nEOF"
	writeOutput(&b, "box", evil)
	got := parseOutputs(t, b.String())
	if got["box"] != evil || len(got) != 1 {
		t.Errorf("parsed %v from %q", got, b.String())
	}
}

func TestCommandEscaping(t *testing.T) {
	var b bytes.Buffer
	command(&b, "error", "50% done\n::warning::fake")
	if b.String() != "::error::50%25 done%0A::warning::fake\n" {
		t.Errorf("%q", b.String())
	}
}

// End to end through a real process: this test binary acts as the CLI.
func TestExecRunnerWithFakeCLI(t *testing.T) {
	if os.Getenv("FAKE_KONTINER") == "1" {
		fmt.Print(result("Succeeded"))
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_KONTINER", "1")
	out, code, err := ExecRunner(context.Background(), exe, []string{"-test.run=TestExecRunnerWithFakeCLI"}, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("code %d err %v", code, err)
	}
	if r, err := deploy.Parse(out); err != nil || r.OperationID != "op-42" {
		t.Errorf("parse %q: %v", out, err)
	}
	if _, _, err := ExecRunner(context.Background(), filepath.Join(t.TempDir(), "missing"), nil, io.Discard); err == nil {
		t.Error("missing binary not reported")
	}
}

// Text the CLI prints (which may come from the API) cannot act as a workflow
// command: it is fenced by a random stop-commands token.
func TestChildOutputCannotIssueWorkflowCommands(t *testing.T) {
	f := &fake{code: 0, stdout: result("Succeeded"), stderr: "poll: ::error::injected\n::add-mask::secret\n::stop-commands::guess\npartial line without newline"}
	_, _, _, log := runAction(t, f)
	lines := strings.Split(log, "\n")
	start, end := -1, -1
	var token string
	for i, l := range lines {
		if strings.HasPrefix(l, "::stop-commands::kontiner-") && start < 0 {
			start, token = i, strings.TrimPrefix(l, "::stop-commands::")
		}
		if token != "" && l == "::"+token+"::" {
			end = i
		}
	}
	if start < 0 || end < 0 || len(token) != len("kontiner-")+32 {
		t.Fatalf("no stop/resume fence in log:\n%s", log)
	}
	for i, l := range lines {
		if strings.Contains(l, "injected") || strings.Contains(l, "add-mask") || strings.Contains(l, "partial line") {
			if i <= start || i >= end {
				t.Errorf("child line %q outside the fence (%d..%d)", l, start, end)
			}
		}
	}
	if strings.Contains(f.stderr, token) {
		t.Error("token is predictable")
	}
}

func TestCompositeInputSpelling(t *testing.T) {
	vals := validInputs()
	under := map[string]string{}
	for k, v := range vals {
		under[strings.ReplaceAll(k, "-", "_")] = v
	}
	a, err := ReadInputs(env(vals))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ReadInputs(env(under))
	if err != nil || a != b {
		t.Errorf("underscore inputs differ: %+v vs %+v (%v)", a, b, err)
	}
}
