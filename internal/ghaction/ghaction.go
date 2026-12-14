// Package ghaction implements the kontiner-deploy GitHub Action: it runs
// `kontiner apply -f MANIFEST --wait --output json` with the server and
// credentials from repository secrets, then publishes the operation ID and Box
// status as step outputs and as a job summary.
//
// Inputs arrive as INPUT_* environment variables (GitHub's convention).
// Credentials are PEM text from secrets, written to a private temporary
// directory for the CLI and removed afterwards; they are never placed on the
// command line or in outputs.
package ghaction

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/deploy"
)

// Inputs are the action inputs.
type Inputs struct {
	Manifest   string        // path to the Box manifest, relative to the workspace
	Context    string        // optional kontiner context name
	Server     string        // API URL, e.g. https://kontiner.lab.example
	CACert     string        // PEM: cluster CA
	ClientCert string        // PEM: CI client certificate
	ClientKey  string        // PEM: CI client key
	Timeout    time.Duration // how long to wait; the operation continues after
	Kontiner   string        // CLI binary; default "kontiner"
}

// raw returns INPUT_<NAME>, accepting both the runner's own spelling for
// hyphenated names (INPUT_CA-CERT, as for JavaScript/Docker actions) and the
// underscore form a composite action passes through env (INPUT_CA_CERT).
func raw(getenv func(string) string, name string) string {
	n := "INPUT_" + strings.ToUpper(name)
	if v := getenv(n); v != "" {
		return v
	}
	return getenv(strings.ReplaceAll(n, "-", "_"))
}

func input(getenv func(string) string, name string) string {
	return strings.TrimSpace(raw(getenv, name))
}

// ReadInputs reads and validates INPUT_* variables.
func ReadInputs(getenv func(string) string) (Inputs, error) {
	in := Inputs{
		Manifest:   input(getenv, "manifest"),
		Context:    input(getenv, "context"),
		Server:     input(getenv, "server"),
		CACert:     raw(getenv, "ca-cert"),
		ClientCert: raw(getenv, "client-cert"),
		ClientKey:  raw(getenv, "client-key"),
		Kontiner:   input(getenv, "kontiner"),
	}
	if in.Kontiner == "" {
		in.Kontiner = "kontiner"
	}
	if in.Manifest == "" {
		return Inputs{}, errors.New("input manifest is required")
	}
	if in.Server == "" && in.Context == "" {
		return Inputs{}, errors.New("set input server (with credentials) or context")
	}
	if in.Server != "" && !strings.HasPrefix(in.Server, "https://") {
		return Inputs{}, errors.New("input server must be an https:// URL")
	}
	creds := 0
	for _, v := range []string{in.CACert, in.ClientCert, in.ClientKey} {
		if strings.TrimSpace(v) != "" {
			creds++
		}
	}
	if creds != 0 && creds != 3 {
		return Inputs{}, errors.New("ca-cert, client-cert, and client-key must be set together")
	}
	if in.Server != "" && creds == 0 {
		return Inputs{}, errors.New("input server needs ca-cert, client-cert, and client-key")
	}
	in.Timeout = 15 * time.Minute
	if t := input(getenv, "timeout"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil || d <= 0 {
			return Inputs{}, fmt.Errorf("input timeout %q is not a positive duration such as 10m", t)
		}
		in.Timeout = d
	}
	return in, nil
}

// Runner executes the CLI and returns its stdout and exit code. err is set
// only when the process could not run at all.
type Runner func(ctx context.Context, name string, args []string, stderr io.Writer) (stdout []byte, code int, err error)

// ExecRunner runs a real process.
func ExecRunner(ctx context.Context, name string, args []string, stderr io.Writer) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out.Bytes(), exit.ExitCode(), nil
	}
	if err != nil {
		return nil, -1, err
	}
	return out.Bytes(), 0, nil
}

