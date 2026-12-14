package ingress

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestValidateConflict(t *testing.T) {
	rules := []Rule{
		{Host: "a.example", Path: "/", Service: "a", TLSRef: "kv/a"},
		{Host: "a.example", Path: "/", Service: "b", TLSRef: "kv/a"},
	}
	if err := Validate(rules); !errors.Is(err, ErrConflict) {
		t.Errorf("err = %v, want ErrConflict", err)
	}
	ok := []Rule{
		{Host: "a.example", Path: "/", Service: "a", TLSRef: "kv/a"},
		{Host: "a.example", Path: "/api", Service: "b", TLSRef: "kv/a"},
	}
	if err := Validate(ok); err != nil {
		t.Errorf("distinct paths should validate: %v", err)
	}
}

func TestValidateRejectsMalformedFields(t *testing.T) {
	cases := map[string]Rule{
		"bad host":    {Host: "bad host", Path: "/", Service: "a", TLSRef: "kv/a"},
		"host inject": {Host: "a.example;\nreturn 200", Path: "/", Service: "a", TLSRef: "kv/a"},
		"bad path":    {Host: "a.example", Path: "no-slash", Service: "a", TLSRef: "kv/a"},
		"path inject": {Host: "a.example", Path: "/ { deny all; }", Service: "a", TLSRef: "kv/a"},
		"bad service": {Host: "a.example", Path: "/", Service: "Bad_Svc", TLSRef: "kv/a"},
		"bad tlsref":  {Host: "a.example", Path: "/", Service: "a", TLSRef: "kv/a ;x"},
	}
	for name, r := range cases {
		if err := Validate([]Rule{r}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func TestValidateOneTLSRefPerHost(t *testing.T) {
	rules := []Rule{
		{Host: "a.example", Path: "/", Service: "a", TLSRef: "kv/a"},
		{Host: "a.example", Path: "/api", Service: "b", TLSRef: "kv/other"},
	}
	if err := Validate(rules); !errors.Is(err, ErrInvalid) {
		t.Errorf("conflicting TLS refs per host: err = %v, want ErrInvalid", err)
	}
}

func TestValidateNormalizesHost(t *testing.T) {
	// Upper-case and trailing dot collapse to the same host, so these collide.
	rules := []Rule{
		{Host: "A.Example.", Path: "/", Service: "a", TLSRef: "kv/a"},
		{Host: "a.example", Path: "/", Service: "a", TLSRef: "kv/a"},
	}
	if err := Validate(rules); !errors.Is(err, ErrConflict) {
		t.Errorf("err = %v, want ErrConflict after normalization", err)
	}
}

func TestRenderConfigRejectsBadBackend(t *testing.T) {
	rules := []Rule{{Host: "a.example", Path: "/", Service: "a", TLSRef: "kv/a"}}
	bad := map[string][]string{"a": {"10.0.0.2:30001; evil"}}
	if _, err := RenderConfig(rules, bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}

func TestRenderConfigWithBackends(t *testing.T) {
	rules := []Rule{{Host: "notes.lab.example", Path: "/", Service: "notes", TLSRef: "kv/ingress/notes"}}
	backends := map[string][]string{"notes": {"10.0.0.2:30001", "10.0.0.3:30002"}}
	cfg, err := RenderConfig(rules, backends)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"upstream svc_notes {",
		"server 10.0.0.2:30001;",
		"server_name notes.lab.example;",
		"ssl_certificate /run/kontiner/ingress/notes.lab.example/tls.crt;",
		"proxy_pass http://svc_notes;",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config missing %q:\n%s", want, cfg)
		}
	}
}

func TestRenderConfigNoBackendsReturns503(t *testing.T) {
	rules := []Rule{{Host: "notes.lab.example", Path: "/", Service: "notes", TLSRef: "kv/ingress/notes"}}
	cfg, err := RenderConfig(rules, map[string][]string{}) // no backends
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg, "return 503;") {
		t.Errorf("expected 503 location, got:\n%s", cfg)
	}
	if strings.Contains(cfg, "upstream svc_notes") {
		t.Error("should not render an empty upstream")
	}
}

type fakeValidator struct{ err error }

func (f fakeValidator) Check(_ context.Context, _ string) error { return f.err }

func TestManagerKeepsActiveOnValidationFailure(t *testing.T) {
	ctx := context.Background()
	m := NewManager(fakeValidator{})
	gen1, err := m.Apply(ctx, "config-v1")
	if err != nil {
		t.Fatal(err)
	}
	if gen1 != 1 {
		t.Errorf("gen = %d, want 1", gen1)
	}

	// A bad candidate is rejected; the active config and generation are kept.
	m.validator = fakeValidator{err: errors.New("nginx -t failed")}
	gen2, err := m.Apply(ctx, "config-bad")
	if err == nil {
		t.Fatal("expected validation error")
	}
	if gen2 != 1 {
		t.Errorf("generation advanced on failure: %d", gen2)
	}
	active, gen := m.Active()
	if active != "config-v1" || gen != 1 {
		t.Errorf("active = %q gen %d, want config-v1 gen 1", active, gen)
	}
}

func TestAcknowledged(t *testing.T) {
	if Acknowledged(3, 2) {
		t.Error("applied 2 should not acknowledge desired 3")
	}
	if !Acknowledged(3, 3) || !Acknowledged(3, 4) {
		t.Error("applied >= desired should acknowledge")
	}
}

func TestNginxValidatorArgs(t *testing.T) {
	var got []string
	v := NginxValidator{Run: func(_ context.Context, name string, args []string) error {
		got = append([]string{name}, args...)
		return nil
	}}
	if err := v.Check(context.Background(), "some config"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[0] != "nginx" || got[1] != "-t" || got[2] != "-c" {
		t.Errorf("args = %v, want nginx -t -c <file>", got)
	}
}
