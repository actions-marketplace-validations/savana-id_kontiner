package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/savana-id/kontiner/sdk"
)

// The calls against a real master are tested in internal/agent.
func TestMigrationOldMaster(t *testing.T) {
	ctx := context.Background()
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	_, err1 := c.MigrationTargets(ctx, "x")
	_, err2 := c.MigrateInstance(ctx, "x", "b", sdk.ActionOptions{})
	_, err3 := c.GetMigration(ctx, "x")
	for _, err := range []error{err1, err2, err3} {
		if !errors.Is(err, sdk.ErrIncompatible) {
			t.Error(err)
		}
	}
	c, _ = scripted(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"instance x"}}`)
	})
	if _, err := c.MigrationTargets(ctx, "x"); !errors.Is(err, sdk.ErrNotFound) || errors.Is(err, sdk.ErrIncompatible) {
		t.Error(err)
	}
}