// Env is the GitHub runner environment the action writes to.
type Env struct {
	OutputFile  string // $GITHUB_OUTPUT
	SummaryFile string // $GITHUB_STEP_SUMMARY
	TempDir     string // $RUNNER_TEMP
	Log         io.Writer
}

// Outcome is what the action reports.
type Outcome struct {
	Result   deploy.Result
	Status   string // Succeeded, Failed, Aborted, Running (timed out), or Error
	TimedOut bool
	ExitCode int // the action's own exit code: 0 only on Succeeded
}

// Run performs the deploy.
func Run(ctx context.Context, in Inputs, env Env, run Runner) Outcome {
	args := []string{"apply", "-f", in.Manifest, "--wait", "--output", "json", "--timeout", in.Timeout.String()}
	if in.Context != "" {
		args = append(args, "--context", in.Context)
	}
	if in.Server != "" {
		args = append(args, "--server", in.Server)
	}
	if in.CACert != "" {
		dir, cleanup, err := writeCredentials(env.TempDir, in)
		if err != nil {
			return fail(env, "write credentials: "+err.Error())
		}
		defer cleanup()
		args = append(args, "--ca-file", filepath.Join(dir, "ca.crt"),
			"--cert-file", filepath.Join(dir, "client.crt"), "--key-file", filepath.Join(dir, "client.key"))
	}

	// Leave the CLI a minute past its own timeout to print the result.
	runCtx, cancel := context.WithTimeout(ctx, in.Timeout+time.Minute)
	defer cancel()
	// The CLI's stderr carries text from the API (reasons, names). Pause
	// workflow-command processing around it with a random token, so no
	// line of it can act as a command (::error::, ::add-mask::, ...).
	token := randomToken()
	fmt.Fprintf(env.Log, "::stop-commands::%s\n", token)
	stdout, code, err := run(runCtx, in.Kontiner, args, env.Log)
	fmt.Fprintf(env.Log, "\n::%s::\n", token)
	if err != nil {
		return fail(env, "run kontiner: "+err.Error())
	}

	switch code {
	case deploy.ExitInvalid:
		return fail(env, "the manifest was rejected; nothing was applied")
	case deploy.ExitUnreachable:
		return fail(env, "the Kontiner API could not be reached, or refused this identity (expired certificate, wrong role, or a Box outside its scope); see the error above")
	case deploy.ExitConflict:
		return fail(env, "another operation is in progress on this Box; nothing was applied (see `kontiner operation get`, or retry later)")
	case deploy.ExitSucceeded, deploy.ExitFailed, deploy.ExitTimeout:
	default:
		return fail(env, fmt.Sprintf("kontiner apply exited with unexpected code %d", code))
	}
	res, err := deploy.Parse(stdout)
	if err != nil {
		return fail(env, err.Error())
	}

	o := Outcome{Result: res, Status: res.Phase}
	switch code {
	case deploy.ExitSucceeded:
		if res.Phase != "Succeeded" {
			return fail(env, fmt.Sprintf("apply exited 0 but operation %s is %s", res.OperationID, res.Phase))
		}
	case deploy.ExitTimeout:
		o.TimedOut, o.Status, o.ExitCode = true, "Running", 1
		command(env.Log, "error", fmt.Sprintf("Timed out after %s; operation %s keeps running. Follow it with: kontiner operation wait %s",
			in.Timeout, res.OperationID, res.OperationID))
	default:
		o.ExitCode = 1
		msg := fmt.Sprintf("Box %s: operation %s %s", res.Box, res.OperationID, res.Phase)
		if res.Reason != "" {
			msg += ": " + res.Reason
		}
		command(env.Log, "error", msg)
	}
	o.publish(env)
	return o
}

// Fail reports an error that stopped the deploy before or around the CLI:
// an error annotation, status=Error outputs, and exit code 1.
func Fail(env Env, msg string) Outcome { return fail(env, msg) }

func fail(env Env, msg string) Outcome {
	command(env.Log, "error", msg)
	o := Outcome{Status: "Error", ExitCode: 1}
	o.publish(env)
	return o
}

