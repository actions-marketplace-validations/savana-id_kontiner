package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/logrelay"
	"github.com/savana-id/kontiner/internal/master"
)

// Recent logs without Loki (kt logs): the master asks the workers that run
// the instances, through the log relay, and merges their answers.
const (
	// logWait is how long GET /api/v1/logs waits for the workers.
	logWait = 8 * time.Second
	// logPollMax bounds a worker's long poll for log requests.
	logPollMax = 25 * time.Second
	// logStale: a worker silent this long is reported, not waited for.
	logStale    = 30 * time.Second
	maxLogLimit = 1000
	maxLogSince = 30 * 24 * time.Hour
)

// LogRequestList is what a worker's long poll returns.
type LogRequestList struct {
	Items []logrelay.Request `json:"items"`
}

// LogLine is one line of GET /api/v1/logs, as the worker recorded it:
// "<RFC3339ms> <stream>: <text>".
type LogLine struct {
	Instance string `json:"instance"`
	Workload string `json:"workload"`
	Node     string `json:"node"`
	Line     string `json:"line"`
}

// LogError reports an instance whose logs could not be read.
type LogError struct {
	Instance string `json:"instance"`
	Node     string `json:"node"`
	Message  string `json:"message"`
}

// LogsResponse is the answer of GET /api/v1/logs: the newest lines of each
// matching instance (up to the limit per instance), oldest first.
type LogsResponse struct {
	Instances []string   `json:"instances"`
	Items     []LogLine  `json:"items"`
	Errors    []LogError `json:"errors,omitempty"`
	// Truncated reports that a worker dropped older lines to fit its reply.
	Truncated bool `json:"truncated,omitempty"`
}

func (s *Server) logRoutes(mux *router) {
	mux.HandleFunc("GET /api/v1/logs", s.requireID(s.getLogs, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("GET /api/v1/nodes/{name}/log-requests", s.requireID(s.logRequests, ca.RoleWorker))
	mux.HandleFunc("POST /api/v1/nodes/{name}/log-replies", s.requireID(s.logReply, ca.RoleWorker))
}

// logRequests long-polls for the log requests addressed to the caller's
// node: it answers as soon as there is one, or with none after ?wait.
// ?received=ID,ID names the requests of the last answer that arrived.
func (s *Server) logRequests(w http.ResponseWriter, r *http.Request, id Identity) {
	if r.PathValue("name") != id.Name {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a worker may only act on its own node")
		return
	}
	wait := 20 * time.Second
	if v := r.URL.Query().Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "wait must be a duration such as 20s")
			return
		}
		wait = min(d, logPollMax)
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	var items []logrelay.Request
	if q := r.URL.Query(); q.Has("received") {
		items = s.logs.TakeAfter(ctx, id.Name, strings.Split(q.Get("received"), ","))
	} else {
		items = s.logs.Take(ctx, id.Name)
	}
	if items == nil {
		items = []logrelay.Request{}
	}
	writeJSON(w, http.StatusOK, LogRequestList{Items: items})
}

