package sdk

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// ExecOptions tune Exec.
type ExecOptions struct {
	// Timeout stops the command: 1s to 10m, in whole seconds (default 30s).
	Timeout time.Duration
}

// ExecResult is how a command ended.
type ExecResult struct {
	Instance string `json:"instance"`
	Node     string `json:"node"`
	ExitCode int    `json:"exitCode"`
	Stdout   []byte `json:"stdout,omitempty"`
	Stderr   []byte `json:"stderr,omitempty"`
	// Truncated reports that output over 320 KiB per stream was left out.
	Truncated bool `json:"truncated,omitempty"`
	// TimedOut reports that the command was stopped at its timeout.
	TimedOut bool `json:"timedOut,omitempty"`
}

// Exec runs a command in an instance, without input, and waits for its end
// (operator identity only). A command that ran is not an error, whatever its
// ExitCode. The call is never sent twice: after a TransportError the command
// may have run. When ctx ends, a command that has begun goes on until its
// timeout; StartSession stops it.
func (c *Client) Exec(ctx context.Context, instance string, command []string, o ExecOptions) (*ExecResult, error) {
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if timeout%time.Second != 0 {
		return nil, fmt.Errorf("%w: ExecOptions.Timeout must be in whole seconds", ErrInvalid)
	}
	body, err := json.Marshal(struct {
		Instance       string   `json:"instance"`
		Command        []string `json:"command"`
		TimeoutSeconds int      `json:"timeoutSeconds"`
	}{instance, command, int(timeout / time.Second)})
	if err != nil {
		return nil, err
	}
	// The master answers after the command, the worker's next poll, and the
	// stop of a command that overran.
	long := *c
	hc := *c.http
	hc.Timeout = timeout + time.Minute
	long.http = &hc
	var r ExecResult
	h := http.Header{"Content-Type": {"application/json"}}
	if err := long.once(ctx, http.MethodPost, "/api/"+APIVersion+"/exec", h, body, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// SessionOptions tune StartSession.
type SessionOptions struct {
	// Stdin keeps the command's input open for Session.Write. Without it the
	// input is empty.
	Stdin bool
	// TTY runs the command on a terminal of Cols by Rows, whose kind is Term
	// (such as xterm-256color). All output is then Stdout.
	TTY        bool
	Cols, Rows uint16
	Term       string
	// Stdout and Stderr get the output during Wait; nil drops it. A slow one
	// slows the command down.
	Stdout, Stderr io.Writer
}

// Session is a command that runs in an instance. Write, CloseStdin, Resize,
// and Close may be called while Wait runs.
type Session struct {
	stop           context.CancelFunc
	out            io.ReadCloser
	stdout, stderr io.Writer

	mu sync.Mutex // one frame at a time
	in *io.PipeWriter
}

// The frames of a session, as in internal/execstream: a type, the length of
// the payload in 4 bytes, and the payload.
const (
	frameStart  = 1
	frameStdin  = 2
	frameClose  = 3
	frameResize = 4
	frameStdout = 16
	frameStderr = 17
	frameExit   = 18

	maxFrame = 32 << 10
	// sessionWait is how long the master may take to begin its answer: until
	// the worker has joined the session.
	sessionWait = time.Minute
)

type terminalSize struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// StartSession starts a command in an instance and streams its input and
// output (operator identity only). It returns once the worker has joined.
// Call Wait for the output and the exit code, and Close when done; the end
// of ctx also ends the session. Either stops a command that still runs. The
// master ends a session after 30 minutes without input or output.
func (c *Client) StartSession(ctx context.Context, instance string, command []string, o SessionOptions) (*Session, error) {
	start, err := json.Marshal(struct {
		Instance string       `json:"instance"`
		Command  []string     `json:"command"`
		Stdin    bool         `json:"stdin,omitempty"`
		TTY      bool         `json:"tty,omitempty"`
		Size     terminalSize `json:"size"`
		Term     string       `json:"term,omitempty"`
	}{instance, command, o.Stdin, o.TTY, terminalSize{o.Cols, o.Rows}, o.Term})
	if err != nil {
		return nil, err
	}
	if len(start) > maxFrame {
		return nil, fmt.Errorf("%w: the command is too long for a session", ErrInvalid)
	}
	sctx, stop := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	// When the connection breaks before the answer, the HTTP client waits for
	// the end of the input, even after sctx has ended.
	context.AfterFunc(sctx, func() { pw.CloseWithError(context.Canceled) })
	req, err := http.NewRequestWithContext(sctx, http.MethodPost, c.base+"/api/"+APIVersion+"/exec/session", pr)
	if err != nil {
		stop()
		return nil, err
	}
	// Without this, a server that refuses the session first waits for the end
	// of the input, which does not come.
	req.Close = true
	req.Header.Set("Content-Type", "application/x-kontiner-exec")
	req.Header.Set("User-Agent", c.agent)
	s := &Session{stop: stop, stdout: o.Stdout, stderr: o.Stderr, in: pw}
	go func() { // read once the request is under way; fails when it does
		if s.frame(frameStart, start) == nil && !o.Stdin {
			_ = s.CloseStdin()
		}
	}()
	hc := *c.http
	hc.Timeout = 0 // a session lasts as long as ctx
	late := time.AfterFunc(sessionWait, stop)
	res, err := hc.Do(req)
	inTime := late.Stop()
	if err == nil && res.StatusCode/100 == 2 && inTime {
		s.out = res.Body
		return s, nil
	}
	defer stop()
	defer pw.Close()
	switch {
	case err == nil:
		defer res.Body.Close()
		if res.StatusCode/100 != 2 {
			raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			return nil, apiError(res.StatusCode, raw)
		}
		fallthrough // it began to answer too late
	case !inTime:
		return nil, &TransportError{fmt.Errorf("no answer within %s", sessionWait)}
	case ctx.Err() != nil:
		return nil, ctx.Err()
	}
	return nil, &TransportError{err}
}

func (s *Session) frame(typ byte, p []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := binary.BigEndian.AppendUint32([]byte{typ}, uint32(len(p)))
	_, err := s.in.Write(append(b, p...))
	return err
}

// Write sends input to the command. It fails when the session has ended.
func (s *Session) Write(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		part := p[n:min(len(p), n+maxFrame)]
		if err := s.frame(frameStdin, part); err != nil {
			return n, err
		}
		n += len(part)
	}
	return n, nil
}

// CloseStdin ends the command's input, as Ctrl-D does in a terminal.
func (s *Session) CloseStdin() error { return s.frame(frameClose, nil) }

// Resize tells a command on a terminal the terminal's new size.
func (s *Session) Resize(cols, rows uint16) error {
	b, err := json.Marshal(terminalSize{cols, rows})
	if err != nil {
		return err
	}
	return s.frame(frameResize, b)
}

// Wait passes the output on until the command ends, and returns its exit
// code. An error says that the command could not run, or that the session
// broke before its end; the code then means nothing. Call it once.
func (s *Session) Wait() (exitCode int, err error) {
	defer s.Close()
	var head [5]byte
	for {
		if _, err := io.ReadFull(s.out, head[:]); err != nil {
			return 0, &TransportError{fmt.Errorf("the session ended without an exit code: %w", err)}
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > maxFrame {
			return 0, errors.New("sdk: exec session: frame too large")
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(s.out, p); err != nil {
			return 0, &TransportError{fmt.Errorf("the session ended without an exit code: %w", err)}
		}
		var w io.Writer
		switch head[0] {
		case frameStdout:
			w = s.stdout
		case frameStderr:
			w = s.stderr
		case frameExit:
			var end struct {
				ExitCode int    `json:"exitCode"`
				Error    string `json:"error"`
			}
			if err := json.Unmarshal(p, &end); err != nil {
				return 0, fmt.Errorf("sdk: exec session: exit code: %w", err)
			}
			if end.Error != "" {
				return 0, errors.New(end.Error)
			}
			return end.ExitCode, nil
		}
		if w != nil {
			if _, err := w.Write(p); err != nil {
				return 0, err
			}
		}
	}
}

// Close ends the session, and with it a command that still runs. It may be
// called more than once.
func (s *Session) Close() error {
	s.stop()
	_ = s.in.Close()
	return s.out.Close()
}
