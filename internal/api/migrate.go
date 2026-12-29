package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

func (s *Server) migrateRoutes(mux *router) {
	mux.HandleFunc("GET /api/v1/instances/{id}/targets", s.requireID(s.migrationTargets, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/instances/{id}/migrate", s.requireID(s.migrateInstance, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/migrations/{id}", s.requireID(s.getMigration, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/nodes/{name}/moves", s.requireID(s.reportMoves, ca.RoleWorker))
	mux.HandleFunc("POST /api/v1/nodes/{name}/moves/{op}/{volume}/data", s.requireID(s.sendMove, ca.RoleWorker))
	mux.HandleFunc("GET /api/v1/nodes/{name}/moves/{op}/{volume}/data", s.requireID(s.receiveMove, ca.RoleWorker))
}

func (s *Server) migrationTargets(w http.ResponseWriter, r *http.Request, _ Identity) {
	plan, err := s.M.PlanMigration(r.PathValue("id"), s.now())
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// MigrateRequest names the node to migrate an instance to.
type MigrateRequest struct {
	Node string `json:"node"`
}

func (s *Server) migrateInstance(w http.ResponseWriter, r *http.Request, id Identity) {
	var req MigrateRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Node == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "node is required")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "Idempotency-Key is longer than 128 characters")
		return
	}
	op, err := s.M.MigrateInstance(r.PathValue("id"), req.Node, key, id.Caller(), s.now())
	switch {
	case errors.Is(err, master.ErrNotMigratable), errors.Is(err, operation.ErrIdempotencyMismatch):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case errors.Is(err, operation.ErrTargetBusy):
		writeErr(w, http.StatusConflict, CodeConflict, "another operation is in progress for the Box or a volume of it; wait for it or abort it")
	case err != nil:
		fromError(w, err)
	default:
		mg, err := s.M.GetMigration(op.ID)
		if err != nil {
			fromError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, deploy.Result{OperationID: op.ID, Box: mg.Box, Phase: string(op.Phase)})
	}
}

// Migration is how far a migration is.
type Migration struct {
	Operation   string                `json:"operation"`
	Phase       operation.Phase       `json:"phase"`
	Reason      string                `json:"reason,omitempty"`
	Box         string                `json:"box"`
	Workload    string                `json:"workload"`
	Instance    string                `json:"instance"`
	From        string                `json:"from"`
	To          string                `json:"to"`
	Stage       master.MigrationStage `json:"stage"`
	NewInstance string                `json:"newInstance,omitempty"`
	Restarted   string                `json:"restarted,omitempty"`
	Attempt     int                   `json:"attempt"`
	Volumes     []MovedVolume         `json:"volumes"`
	StartedAt   time.Time             `json:"startedAt"`
	Progress    []operation.Progress  `json:"progress"`
}

// MovedVolume is a volume of a migration.
type MovedVolume struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
	SentBytes int64  `json:"sentBytes"`
	Verified  bool   `json:"verified"`
}

func (s *Server) getMigration(w http.ResponseWriter, r *http.Request, _ Identity) {
	mg, err := s.M.GetMigration(r.PathValue("id"))
	if err != nil {
		fromError(w, err)
		return
	}
	op, err := s.M.Operations.Get(mg.Operation)
	if err != nil {
		fromError(w, err)
		return
	}
	out := Migration{Operation: op.ID, Phase: op.Phase, Reason: op.Reason, Box: mg.Box, Workload: mg.Workload, Instance: mg.Instance,
		From: mg.From, To: mg.To, Stage: mg.Stage, NewInstance: mg.NewInstance, Restarted: mg.Restarted, Attempt: mg.Attempt,
		Volumes: []MovedVolume{}, StartedAt: mg.StartedAt, Progress: op.Progress}
	for _, v := range mg.Volumes {
		out.Volumes = append(out.Volumes, MovedVolume{Name: v.Name, SizeBytes: v.SizeBytes, SentBytes: v.SentBytes, Verified: v.Verified})
	}
	writeJSON(w, http.StatusOK, out)
}

// MoveReports is how far a worker is with its MoveTasks.
type MoveReports struct {
	ControlPlaneEpoch int64               `json:"controlPlaneEpoch"`
	Moves             []master.MoveReport `json:"moves"`
}

