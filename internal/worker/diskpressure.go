package worker

import "sync"

// DiskPressure decides when the worker reports disk pressure. Pressure starts
// when free space drops below the threshold (the larger of MinFreeBytes and
// MinFreeRatio of the filesystem) and clears only once free space is back
// above the threshold plus ReleaseMargin, so a node near the line does not
// flap between schedulable and not.
type DiskPressure struct {
	MinFreeBytes  int64
	MinFreeRatio  float64
	ReleaseMargin float64 // fraction of the threshold; default 0.1

	mu     sync.Mutex
	active bool
}

func (p *DiskPressure) threshold(total int64) int64 {
	t := p.MinFreeBytes
	if byRatio := int64(p.MinFreeRatio * float64(total)); byRatio > t {
		t = byRatio
	}
	return t
}

// Observe updates the state from the filesystem's free and total bytes and
// reports whether the node is under pressure.
func (p *DiskPressure) Observe(free, total int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.threshold(total)
	margin := p.ReleaseMargin
	if margin == 0 {
		margin = 0.1
	}
	switch {
	case free < t:
		p.active = true
	case p.active && float64(free) >= float64(t)*(1+margin):
		p.active = false
	}
	return p.active
}
