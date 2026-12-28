package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/deploy"
)

// editing makes kt config edit run this script, with the file as $1.
func editing(t *testing.T, script string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "editor")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KT_EDITOR", "sh "+file)
}

func startConfigs(t *testing.T, wrap func(http.Handler) http.Handler) func(want int, args ...string) (out, errs string) {
	t.Helper()
	e := startAPIBehind(t, wrap)
	t.Setenv("TMPDIR", t.TempDir())
	kt := func(want int, args ...string) (string, string) {
		t.Helper()
		code, out, errs := run(args...)
		if code != want {
			t.Fatalf("kt %s: exit %d, want %d\n%s%s", strings.Join(args, " "), code, want, out, errs)
		}
		return out, errs
	}
	kt(0, "context", "add", "lab", "--server", e.url, "--credentials", e.creds)
	return kt
}

func same(h http.Handler) http.Handler { return h }

// kept returns the file that kt said it kept, and checks that others cannot
// read it. With "" kt must have left nothing.
func kept(t *testing.T, errs, want string) {
	t.Helper()
	left, _ := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "kt-config-*"))
	if want == "" {
		if len(left) != 0 {
			t.Errorf("left behind: %q", left)
		}
		return
	}
	m := regexp.MustCompile(`your edit is in (.+)`).FindStringSubmatch(errs)
	if m == nil {
		t.Fatalf("no file: %s", errs)
	}
	raw, err := os.ReadFile(m[1])
	if err != nil || !strings.Contains(string(raw), want) {
		t.Errorf("%s: %q %v", m[1], raw, err)
	}
	file, _ := os.Stat(m[1])
	dir, _ := os.Stat(filepath.Dir(m[1]))
	if file.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
		t.Errorf("modes %v %v", file.Mode(), dir.Mode())
	}
	os.RemoveAll(filepath.Dir(m[1]))
}

func TestConfigEdit(t *testing.T) {
	kt := startConfigs(t, same)
	value := func(want string) {
		t.Helper()
		if out, _ := kt(0, "config", "get", "web", "app"); out != want {
			t.Errorf("the Config is %q, want %q", out, want)
		}
	}
	editing(t, `echo 'A: "1"' >> "$1"`)
	kt(0, "config", "edit", "web", "app") // a new one
	value("A: \"1\"\n")
	editing(t, `sed -i 's/"1"/"2"/' "$1"`)
	kt(0, "config", "edit", "web", "app")
	value("A: \"2\"\n")
	for _, script := range []string{`true`, `echo '# note' >> "$1"`, `: > "$1"`} {
		editing(t, script)
		if out, _ := kt(0, "config", "edit", "web", "app"); out != "no changes\n" {
			t.Errorf("%s: %s", script, out)
		}
	}
	editing(t, `echo 'B: x' >> "$1"; exit 1`)
	kt(deploy.ExitInvalid, "config", "edit", "web", "app")
	value("A: \"2\"\n")
	kept(t, "", "")
	// Refused by the master for another reason.
	editing(t, `echo 'bad/key: mine' >> "$1"`)
	_, errs := kt(deploy.ExitInvalid, "config", "edit", "web", "app")
	kept(t, errs, "bad/key: mine")
}