func (o Outcome) publish(env Env) {
	outputs := []struct{ k, v string }{
		{"operation-id", o.Result.OperationID},
		{"box", o.Result.Box},
		{"status", o.Status},
		{"timed-out", fmt.Sprint(o.TimedOut)},
	}
	if env.OutputFile != "" {
		var b strings.Builder
		for _, kv := range outputs {
			writeOutput(&b, kv.k, kv.v)
		}
		appendFile(env.OutputFile, b.String(), env.Log)
	}
	if env.SummaryFile != "" {
		appendFile(env.SummaryFile, o.summary(), env.Log)
	}
}

func appendFile(path, text string, log io.Writer) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_, err = f.WriteString(text)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		command(log, "warning", fmt.Sprintf("write %s: %v", filepath.Base(path), err))
	}
}

// writeOutput uses the heredoc form with a random delimiter so a value can
// never close the block early and inject other outputs.
func writeOutput(b *strings.Builder, name, value string) {
	for {
		delim := "ghadelim_" + randomHex(8)
		if !strings.Contains(value, delim) {
			fmt.Fprintf(b, "%s<<%s\n%s\n%s\n", name, delim, value, delim)
			return
		}
	}
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return hex.EncodeToString(buf)
}

// command writes a workflow command, escaping the message as GitHub requires.
func command(w io.Writer, kind, msg string) {
	if w == nil {
		return
	}
	r := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	fmt.Fprintf(w, "::%s::%s\n", kind, r.Replace(msg))
}

var cellEscaper = strings.NewReplacer("|", `\|`, "\r", " ", "\n", " ", "<", "&lt;", ">", "&gt;", "`", "'")

func cell(s string) string {
	if s == "" {
		return "–"
	}
	return cellEscaper.Replace(s)
}

func (o Outcome) summary() string {
	var b strings.Builder
	icon := map[string]string{"Succeeded": "✅", "Running": "⏳"}[o.Status]
	if icon == "" {
		icon = "❌"
	}
	r := o.Result
	fmt.Fprintf(&b, "### %s Kontiner deploy: %s\n\n", icon, cell(o.Status))
	if r.OperationID == "" {
		b.WriteString("No operation was started. See the step log.\n\n")
		return b.String()
	}
	fmt.Fprintf(&b, "| Box | Revision | Operation |\n| --- | --- | --- |\n| %s | %s | %s |\n\n",
		cell(r.Box), cell(revision(r.Revision)), cell(r.OperationID))
	if r.Reason != "" {
		fmt.Fprintf(&b, "**Reason:** %s\n\n", cell(r.Reason))
	}
	if o.TimedOut {
		fmt.Fprintf(&b, "The wait timed out; the operation is still running. Follow it with `kontiner operation wait %s`.\n\n", cell(r.OperationID))
	}
	if len(r.Members) > 0 {
		b.WriteString("| Kind | Name | Phase | Reason |\n| --- | --- | --- | --- |\n")
		for _, m := range r.Members {
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", cell(m.Kind), cell(m.Name), cell(m.Phase), cell(m.Reason))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func revision(r int64) string {
	if r == 0 {
		return ""
	}
	return fmt.Sprint(r)
}

// writeCredentials writes the PEM inputs to a fresh private directory.
func writeCredentials(base string, in Inputs) (string, func(), error) {
	dir, err := os.MkdirTemp(base, "kontiner-cred-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := os.Chmod(dir, 0o700); err != nil {
		cleanup()
		return "", nil, err
	}
	for name, pem := range map[string]string{"ca.crt": in.CACert, "client.crt": in.ClientCert, "client.key": in.ClientKey} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(pem), 0o600); err != nil {
			cleanup()
			return "", nil, err
		}
	}
	return dir, cleanup, nil
}

func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "kontiner-" + hex.EncodeToString(b)
}