// logReply takes a worker's answer to a log request.
func (s *Server) logReply(w http.ResponseWriter, r *http.Request, id Identity) {
	if r.PathValue("name") != id.Name {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a worker may only act on its own node")
		return
	}
	var rep logrelay.Reply
	if !decode(w, r, &rep) {
		return
	}
	if !s.logs.Deliver(id.Name, rep) {
		writeErr(w, http.StatusNotFound, CodeNotFound, "no such log request is waiting (it expired)")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// getLogs serves GET /api/v1/logs?box=|workload=|instance=NAME[&limit=100][&since=1h]:
// the newest limit lines of each matching instance, merged in time order.
func (s *Server) getLogs(w http.ResponseWriter, r *http.Request, id Identity) {
	q := r.URL.Query()
	var kind, name string
	for _, k := range []string{"box", "workload", "instance"} {
		if v := q.Get(k); v != "" {
			if kind != "" {
				writeErr(w, http.StatusBadRequest, CodeInvalid, "give one of box, workload, or instance")
				return
			}
			kind, name = k, v
		}
	}
	if kind == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "give one of box, workload, or instance")
		return
	}
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLogLimit {
			writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("limit must be 1–%d", maxLogLimit))
			return
		}
		limit = n
	}
	var since time.Duration
	if v := q.Get("since"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > maxLogSince {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "since must be a positive duration of at most 720h, such as 1h")
			return
		}
		since = d
	}

	all, err := s.M.ListInstances()
	if err != nil {
		fromError(w, err)
		return
	}
	var picked []master.InstanceSummary
	for _, in := range all {
		match := (kind == "box" && in.Box == name) || (kind == "workload" && in.Workload == name) ||
			(kind == "instance" && in.ID == name)
		if match && (id.Role != ca.RoleDeployer || (in.Box != "" && id.MayUseBox(in.Box))) {
			picked = append(picked, in)
		}
	}
	if len(picked) == 0 {
		writeErr(w, http.StatusNotFound, CodeNotFound, fmt.Sprintf("%s %s has no instances", kind, name))
		return
	}

	nodes, err := s.M.Nodes.List()
	if err != nil {
		fromError(w, err)
		return
	}
	heartbeat := map[string]time.Time{}
	for _, n := range nodes {
		heartbeat[n.Name] = n.LastHeartbeat
	}
	byNode := map[string][]master.InstanceSummary{}
	resp := LogsResponse{Items: []LogLine{}}
	now := s.now()
	for _, in := range picked {
		resp.Instances = append(resp.Instances, in.ID)
		if hb, ok := heartbeat[in.Node]; !ok || now.Sub(hb) > logStale {
			resp.Errors = append(resp.Errors, LogError{Instance: in.ID, Node: in.Node,
				Message: fmt.Sprintf("worker %s is not reporting to the master; its logs cannot be read now", in.Node)})
			continue
		}
		byNode[in.Node] = append(byNode[in.Node], in)
	}

	ctx, cancel := context.WithTimeout(r.Context(), logWait)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for node, ins := range byNode {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids := make([]string, len(ins))
			workload := map[string]string{}
			for i, in := range ins {
				ids[i] = in.ID
				workload[in.ID] = in.Workload
			}
			rep, err := s.logs.Ask(ctx, node, logrelay.Request{Instances: ids, Limit: limit, SinceSeconds: int64(since / time.Second)})
			out := rep.Instances
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				msg := fmt.Sprintf("worker %s did not answer within %s (its agent may be older than the master)", node, logWait)
				if errors.Is(err, logrelay.ErrLost) {
					msg = fmt.Sprintf("the connection of worker %s broke; try again", node)
				}
				for _, id := range ids {
					resp.Errors = append(resp.Errors, LogError{Instance: id, Node: node, Message: msg})
				}
				return
			}
			answered := map[string]bool{}
			for _, il := range out {
				answered[il.Instance] = true
				resp.Truncated = resp.Truncated || il.Truncated
				if il.Error != "" {
					resp.Errors = append(resp.Errors, LogError{Instance: il.Instance, Node: node, Message: il.Error})
				}
				for _, line := range il.Lines {
					resp.Items = append(resp.Items, LogLine{Instance: il.Instance, Workload: workload[il.Instance], Node: node, Line: line})
				}
			}
			for _, id := range ids {
				if !answered[id] {
					resp.Errors = append(resp.Errors, LogError{Instance: id, Node: node, Message: "the worker returned no logs for this instance"})
				}
			}
		}()
	}
	wg.Wait()

	// Lines start with a fixed-width UTC timestamp, so text order is time
	// order; the stable sort keeps each instance's own order on ties.
	// limit is per instance (each worker applied it): a chatty instance must
	// not push a quiet one out of a Box's logs.
	sort.SliceStable(resp.Items, func(i, j int) bool { return stamp(resp.Items[i].Line) < stamp(resp.Items[j].Line) })
	sort.Slice(resp.Errors, func(i, j int) bool { return resp.Errors[i].Instance < resp.Errors[j].Instance })
	writeJSON(w, http.StatusOK, resp)
}

func stamp(line string) string {
	ts, _, _ := strings.Cut(line, " ")
	return ts
}
