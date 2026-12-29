package volume

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// BtrfsStream runs the btrfs send and receive halves of a volume transfer.
type BtrfsStream struct {
	Binary string // defaults to "btrfs"
}

func (b BtrfsStream) command(ctx context.Context, args ...string) *exec.Cmd {
	bin := b.Binary
	if bin == "" {
		bin = "btrfs"
	}
	return exec.CommandContext(ctx, bin, args...)
}

// run executes cmd and folds the tail of its stderr into the error.
func run(cmd *exec.Cmd) error {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 512 {
			msg = "..." + msg[len(msg)-512:]
		}
		if msg != "" {
			return fmt.Errorf("%s %s: %w: %s", filepath.Base(cmd.Path), cmd.Args[1], err, msg)
		}
		return fmt.Errorf("%s %s: %w", filepath.Base(cmd.Path), cmd.Args[1], err)
	}
	return nil
}

// Send writes the send stream of read-only snapshot snap to w.
func (b BtrfsStream) Send(ctx context.Context, snap string, w io.Writer) error {
	cmd := b.command(ctx, "send", "-q", snap)
	cmd.Stdout = w
	return run(cmd)
}

// ReceiveInto is the destination half: it receives the stream from r and
// leaves a writable copy at destStaging. The received read-only snapshot
// (named base, as on the source) is removed again afterwards. On failure
// nothing is left behind.
func (b BtrfsStream) ReceiveInto(ctx context.Context, r io.Reader, destStaging, base string) (err error) {
	if base == "" || strings.ContainsRune(base, '/') || base == "." || base == ".." {
		return fmt.Errorf("receive: bad snapshot name %q", base)
	}
	recv := destStaging + ".recv"
	if err := os.Mkdir(recv, 0o700); err != nil {
		// StartReceive makes it ahead; what is in it would be another's.
		ents, rerr := os.ReadDir(recv)
		if !errors.Is(err, os.ErrExist) || rerr != nil || len(ents) > 0 {
			return fmt.Errorf("receive: %w", err)
		}
	}
	received := filepath.Join(recv, base)
	defer func() {
		if _, serr := os.Stat(received); serr == nil {
			if derr := run(b.command(context.WithoutCancel(ctx), "subvolume", "delete", received)); derr != nil && err == nil {
				err = derr
			}
		}
		_ = os.Remove(recv)
		if err != nil {
			if _, serr := os.Stat(destStaging); serr == nil {
				_ = run(b.command(context.WithoutCancel(ctx), "subvolume", "delete", destStaging))
			}
		}
	}()
	cmd := b.command(ctx, "receive", "-e", recv)
	cmd.Stdin = r
	if err := run(cmd); err != nil {
		return err
	}
	if _, err := os.Stat(received); err != nil {
		return fmt.Errorf("receive: stream did not contain %s: %w", base, err)
	}
	return run(b.command(ctx, "subvolume", "snapshot", received, destStaging))
}

// Channel carries a send stream to the destination worker and runs the
// receiving half there (BtrfsStream.ReceiveInto). It returns once the
// destination has finished, or failed, receiving.
type Channel func(ctx context.Context, r io.Reader, destStaging, base string) error

// LocalChannel receives on this host: both stores are on one machine (tests,
// or a move between two Btrfs filesystems of one worker).
func LocalChannel(b BtrfsStream) Channel {
	return func(ctx context.Context, r io.Reader, destStaging, base string) error {
		return b.ReceiveInto(ctx, r, destStaging, base)
	}
}

// BtrfsReplicator transfers a read-only snapshot with btrfs send over
// Channel. It implements Replicator.
type BtrfsReplicator struct {
	Stream  BtrfsStream
	Channel Channel
}

// Replicate sends snapPath and waits for the destination to finish.
func (r BtrfsReplicator) Replicate(ctx context.Context, snapPath, destStaging string) error {
	if r.Channel == nil {
		return errors.New("replicate: no channel to the destination")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	type result struct {
		err    error
		caused bool // failed on its own, not because we stopped it
	}
	sendRes := make(chan result, 1)
	go func() {
		err := r.Stream.Send(ctx, snapPath, pw)
		sendRes <- result{err, err != nil && ctx.Err() == nil}
		pw.CloseWithError(err) // nil: EOF for the receiver
	}()
	recvErr := r.Channel(ctx, pr, destStaging, filepath.Base(snapPath))
	if recvErr != nil {
		cancel() // stop the sender when the receiver gave up
	}
	pr.CloseWithError(errors.New("receiver finished"))
	sr := <-sendRes
	switch {
	case sr.caused:
		// The sender failed first; the receiver's error is only the cut
		// stream, so it comes second.
		return errors.Join(wrapErr("send", sr.err), wrapErr("receive", recvErr))
	case recvErr != nil:
		return fmt.Errorf("receive: %w", recvErr) // any send error is our cancel
	case sr.err != nil:
		return fmt.Errorf("send: %w", sr.err)
	}
	return nil
}

func wrapErr(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}
