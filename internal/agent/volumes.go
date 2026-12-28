package agent

import (
	"context"
	"fmt"
	"io"
	"sort"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/volume"
)

// LocalVolumes creates the volumes the master asks this node to hold
// (kt volume create) and lists the ones it holds for the status
// report, which is what the scheduler places stateful instances by.
type LocalVolumes struct {
	Store volume.Store
	Node  string
	// Measure replaces Store.Usage in tests.
	Measure func(name string) (cluster.VolumeUsage, error)
}

// Names lists the volumes on this node. A copy received by a move whose
// ownership commit is not confirmed yet is not the volume, so it is left out.
func (l *LocalVolumes) Names() ([]string, error) {
	vs, err := l.Store.List()
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, v := range vs {
		if v.PendingMove == "" {
			out = append(out, v.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Usage measures the named volumes. One that cannot be measured is left out:
// it is not known, which is not the same as empty.
func (l *LocalVolumes) Usage(names []string) map[string]cluster.VolumeUsage {
	measure := l.Measure
	if measure == nil {
		measure = l.Store.Usage
	}
	out := map[string]cluster.VolumeUsage{}
	for _, name := range names {
		if u, err := measure(name); err == nil {
			out[name] = u
		}
	}
	return out
}

// Ensure creates each requested volume this node lacks. It reports whether
// it created any.
func (l *LocalVolumes) Ensure(ctx context.Context, names []string, log io.Writer) (bool, []string) {
	var created bool
	var errs []string
	for _, name := range names {
		if l.Store.Exists(name) {
			continue
		}
		if _, err := l.Store.CreateUnprepared(ctx, name, l.Node); err != nil {
			errs = append(errs, fmt.Sprintf("create volume %s: %v", name, err))
			continue
		}
		created = true
		if log != nil {
			fmt.Fprintf(log, "worker: created volume %s\n", name)
		}
	}
	return created, errs
}
