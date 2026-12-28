package volume

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/savana-id/kontiner/internal/cluster"
)

func TestReadQgroup(t *testing.T) {
	n := func(v uint64) *uint64 { return &v }
	for name, c := range map[string]struct {
		files map[string]string
		want  cluster.VolumeUsage
		none  bool // ErrNoUsage
		fails bool // another error
	}{
		"limited": {files: map[string]string{"inconsistent": "0", "0_257/referenced": "4096", "0_257/limit_flags": "1", "0_257/max_referenced": "8192"},
			want: cluster.VolumeUsage{UsedBytes: n(4096), LimitBytes: n(8192)}},
		"no limit": {files: map[string]string{"inconsistent": "0", "0_257/referenced": "4096", "0_257/limit_flags": "0", "0_257/max_referenced": "0"},
			want: cluster.VolumeUsage{UsedBytes: n(4096), Unlimited: true}},
		"only a limit on exclusive data": {files: map[string]string{"0_257/referenced": "1", "0_257/limit_flags": "2", "0_257/max_referenced": "0"},
			want: cluster.VolumeUsage{UsedBytes: n(1), Unlimited: true}},
		"empty": {files: map[string]string{"0_257/referenced": "0", "0_257/limit_flags": "1", "0_257/max_referenced": "8192"},
			want: cluster.VolumeUsage{UsedBytes: n(0), LimitBytes: n(8192)}},
		"quotas off":        {none: true},
		"another subvolume": {files: map[string]string{"0_258/referenced": "1", "0_258/limit_flags": "0"}, none: true},
		"counting again": {files: map[string]string{"inconsistent": "1", "0_257/referenced": "4096", "0_257/limit_flags": "0"},
			none: true},
		"not a number": {files: map[string]string{"0_257/referenced": "many", "0_257/limit_flags": "0"}, fails: true},
		"limit gone":   {files: map[string]string{"0_257/referenced": "1", "0_257/limit_flags": "1"}, fails: true},
	} {
		dir := t.TempDir()
		for f, v := range c.files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := readQgroup(dir, 257)
		if errors.Is(err, ErrNoUsage) != c.none || (err != nil) != (c.none || c.fails) || !same(got.LimitBytes, c.want.LimitBytes) ||
			err == nil && !same(got.UsedBytes, c.want.UsedBytes) || got.Unlimited != c.want.Unlimited {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}

func same(a, b *uint64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func TestUsageOfPlainDirectory(t *testing.T) {
	s := NewStore(t.TempDir(), DirSubvolumer{})
	if _, err := s.Create(t.Context(), "data", "a"); err != nil {
		t.Fatal(err)
	}
	if u, err := s.Usage("data"); !errors.Is(err, ErrNoUsage) {
		t.Errorf("%+v %v", u, err)
	}
}

// TestBtrfsUsageSmoke compares with the real kernel. It turns quotas on for
// the filesystem, so it needs one of its own: run as root with
// KONTINER_QUOTA_DIR on a new Btrfs.
func TestBtrfsUsageSmoke(t *testing.T) {
	base := os.Getenv("KONTINER_QUOTA_DIR")
	if base == "" || os.Geteuid() != 0 {
		t.Skip("set KONTINER_QUOTA_DIR to a new Btrfs and run as root")
	}
	btrfs := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("btrfs", args...).CombinedOutput(); err != nil {
			t.Fatalf("btrfs %v: %v\n%s", args, err, out)
		}
	}
	s := NewStore(filepath.Join(base, "volumes"), BtrfsSubvolumer{})
	for _, name := range []string{"data", "other"} {
		if _, err := s.Create(context.Background(), name, "a"); err != nil {
			t.Fatal(err)
		}
	}
	if u, err := s.Usage("data"); !errors.Is(err, ErrNoUsage) {
		t.Errorf("quotas off: %+v %v", u, err)
	}
	btrfs("quota", "enable", base)
	btrfs("quota", "rescan", "-w", base)
	write := func(name string, size int) {
		t.Helper()
		b := make([]byte, size)
		for i := range b {
			b[i] = byte(i * 7)
		}
		if err := os.WriteFile(filepath.Join(s.Path(name), "file"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		btrfs("filesystem", "sync", base)
	}
	write("data", 8<<20)
	btrfs("qgroup", "limit", "20M", s.Path("other"))
	btrfs("filesystem", "sync", base)

	u, err := s.Usage("data")
	if err != nil || u.UsedBytes == nil || *u.UsedBytes < 8<<20 || *u.UsedBytes > 9<<20 || u.LimitBytes != nil || !u.Unlimited {
		t.Errorf("no limit: %+v %v", u, err)
	}
	u, err = s.Usage("other")
	if err != nil || u.UsedBytes == nil || *u.UsedBytes > 1<<20 || u.LimitBytes == nil || *u.LimitBytes != 20<<20 || u.Unlimited {
		t.Errorf("limited: %+v %v", u, err)
	}
	// The limit is the kernel's: more does not fit.
	if err := os.WriteFile(filepath.Join(s.Path("other"), "file"), make([]byte, 40<<20), 0o600); !errors.Is(err, syscall.EDQUOT) {
		t.Errorf("over the limit: %v", err)
	}
	// A plain directory on Btrfs is not the subvolume around it.
	dirs := NewStore(filepath.Join(base, "volumes"), DirSubvolumer{})
	if _, err := dirs.Create(context.Background(), "plain", "a"); err != nil {
		t.Fatal(err)
	}
	if u, err := dirs.Usage("plain"); !errors.Is(err, ErrNoUsage) {
		t.Errorf("plain directory: %+v %v", u, err)
	}
	btrfs("quota", "disable", base)
	if u, err := s.Usage("data"); !errors.Is(err, ErrNoUsage) {
		t.Errorf("quotas off again: %+v %v", u, err)
	}
}
