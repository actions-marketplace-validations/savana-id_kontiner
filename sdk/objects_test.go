package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/savana-id/kontiner/sdk"
)

// Watch starts with since 0, passes each version back, rides out an API
// error, and stops when fn returns an error.
func TestWatchLoop(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	calls := 0
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		queries = append(queries, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		switch n {
		case 1:
			io.WriteString(w, `{"kind":"Backup","version":5,"items":[{"box":"notes","name":"nightly","spec":{"volume":"data"},"revision":3}],"changed":true}`)
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":{"code":"internal","message":"boom"}}`)
		default:
			io.WriteString(w, `{"kind":"Backup","version":7,"items":[],"changed":true}`)
		}
	})
	stop := errors.New("stop")
	var seen []int64
	err := c.Watch(context.Background(), "Backup", func(l *sdk.ObjectList) error {
		seen = append(seen, l.Version)
		if l.Version == 5 {
			var spec struct{ Volume string }
			if err := l.Items[0].DecodeSpec(&spec); err != nil || spec.Volume != "data" {
				t.Errorf("spec: %+v %v", spec, err)
			}
			return nil
		}
		return stop
	})
	if !errors.Is(err, stop) || len(seen) != 2 || seen[1] != 7 {
		t.Fatalf("err %v, versions %v", err, seen)
	}
	if queries[0] != "/api/v1/kinds/Backup/objects?since=0&wait=25s" || queries[1] != "/api/v1/kinds/Backup/objects?since=5&wait=25s" || queries[2] != queries[1] {
		t.Errorf("queries %q", queries)
	}
}

func TestSetObjectStatus(t *testing.T) {
	var got struct {
		path string
		body map[string]any
	}
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		got.path = r.Method + " " + r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		w.WriteHeader(http.StatusNoContent)
	})
	err := c.SetObjectStatus(context.Background(), "Backup", "notes", "nightly", map[string]string{"lastRun": "ok"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got.path != "PUT /api/v1/kinds/Backup/objects/notes/nightly/status" || got.body["observedRevision"] != float64(3) ||
		got.body["status"].(map[string]any)["lastRun"] != "ok" {
		t.Errorf("request: %+v", got)
	}
}
