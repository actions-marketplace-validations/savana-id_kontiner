package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/execstream"
	"github.com/savana-id/kontiner/internal/master"
)

func runForward(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt port-forward", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, `Usage: kt port-forward [--box BOX] service/NAME|workload/NAME|instance/ID LOCAL:REMOTE
Listen on 127.0.0.1 until Ctrl-C (operator only). Services rotate ready
replicas per TCP connection. Workloads pin one ready instance. Use the
Service port for a service, or the application port otherwise.
  kt port-forward --box shop service/web 8080:80`)
		fs.PrintDefaults()
	}
	o := connFlags(fs)
	var box string
	fs.StringVar(&box, "box", "", "select a Box")
	fs.StringVar(&box, "b", "", "short for --box")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	kind, name, _ := strings.Cut(fs.Arg(0), "/")
	local, remote, _ := strings.Cut(fs.Arg(1), ":")
	lp, _ := strconv.Atoi(local)
	rp, _ := strconv.Atoi(remote)
	if fs.NArg() != 2 || name == "" || strings.Contains(name, "/") || (kind != "service" && kind != "workload" && kind != "instance") || lp < 1 || lp > 65535 || rp < 1 || rp > 65535 {
		fs.Usage()
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	resolve := func() (master.ForwardTargets, error) {
		q := url.Values{"kind": {kind}, "name": {name}, "box": {box}, "port": {remote}}
		var t master.ForwardTargets
		err := c.JSON(ctx, "GET", "/api/v1/port-forward?"+q.Encode(), nil, &t)
		if err == nil && len(t.IDs) == 0 {
			err = fmt.Errorf("no forwarding targets")
		}
		return t, err
	}
	targets, err := resolve()
	if err != nil {
		return apiExit(err, stderr)
	}
	box = targets.Box
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", lp))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitFailed
	}
	defer ln.Close()
	closeListener := context.AfterFunc(ctx, func() { ln.Close() })
	defer closeListener()
	fmt.Fprintf(stdout, "Forwarding %s -> %s (%s) port %d\n", ln.Addr(), fs.Arg(0), box, rp)
	var wg sync.WaitGroup
	defer wg.Wait()
	var mu sync.Mutex
	report := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() == nil {
			fmt.Fprintln(stderr, "kt port-forward:", err)
		}
	}
	var cursor forwardCursor
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			report(err)
			stop()
			return deploy.ExitFailed
		}
		id, port, err := cursor.pick(kind, targets, resolve)
		if err != nil {
			conn.Close()
			report(err)
			continue
		}
		wg.Go(func() {
			defer conn.Close()
			if err := forwardStream(ctx, c, conn, id, port); err != nil {
				report(err)
			}
		})
	}
}

func forwardStream(ctx context.Context, c *client.Client, conn net.Conn, id string, port int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	go func() {
		out := execstream.NewWriter(pw, nil)
		if err := out.JSON(execstream.Start, execstream.Session{Instance: id, ForwardPort: port, Stdin: true}); err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(out.Stream(execstream.Stdin), conn); err != nil {
			cancel()
			return
		}
		_ = out.Frame(execstream.Close, nil)
	}()
	body, err := c.Stream(ctx, "/api/v1/exec/session", api.SessionContentType, pr, sessionHeaderWait)
	if err != nil {
		return err
	}
	defer body.Close()
	for {
		typ, p, err := execstream.Read(body)
		if err != nil {
			return err
		}
		switch typ {
		case execstream.Stdout:
			if _, err := conn.Write(p); err != nil {
				return err
			}
		case execstream.Exit:
			var res execstream.Result
			if err := json.Unmarshal(p, &res); err != nil {
				return err
			}
			if res.Error != "" || res.ExitCode != 0 {
				return fmt.Errorf("%s:%d: %s", id, port, res.Error)
			}
			return nil
		default:
			return fmt.Errorf("unexpected port-forward frame %d", typ)
		}
	}
}

// Only the accept loop advances the cursor. Existing streams keep their backend.
type forwardCursor uint64

func (next *forwardCursor) pick(kind string, pinned master.ForwardTargets, resolve func() (master.ForwardTargets, error)) (string, int, error) {
	if kind != "service" {
		return pinned.IDs[0], pinned.Port, nil
	}
	current, err := resolve()
	if err != nil {
		return "", 0, err
	}
	id := current.IDs[uint64(*next)%uint64(len(current.IDs))]
	*next++
	return id, current.Port, nil
}
