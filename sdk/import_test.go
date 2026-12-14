package sdk_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The SDK builds from another module (it uses only the standard library,
// no internal packages).
func TestImportFromAnotherModule(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a module")
	}
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/deployer\n\ngo 1.26\n\nrequire github.com/savana-id/kontiner v0.0.0\n\nreplace github.com/savana-id/kontiner => "+repo+"\n")
	write("main.go", `package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/savana-id/kontiner/sdk"
)

func main() {
	_, err := sdk.New(sdk.Config{Server: "http://insecure"})
	fmt.Println(sdk.APIVersion, err != nil, errors.Is(&sdk.APIError{Code: "not_found"}, sdk.ErrNotFound), context.Background() != nil)
}
`)
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	tidy := exec.Command(goBin, "mod", "tidy")
	tidy.Dir = dir
	tidy.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off")
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy: %v\n%s", err, out)
	}
	run := exec.Command(goBin, "run", ".")
	run.Dir = dir
	run.Env = append(os.Environ(), "GOPROXY=off", "GOWORK=off")
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("go run: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "v1 true true true" {
		t.Errorf("output %q", got)
	}
	// Nothing besides the SDK was pulled in.
	mod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	if strings.Count(string(mod), "require") != 1 || strings.Contains(string(mod), "// indirect") {
		t.Errorf("go.mod after tidy:\n%s", mod)
	}
}
