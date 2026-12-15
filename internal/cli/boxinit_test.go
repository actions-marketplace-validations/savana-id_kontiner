package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
)

func TestBoxInitWritesValidManifest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "box.yaml")
	var out, errOut bytes.Buffer
	if code := Run([]string{"box", "init", "shop", "-f", path}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := manifest.Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	if b.Box != "shop" || len(b.Workloads) != 2 || len(b.Services) != 1 || len(b.Ingresses) != 0 || len(b.Volumes) != 2 {
		t.Fatalf("unexpected bundle: %+v", b)
	}
	if !strings.Contains(out.String(), "kt secret set shop credentials") {
		t.Errorf("next steps missing secret command:\n%s", out.String())
	}
	// A second run must not clobber the file.
	if code := Run([]string{"box", "init", "shop", "-f", path}, &out, &errOut); code == 0 {
		t.Fatal("overwrote existing file without --force")
	}
	if code := Run([]string{"box", "init", "-f", path, "--force", "shop"}, &out, &errOut); code != 0 {
		t.Fatalf("--force exit %d: %s", code, errOut.String())
	}
}

func TestBoxInitStdoutWithIngress(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"box", "init", "-f", "-", "--host", "git.lab.example"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	b, err := manifest.Parse(strings.NewReader(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	if b.Box != "gitea" || len(b.Ingresses) != 1 || !strings.Contains(out.String(), "https://git.lab.example/") {
		t.Fatalf("unexpected output:\n%s", out.String())
	}
}

func TestBoxInitRejectsBadInput(t *testing.T) {
	for _, args := range [][]string{
		{"box"},
		{"box", "init", "Bad_Name", "-f", "-"},
		{"box", "init", "--node-port", "80", "-f", "-"},
		{"box", "init", "a", "b", "-f", "-"},
	} {
		var out, errOut bytes.Buffer
		if code := Run(args, &out, &errOut); code == 0 {
			t.Errorf("%v: want failure", args)
		}
	}
}
