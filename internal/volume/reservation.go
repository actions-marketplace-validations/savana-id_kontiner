package volume

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ErrWriterHeld is returned when a volume already has a writable attachment held
// by a different instance. A volume has at most one writable attachment at a
// time (DESIGN: one owner, at most one writer); this invariant is enforced on
// the worker from standalone, before any master exists.
var ErrWriterHeld = errors.New("volume already has a writable attachment")

// writerRecord is the on-disk reservation of a volume's single writable
// attachment. It is persisted so the agent can reconcile holders after a
// restart: the lock outlives the agent process.
type writerRecord struct {
	Instance string    `json:"instance"`
	Since    time.Time `json:"since"`
}

func (s Store) writerLockPath(name string) string {
	return filepath.Join(s.root, name, "writer.lock")
}

// Reserve claims the single writable attachment of a volume for instance. It
// must be called before the volume is bind-mounted writable. The claim is
// atomic against concurrent reservations — the record is written in full to a
// temporary file and then hard-linked into place, so a racing reserver either
// wins the link or observes a complete record, never a partial one. At most one
// instance holds the writer at a time.
//
// Re-reserving for the same instance succeeds without error, so an agent that
// retries after a crash, or reconciles its own still-running instance after a
// restart, reclaims its reservation idempotently.
func (s Store) Reserve(name, instance string) error {
	if instance == "" {
		return errors.New("reserve: empty instance id")
	}
	if !s.Exists(name) {
		return fmt.Errorf("volume %q not found", name)
	}

	rec := writerRecord{Instance: instance, Since: time.Now().UTC()}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	lock := s.writerLockPath(name)
	tmp, err := os.CreateTemp(filepath.Dir(lock), "writer-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Link(tmpName, lock); err != nil {
		if errors.Is(err, fs.ErrExist) {
			cur, rerr := s.Writer(name)
			if rerr != nil {
				return rerr
			}
			if cur == instance {
				return nil // idempotent reclaim
			}
			return fmt.Errorf("%w: held by %s", ErrWriterHeld, cur)
		}
		return err
	}
	return nil
}

// Writer returns the instance currently holding the volume's writable
// attachment, or "" if none. The agent uses it to reconcile after a restart:
// if the returned instance is no longer running, it calls Release.
func (s Store) Writer(name string) (string, error) {
	b, err := os.ReadFile(s.writerLockPath(name))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	var rec writerRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return "", fmt.Errorf("reservation of %q is corrupt: %w", name, err)
	}
	return rec.Instance, nil
}

// Release frees a volume's writable attachment. It must be called only after
// the instance has stopped and the volume is unmounted. Releasing an already
// free volume is a no-op; releasing one held by a different instance is
// refused so an agent cannot drop another instance's reservation.
func (s Store) Release(name, instance string) error {
	cur, err := s.Writer(name)
	if err != nil {
		return err
	}
	if cur == "" {
		return nil
	}
	if cur != instance {
		return fmt.Errorf("%w: held by %s, not %s", ErrWriterHeld, cur, instance)
	}
	if err := os.Remove(s.writerLockPath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
