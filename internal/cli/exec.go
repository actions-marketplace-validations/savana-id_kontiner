package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/deploy"
)

const execUsage = `Usage: kt exec [--timeout 30s] INSTANCE [--] COMMAND [ARG...]

Run COMMAND inside a running instance (kt get instances lists IDs), on
whichever worker runs it, and print its output. kt exits with the command's
exit code. There is no terminal and no stdin: the command runs to
completion, at most --timeout (up to 10m), and up to 320 KiB of stdout and
of stderr is returned. Needs an operator identity; the master logs each
exec. Options go before INSTANCE.

Examples:
  kt exec box1-foo-7c1567af -- wget -qO- http://bar:8080/
  kt exec --timeout 2m pg-primary-0a1b2c3d -- psql -U postgres -c 'select 1'
`

func runExec(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt exec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, execUsage)
		fmt.Fprintln(stderr)
		fs.PrintDefaults()
	}
	timeout := fs.Duration("timeout", 30*time.Second, "stop the command after this long (1s–10m)")
	o := connFlags(fs)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	rest := fs.Args()
	if len(rest) > 1 && rest[1] == "--" {
		rest = append(rest[:1:1], rest[2:]...)
	}
	if len(rest) < 2 || rest[0] == "" || rest[1] == "" {
		fs.Usage()
		return deploy.ExitInvalid
	}
	if *timeout < time.Second || *timeout > 10*time.Minute {
		fmt.Fprintln(stderr, "kt exec: --timeout must be between 1s and 10m")
		return deploy.ExitInvalid
	}
	instance, command := rest[0], rest[1:]

	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The master answers when the command ends: wait for the command, the
	// worker's next poll, and the stop of a command that overran.
	c = c.WithResponseTimeout(*timeout + time.Minute)
	var res api.ExecResponse
	req := api.ExecRequest{Instance: instance, Command: command, TimeoutSeconds: int(timeout.Round(time.Second) / time.Second)}
	if err := c.JSON(ctx, http.MethodPost, "/api/v1/exec", req, &res); err != nil {
		return apiExit(err, stderr)
	}
	_, _ = stdout.Write(res.Stdout)
	_, _ = stderr.Write(res.Stderr)
	if res.Truncated {
		fmt.Fprintln(stderr, "kt exec: output was cut at 320 KiB per stream")
	}
	if res.TimedOut {
		fmt.Fprintf(stderr, "kt exec: stopped after %s (--timeout)\n", *timeout)
	}
	if res.ExitCode < 0 || res.ExitCode > 255 {
		return 255
	}
	return res.ExitCode
}
