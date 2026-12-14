package logship

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/logbuf"
)

const (
	replayRecords = 256
	replayBytes   = 256 << 10
)

// Replay delivers a single instance's retained console logs.
type Replay struct {
	Dir    string
	Labels Labels
	Pusher Pusher
}

type position struct {
	Device uint64
	Inode  uint64
	Offset int64
	Length int
	Digest [32]byte
}

// Batch sends at most one bounded batch and reports its accepted record count.
// gap indicates that the previous checkpoint is no longer retained. A lost
// response or a failed checkpoint write can cause delivery of the same batch
// again. A failed push never advances the checkpoint.
func (r Replay) Batch(ctx context.Context) (count int, gap bool, err error) {
	if err := r.Labels.Validate(); err != nil {
		return 0, false, err
	}
	if r.Pusher == nil {
		return 0, false, errors.New("logship: replay requires a pusher")
	}
	lock, err := lockReplay(r.Dir)
	if err != nil {
		return 0, false, err
	}
	defer lock.Close()
	checkpoint := filepath.Join(r.Dir, "loki-checkpoint.json")
	var previous position
	data, err := os.ReadFile(checkpoint)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &previous); err != nil {
			return 0, false, fmt.Errorf("read Loki checkpoint: %w", err)
		}
		if previous.Length <= 0 || previous.Length > replayBytes || previous.Offset < int64(previous.Length) {
			return 0, false, errors.New("logship: invalid Loki checkpoint")
		}
	case !errors.Is(err, os.ErrNotExist):
		return 0, false, err
	}

	paths, err := logbuf.InstanceSegments(r.Dir)
	if err != nil {
		return 0, false, err
	}
	files := make([]*os.File, 0, len(paths))
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			for _, opened := range files {
				opened.Close()
			}
			return 0, false, fmt.Errorf("open retained log segment: %w", err)
		}
		files = append(files, f)
	}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	// Rotation renames segments. Check their names still resolve to the files
	// we opened before relying on their order. Open handles survive later renames.
	for i, path := range paths {
		current, err := os.Stat(path)
		if err != nil {
			return 0, false, err
		}
		opened, err := files[i].Stat()
		if err != nil {
			return 0, false, err
		}
		if !os.SameFile(current, opened) {
			return 0, false, errors.New("logship: logs rotated while opening segments")
		}
	}

	start, offset := 0, int64(0)
	gap = previous.Length != 0
	if gap {
		for i, f := range files {
			device, inode, err := fileIdentity(f)
			if err != nil {
				return 0, false, err
			}
			if device != previous.Device || inode != previous.Inode {
				continue
			}
			record := make([]byte, previous.Length)
			_, err = f.ReadAt(record, previous.Offset-int64(previous.Length))
			if err != nil && !errors.Is(err, io.EOF) {
				return 0, false, err
			}
			if err == nil && sha256.Sum256(record) == previous.Digest {
				start, offset, gap = i, previous.Offset, false
			}
			break
		}
	}
	for _, f := range files[start:] {
		if err := ctx.Err(); err != nil {
			return 0, gap, err
		}
		count, err := r.sendSegment(ctx, f, offset, checkpoint)
		if count != 0 || err != nil {
			return count, gap, err
		}
		offset = 0
	}
	return 0, gap, nil
}

func (r Replay) sendSegment(ctx context.Context, f *os.File, offset int64, checkpoint string) (int, error) {
	device, inode, err := fileIdentity(f)
	if err != nil {
		return 0, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}

	reader := bufio.NewReaderSize(f, replayBytes+1)
	batch := NewShipper(r.Pusher, replayRecords)
	next := position{Device: device, Inode: inode, Offset: offset}
	for batch.Pending() < replayRecords {
		raw, err := reader.ReadSlice('\n')
		if errors.Is(err, io.EOF) {
			break // A partial final line may still be in the process of being written.
		}
		if err != nil {
			return 0, fmt.Errorf("read console record: %w", err)
		}
		if len(raw) > replayBytes {
			return 0, errors.New("logship: console record exceeds replay limit")
		}
		if next.Offset-offset+int64(len(raw)) > replayBytes {
			break
		}
		record := string(bytes.TrimSuffix(raw, []byte("\n")))
		timestamp, _, ok := strings.Cut(record, " ")
		if !ok {
			return 0, errors.New("logship: console record has no timestamp")
		}
		ts, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil {
			return 0, errors.New("logship: invalid console timestamp")
		}
		if err := batch.Enqueue(r.Labels, Entry{TS: ts, Line: record}); err != nil {
			return 0, err
		}
		next.Offset += int64(len(raw))
		next.Length = len(raw)
		next.Digest = sha256.Sum256(raw)
	}
	count := batch.Pending()
	if count == 0 {
		return 0, nil
	}
	if err := batch.Flush(ctx); err != nil {
		return 0, err
	}
	return count, savePosition(checkpoint, next)
}

func savePosition(path string, next position) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".loki-checkpoint-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(next)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
