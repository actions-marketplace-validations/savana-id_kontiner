package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/logrelay"
)

// kt exec: the master hands the command to the worker that runs the
// instance, through the same relay as kt logs (workers only connect out),
// and returns how it ended. No terminal and no stdin: a command runs to
// completion, bounded in time and output.
const (
	execDefaultTimeout = 30 * time.Second
	execMaxTimeout     = 10 * time.Minute
	// execAnswerSlack is how much longer than the command's timeout the
	// master waits for the worker: its next poll, the stop, and the reply.
	execAnswerSlack = 30 * time.Second
	execMaxArgs     = 256
	execMaxArgBytes = 64 << 10
)

// ExecRequest is the body of POST /api/v1/exec.
type ExecRequest struct {
	Instance string   `json:"instance"`
	Command  []string `json:"command"`
	// TimeoutSeconds bounds the command (default 30, at most 600).
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// ExecResponse is how the command ended on the worker.
type ExecResponse struct {
	Instance string `json:"instance"`
	Node     string `json:"node"`
	logrelay.ExecResult
}

// couldNotRun is the result in the audit log of a command that did not start.
const couldNotRun = "could not run"

// lostOnTheWay is the result of a command that the worker did not confirm.
const lostOnTheWay = "lost on the way to the worker"

func lostMessage(node string) string {
	return fmt.Sprintf("the connection of worker %s broke while it was given the command, which was not sent again. It has probably not run: check before you repeat it", node)
}

func (s *Server) execRoutes(mux *router) {
	// Operators only: a deployer may change its Box's spec, not run
	// arbitrary commands inside instances.
	mux.HandleFunc("POST /api/v1/exec", s.requireID(s.exec, ca.RoleOperator))
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request, id Identity) {
	var req ExecRequest
	if !decode(w, r, &req) {
		return
	}
	timeout := execDefaultTimeout
	if req.TimeoutSeconds != 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
		if req.TimeoutSeconds < 1 || timeout > execMaxTimeout {
			writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("timeoutSeconds must be 1–%d", int(execMaxTimeout/time.Second)))
			return
		}
	}
	node, ok := s.execTarget(w, req)
	if !ok {
		return
	}

	what := fmt.Sprintf("exec in %s on %s: %s", req.Instance, node, logrelay.ProgramName(req.Command))
	s.audit(id, what)
	began, result := s.now(), "no answer from the worker"
	defer func() {
		s.audit(id, fmt.Sprintf("%s ended after %s: %s", what, s.now().Sub(began).Round(time.Second), result))
	}()
	// The server's write timeout is sized for quick calls; this one may wait
	// for the whole command.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + execAnswerSlack + 10*time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), timeout+execAnswerSlack)
	defer cancel()
	rep, err := s.logs.Ask(ctx, node, logrelay.Request{Instances: []string{req.Instance},
		Exec: &logrelay.ExecRequest{Instance: req.Instance, Command: req.Command, TimeoutSeconds: int(timeout / time.Second)}})
	if err != nil {
		if errors.Is(err, logrelay.ErrLost) {
			result = lostOnTheWay
			writeErr(w, http.StatusBadGateway, CodeInternal, lostMessage(node))
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeErr(w, http.StatusGatewayTimeout, CodeInternal, fmt.Sprintf("worker %s did not answer within %s", node, timeout+execAnswerSlack))
			return
		}
		writeErr(w, http.StatusServiceUnavailable, CodeInternal, err.Error())
		return
	}
	if rep.Exec == nil {
		writeErr(w, http.StatusNotImplemented, CodeIncompatible, fmt.Sprintf("worker %s does not support exec (its agent is older than the master)", node))
		return
	}
	if rep.Exec.Error != "" {
		result = couldNotRun // the message goes to the caller only: it can quote the command
		writeErr(w, http.StatusConflict, CodeConflict, rep.Exec.Error)
		return
	}
	if result = fmt.Sprintf("exit %d", rep.Exec.ExitCode); rep.Exec.TimedOut {
		result += " (timed out)"
	}
	writeJSON(w, http.StatusOK, ExecResponse{Instance: req.Instance, Node: node, ExecResult: *rep.Exec})
}

// execTarget checks a command for an instance and finds the worker that
// runs it, answering the caller itself when it cannot (ok false).
func (s *Server) execTarget(w http.ResponseWriter, req ExecRequest) (node string, ok bool) {
	if req.Instance == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "instance is required")
		return "", false
	}
	if len(req.Command) == 0 || req.Command[0] == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "command is required")
		return "", false
	}
	size := 0
	for _, a := range req.Command {
		size += len(a)
		if strings.ContainsRune(a, 0) {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "command arguments must not contain NUL bytes")
			return "", false
		}
	}
	if len(req.Command) > execMaxArgs || size > execMaxArgBytes {
		writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("command is limited to %d arguments and %d bytes", execMaxArgs, execMaxArgBytes))
		return "", false
	}
	return s.sessionNode(w, req.Instance)
}
func (s *Server) sessionNode(w http.ResponseWriter, instance string) (node string, ok bool) {
	all, err := s.M.ListInstances()
	if err != nil {
		fromError(w, err)
		return "", false
	}
	for _, in := range all {
		if in.ID == instance {
			node = in.Node
			break
		}
	}
	if node == "" {
		writeErr(w, http.StatusNotFound, CodeNotFound, fmt.Sprintf("instance %s not found (kt get instances lists IDs)", instance))
		return "", false
	}
	nodes, err := s.M.Nodes.List()
	if err != nil {
		fromError(w, err)
		return "", false
	}
	fresh := false
	for _, n := range nodes {
		if n.Name == node && s.now().Sub(n.LastHeartbeat) <= logStale {
			fresh = true
		}
	}
	if !fresh {
		writeErr(w, http.StatusServiceUnavailable, CodeInternal, fmt.Sprintf("worker %s is not reporting to the master; cannot exec in %s now", node, instance))
		return "", false
	}
	return node, true
}
