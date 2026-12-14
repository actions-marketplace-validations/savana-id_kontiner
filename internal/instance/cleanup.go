package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// Stopper stops and removes the container backing an instance. runtime.Runc
// satisfies this interface.
type Stopper interface {
	Delete(ctx context.Context, id string, force bool) error
}

// Discarder removes an instance's disposable rootfs. image.RootFS satisfies
// this interface.
type Discarder interface {
	Discard(ctx context.Context, dest string) error
}

// Cleanup tears down an instance after it stops or fails.
type Cleanup struct {
	Stopper   Stopper
	Discarder Discarder
}

// Instance performs best-effort teardown: force-delete the container, discard
// the rootfs, and remove the instance directory. Every step is attempted even
// if an earlier one fails, so a single error does not leak the rest; the
// combined error (if any) is returned.
func (c Cleanup) Instance(ctx context.Context, id, rootfsDir, instanceDir string) error {
	var errs []error
	if c.Stopper != nil && id != "" {
		if err := c.Stopper.Delete(ctx, id, true); err != nil {
			errs = append(errs, fmt.Errorf("delete container: %w", err))
		}
	}
	if c.Discarder != nil && rootfsDir != "" {
		if err := c.Discarder.Discard(ctx, rootfsDir); err != nil {
			errs = append(errs, fmt.Errorf("discard rootfs: %w", err))
		}
	}
	if instanceDir != "" {
		if err := os.RemoveAll(instanceDir); err != nil {
			errs = append(errs, fmt.Errorf("remove instance dir: %w", err))
		}
	}
	return errors.Join(errs...)
}
