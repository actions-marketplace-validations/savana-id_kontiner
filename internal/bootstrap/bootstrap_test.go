package bootstrap

import (
	"errors"
	"testing"

	"github.com/savana-id/kontiner/internal/secret"
)

func TestMergeEnvOverride(t *testing.T) {
	base := Config{Env: map[string]string{"A": "1", "B": "2"}}
	over := Config{Env: map[string]string{"B": "20", "C": "3"}}
	got, err := Merge(base, over)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "20", "C": "3"}
	for k, v := range want {
		if got.Env[k] != v {
			t.Errorf("env[%s] = %q, want %q", k, got.Env[k], v)
		}
	}
	// Inputs not mutated.
	if base.Env["B"] != "2" {
		t.Error("base env mutated")
	}
}

func TestMergeSecretsByTarget(t *testing.T) {
	base := Config{Secrets: []secret.Ref{
		{Name: "base-token", Target: "token", Path: "secret/base", Key: "token", Mode: secret.ModeFile},
		{Name: "base-only", Target: "extra", Path: "secret/base", Key: "extra", Mode: secret.ModeEnv},
	}}
	over := Config{Secrets: []secret.Ref{
		{Name: "wl-token", Target: "token", Path: "secret/wl", Key: "token", Mode: secret.ModeFile},
	}}
	got, err := Merge(base, over)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Secrets) != 2 {
		t.Fatalf("got %d secrets, want 2", len(got.Secrets))
	}
	// token replaced by the override; result sorted by target (extra, token).
	if got.Secrets[0].Target != "extra" || got.Secrets[1].Target != "token" {
		t.Fatalf("unexpected order: %+v", got.Secrets)
	}
	if got.Secrets[1].Path != "secret/wl" {
		t.Errorf("token secret not overridden: %+v", got.Secrets[1])
	}
}

func TestMergeFilesAndCommand(t *testing.T) {
	base := Config{
		Files:   []File{{Path: "/etc/app.conf", Data: []byte("base")}, {Path: "/etc/z.conf", Data: []byte("z")}},
		Command: []string{"/bin/app", "--base"},
	}
	over := Config{
		Files:   []File{{Path: "/etc/app.conf", Data: []byte("override")}},
		Command: []string{"/bin/app", "--prod"},
	}
	got, err := Merge(base, over)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 2 || got.Files[0].Path != "/etc/app.conf" || string(got.Files[0].Data) != "override" {
		t.Errorf("files = %+v", got.Files)
	}
	if len(got.Command) != 2 || got.Command[1] != "--prod" {
		t.Errorf("command = %v, want overridden", got.Command)
	}
}

func TestMergeCommandKeptWhenOverrideEmpty(t *testing.T) {
	base := Config{Command: []string{"/bin/app"}}
	got, err := Merge(base, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Command) != 1 || got.Command[0] != "/bin/app" {
		t.Errorf("command = %v, want base kept", got.Command)
	}
}

func TestMergeFileAndEnvSameTargetCoexist(t *testing.T) {
	// A file named "TOKEN" and an env var named "TOKEN" must not collide.
	cfg := Config{Secrets: []secret.Ref{
		{Name: "f", Target: "TOKEN", Mode: secret.ModeFile},
		{Name: "e", Target: "TOKEN", Mode: secret.ModeEnv},
	}}
	got, err := Merge(cfg, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Secrets) != 2 {
		t.Errorf("file and env with same target should both survive: %+v", got.Secrets)
	}
}

func TestMergeRejectsDuplicateInLayer(t *testing.T) {
	cfg := Config{Secrets: []secret.Ref{
		{Name: "a", Target: "TOKEN", Mode: secret.ModeFile},
		{Name: "b", Target: "TOKEN", Mode: secret.ModeFile},
	}}
	if _, err := Merge(cfg, Config{}); !errors.Is(err, ErrDuplicate) {
		t.Errorf("err = %v, want ErrDuplicate", err)
	}

	files := Config{Files: []File{{Path: "/a"}, {Path: "/a"}}}
	if _, err := Merge(files, Config{}); !errors.Is(err, ErrDuplicate) {
		t.Errorf("duplicate file err = %v, want ErrDuplicate", err)
	}
}