// While one editor is open, something else changes the Config.
func TestConfigEditConflict(t *testing.T) {
	for _, x := range []struct {
		name      string
		before    bool // the Config exists at first
		meanwhile func(kt func(int, ...string) (string, string))
		want      int
		after     string // the Config; "" is none
	}{
		{"another editor", true, func(kt func(int, ...string) (string, string)) {
			editing(t, `echo 'THEIRS: x' >> "$1"`)
			kt(0, "config", "edit", "web", "app")
		}, deploy.ExitConflict, "A: \"1\"\nTHEIRS: x\n"},
		{"deleted and made again", true, func(kt func(int, ...string) (string, string)) {
			kt(0, "config", "delete", "web", "app")
			kt(0, "config", "set", "web", "app", "--from-literal", "A=1")
		}, deploy.ExitConflict, "A: \"1\"\n"},
		{"deleted", true, func(kt func(int, ...string) (string, string)) {
			kt(0, "config", "delete", "web", "app")
		}, deploy.ExitConflict, ""},
		{"made by someone else", false, func(kt func(int, ...string) (string, string)) {
			kt(0, "config", "set", "web", "app", "--from-literal", "THEIRS=x")
		}, deploy.ExitConflict, "THEIRS: x\n"},
		{"the same change", false, func(kt func(int, ...string) (string, string)) {
			kt(0, "config", "set", "web", "app", "--from-literal", "MINE=y")
		}, 0, "MINE: \"y\"\n"},
	} {
		t.Run(x.name, func(t *testing.T) {
			kt := startConfigs(t, same)
			if x.before {
				kt(0, "config", "set", "web", "app", "--from-literal", "A=1")
			}
			signs := t.TempDir()
			t.Setenv("SIGNS", signs)
			editing(t, `touch "$SIGNS/open"; until [ -e "$SIGNS/go" ]; do sleep 0.02; done; echo 'MINE: "y"' >> "$1"`)
			type result struct {
				code int
				errs string
			}
			done := make(chan result, 1)
			go func() {
				code, _, errs := run("config", "edit", "web", "app")
				done <- result{code, errs}
			}()
			for begun := time.Now(); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(signs, "open")); err == nil {
					break
				} else if time.Since(begun) > 20*time.Second {
					t.Fatal("the editor did not open")
				}
			}
			x.meanwhile(kt)
			os.WriteFile(filepath.Join(signs, "go"), nil, 0o600)
			got := <-done
			if got.code != x.want {
				t.Fatalf("exit %d, want %d: %s", got.code, x.want, got.errs)
			}
			if x.want == 0 {
				kept(t, "", "")
			} else {
				if !strings.Contains(got.errs, "someone else") {
					t.Error(got.errs)
				}
				kept(t, got.errs, `MINE: "y"`)
			}
			if x.after == "" {
				kt(deploy.ExitFailed, "config", "get", "web", "app")
			} else if out, _ := kt(0, "config", "get", "web", "app"); out != x.after {
				t.Errorf("the Config is %q, want %q", out, x.after)
			}
		})
	}
}

// A master from before versions: nothing changes, and no edit is lost.
func TestConfigEditOldMaster(t *testing.T) {
	kt := startConfigs(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "ifVersion") {
					w.WriteHeader(400)
					io.WriteString(w, `{"error":{"code":"invalid","message":"invalid JSON body: json: unknown field \"ifVersion\""}}`)
					return
				}
				r.Body = io.NopCloser(strings.NewReader(string(raw)))
			}
			if r.Method != http.MethodGet {
				h.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			var v map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &v)
			delete(v, "version")
			w.WriteHeader(rec.Code)
			_ = json.NewEncoder(w).Encode(v)
		})
	})
	editing(t, `echo 'MINE: "y"' >> "$1"`)
	_, errs := kt(deploy.ExitFailed, "config", "edit", "web", "app") // a new one
	if !strings.Contains(errs, "upgrade the master") {
		t.Error(errs)
	}
	kept(t, errs, `MINE: "y"`)
	kt(0, "config", "set", "web", "app", "--from-literal", "A=1")
	editing(t, `echo opened > "$TMPDIR/opened"`)
	if _, errs = kt(deploy.ExitInvalid, "config", "edit", "web", "app"); !strings.Contains(errs, "upgrade the master") {
		t.Error(errs)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("TMPDIR"), "opened")); err == nil {
		t.Error("the editor opened, though the edit could not be saved")
	}
	kept(t, "", "")
	if out, _ := kt(0, "config", "get", "web", "app"); out != "A: \"1\"\n" {
		t.Error(out)
	}
}
