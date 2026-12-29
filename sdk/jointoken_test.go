package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/sdk"
)

// What CreateJoinToken returns is all that one worker needs to join, once.
func TestCreateJoinToken(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	join := func(tok *sdk.JoinToken, name, finger string) error {
		return agent.Join(ctx, agent.JoinOptions{Server: cl.server, Token: tok.Token, NodeName: name, CAFinger: finger, Arch: "amd64",
			Version: version.Version, DataDir: t.TempDir(), Allocatable: cluster.Resources{CPUMillis: 1000, MemBytes: 1 << 30}})
	}

	before := time.Now()
	tok, err := op.CreateJoinToken(ctx, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if left := tok.ExpiresAt.Sub(before); left < 15*time.Minute-time.Second || left > 16*time.Minute {
		t.Errorf("expires in %v", left)
	}
	if tok.CASHA256 != ca.Fingerprint(cl.m.CA.Cert) || tok.Version != version.Version {
		t.Errorf("token = %q %q", tok.CASHA256, tok.Version)
	}
	// Another CA: the worker refuses before it sends the token, which stays good.
	if err := join(tok, "joined", "sha256:"+strings.Repeat("0", 64)); err == nil {
		t.Error("joined a master with another CA")
	}
	if err := join(tok, "joined", tok.CASHA256); err != nil {
		t.Fatal(err)
	}
	if err := join(tok, "again", tok.CASHA256); err == nil {
		t.Error("a token let two workers in")
	}

	short, err := op.CreateJoinToken(ctx, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := join(short, "late", short.CASHA256); err == nil {
		t.Error("an expired token let a worker in")
	}
	nodes, err := op.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.Name == "again" || n.Name == "late" {
			t.Errorf("node %s is registered", n.Name)
		}
	}

	if tok, err := op.CreateJoinToken(ctx, 0); err != nil || time.Until(tok.ExpiresAt) > time.Hour || time.Until(tok.ExpiresAt) < 59*time.Minute {
		t.Errorf("default = %+v, %v", tok, err)
	}
	for _, ttl := range []time.Duration{-time.Second, 25 * time.Hour} {
		if _, err := op.CreateJoinToken(ctx, ttl); !errors.Is(err, sdk.ErrInvalid) {
			t.Errorf("ttl %v: %v", ttl, err)
		}
	}
	for _, role := range []string{ca.RoleDeployer, ca.RoleMonitoring, ca.RoleIngress, ca.RoleWorker} {
		if tok, err := cl.client(t, "mallory", role).CreateJoinToken(ctx, time.Minute); !errors.Is(err, sdk.ErrForbidden) || tok != nil {
			t.Errorf("%s: %v, %v", role, tok, err)
		}
	}
}

func TestCreateJoinTokenOldMaster(t *testing.T) {
	c, _ := scripted(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"id.secret","expiresIn":"1h0m0s"}`))
	})
	if tok, err := c.CreateJoinToken(t.Context(), time.Hour); !errors.Is(err, sdk.ErrIncompatible) || tok != nil {
		t.Errorf("old master: %v, %v", tok, err)
	}
}
