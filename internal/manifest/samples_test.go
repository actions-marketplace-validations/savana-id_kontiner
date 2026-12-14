package manifest

import (
	"os"
	"path/filepath"
	"testing"
)

// The sample manifests under scripts/samples must stay valid.
func TestSampleManifestsParse(t *testing.T) {
	files, _ := filepath.Glob("../../scripts/samples/*.yaml")
	if len(files) == 0 {
		t.Fatal("no samples found")
	}
	for _, f := range files {
		r, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(r); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		r.Close()
	}
}