func (s *Server) reportMoves(w http.ResponseWriter, r *http.Request, id Identity) {
	if _, ok := s.ownUnfencedNode(w, r, id); !ok {
		return
	}
	var req MoveReports
	if !decode(w, r, &req) || !s.currentEpoch(w, req.ControlPlaneEpoch) {
		return
	}
	if err := s.M.ReportMoves(id.Name, req.Moves, s.now()); err != nil {
		fromError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Volumes go through the master, because workers do not connect to each
// other's agents. It keeps nothing: what one worker sends is written to the
// other as it arrives, and a stream that is cut is cut for the other side
// too, never ended as if it were complete.

// moveMeet is how long one side of a transfer waits for the other.
const moveMeet = time.Minute

// moveCheck is the time between two looks at whether a transfer is still
// wanted.
const moveCheck = 2 * time.Second

type moveRelay struct {
	mu sync.Mutex
	m  map[string]*movePipe
}

type movePipe struct {
	r *io.PipeReader
	w *io.PipeWriter
	// sender and receiver are taken once each.
	sender, receiver bool
	received         chan struct{} // closed when the receiving side ended
	complete         bool          // set before that: all of it was written
}

func (m *moveRelay) join(key string, send bool) (*movePipe, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = map[string]*movePipe{}
	}
	p := m.m[key]
	if p == nil {
		p = &movePipe{received: make(chan struct{})}
		p.r, p.w = io.Pipe()
		m.m[key] = p
	}
	side := &p.receiver
	if send {
		side = &p.sender
	}
	if *side {
		return nil, false
	}
	*side = true
	return p, true
}

// leave forgets the transfer: its next attempt has another key, and a side
// that repeats this one waits in vain and reports it.
func (m *moveRelay) leave(key string, p *movePipe) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m[key] == p {
		delete(m.m, key)
	}
}

// moveSide checks that the worker does this step now.
func (s *Server) moveSide(w http.ResponseWriter, r *http.Request, id Identity, step string) (key string, attempt int, ok bool) {
	if _, ok := s.ownUnfencedNode(w, r, id); !ok {
		return "", 0, false
	}
	attempt, err := strconv.Atoi(r.URL.Query().Get("attempt"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "attempt must be a number")
		return "", 0, false
	}
	op, vol := r.PathValue("op"), r.PathValue("volume")
	ok, err = s.M.MayStream(id.Name, op, vol, step, attempt)
	if err == nil && !ok {
		err = fmt.Errorf("this worker has no such step of a move now: %w", store.ErrNotFound)
	}
	if err != nil {
		fromError(w, err)
		return "", 0, false
	}
	return fmt.Sprintf("%s/%s/%d", op, vol, attempt), attempt, true
}

var errNoPartner = errors.New("the other worker did not join the transfer within " + moveMeet.String())

func (s *Server) sendMove(w http.ResponseWriter, r *http.Request, id Identity) {
	key, attempt, ok := s.moveSide(w, r, id, master.StepSend)
	if !ok {
		return
	}
	p, ok := s.moves.join(key, true)
	if !ok {
		writeErr(w, http.StatusConflict, CodeConflict, "this volume is being sent already")
		return
	}
	defer s.moves.leave(key, p)
	rc := streaming(w)
	// The first byte waits for the receiver; nothing after it does so long.
	meet := time.AfterFunc(moveMeet, func() {
		s.moves.mu.Lock()
		defer s.moves.mu.Unlock()
		if !p.receiver {
			_ = p.r.CloseWithError(errNoPartner)
		}
	})
	defer meet.Stop()
	// While the body is not read, nothing tells that its sender left. The
	// sender leaves when the master gives the step up.
	watch := make(chan struct{})
	defer close(watch)
	go func() {
		for {
			select {
			case <-watch:
				return
			case <-time.After(moveCheck):
			}
			if ok, err := s.M.MayStream(id.Name, r.PathValue("op"), r.PathValue("volume"), master.StepSend, attempt); err == nil && !ok {
				_ = p.r.CloseWithError(errors.New("the transfer was given up"))
				return
			}
		}
	}()
	_, err := io.CopyBuffer(p.w, r.Body, make([]byte, 256<<10))
	_ = p.w.CloseWithError(err) // nil: the end of the volume
	if err == nil {
		select {
		case <-p.received:
			if !p.complete {
				err = errors.New("the receiving worker left")
			}
		case <-r.Context().Done():
			err = r.Context().Err()
		}
	}
	if err != nil {
		_ = rc.SetReadDeadline(time.Now()) // do not read the rest
		writeErr(w, http.StatusBadGateway, CodeInternal, "the volume was not passed on: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) receiveMove(w http.ResponseWriter, r *http.Request, id Identity) {
	key, _, ok := s.moveSide(w, r, id, master.StepReceive)
	if !ok {
		return
	}
	p, ok := s.moves.join(key, false)
	if !ok {
		writeErr(w, http.StatusConflict, CodeConflict, "this volume is being received already")
		return
	}
	defer s.moves.leave(key, p)
	defer close(p.received)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	meet := time.AfterFunc(moveMeet, func() {
		s.moves.mu.Lock()
		defer s.moves.mu.Unlock()
		if !p.sender {
			_ = p.w.CloseWithError(errNoPartner)
		}
	})
	defer meet.Stop()
	stop := context.AfterFunc(r.Context(), func() { _ = p.r.CloseWithError(errors.New("the receiving worker left")) })
	defer stop()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	_, err := io.CopyBuffer(w, p.r, make([]byte, 256<<10))
	if err == nil {
		err = rc.Flush()
	}
	if err != nil {
		_ = p.r.CloseWithError(errors.New("the receiving worker left"))
		// Ending normally would pass off a part as the whole.
		panic(http.ErrAbortHandler)
	}
	p.complete = true
}
