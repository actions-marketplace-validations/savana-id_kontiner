// Package vertical recommends CPU and memory for workloads in mode
// `verticalRecommend` and plans the resize once an operator approves the
// recommendation as a new revision (DESIGN.md).
//
// Recommendations use sustained CPU usage (a high percentile, not the mean),
// the memory peak, CPU throttling, and OOM kills. Nothing is applied
// automatically: a recommendation is only displayed until approved.
package vertical

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/cgroupstat"
	"github.com/savana-id/kontiner/internal/cluster"
)

const mib = 1 << 20

// Observation is one usage interval of one instance.
type Observation struct {
	At             time.Time
	CPUCores       float64 // average cores over the interval
	MemoryBytes    uint64  // highest memory seen (peak when the kernel has it)
	ThrottledRatio float64 // throttled periods / periods over the interval
	OOMKills       uint64  // OOM kills during the interval
}

// FromStats turns two consecutive cgroup readings into an Observation. ok is
// false when there is no usable interval (see cgroupstat.CPUCores).
func FromStats(prev, cur cgroupstat.Stat) (Observation, bool) {
	cores, ok := cgroupstat.CPUCores(prev, cur)
	if !ok {
		return Observation{}, false
	}
	o := Observation{At: cur.At, CPUCores: cores, MemoryBytes: cur.MemoryCurrent}
	if cur.HasMemoryPeak {
		o.MemoryBytes = max(o.MemoryBytes, cur.MemoryPeak)
	}
	if cur.NrPeriods > prev.NrPeriods && cur.NrThrottled >= prev.NrThrottled {
		o.ThrottledRatio = float64(cur.NrThrottled-prev.NrThrottled) / float64(cur.NrPeriods-prev.NrPeriods)
	}
	if cur.OOMKills > prev.OOMKills {
		o.OOMKills = cur.OOMKills - prev.OOMKills
	}
	return o, true
}

// Policy tunes the recommender. Zero fields take the defaults.
type Policy struct {
	Window            time.Duration // observations considered; default 7 days
	MinWindow         time.Duration // minimum span of data; default 24h
	MinSamples        int           // default 60
	CPUPercentile     float64       // sustained usage; default 0.9
	CPUMargin         float64       // headroom over the percentile; default 0.15
	MemoryMargin      float64       // headroom over the peak; default 0.2
	ThrottleThreshold float64       // mean throttled ratio that raises the CPU limit; default 0.1
	Hysteresis        float64       // relative change below which requests are kept; default 0.1
	MinCPUMillis      int64         // default 10m
	MinMemBytes       int64         // default 16Mi
}

func (p Policy) withDefaults() Policy {
	def := func(v *float64, d float64) {
		if *v == 0 {
			*v = d
		}
	}
	if p.Window == 0 {
		p.Window = 7 * 24 * time.Hour
	}
	if p.MinWindow == 0 {
		p.MinWindow = 24 * time.Hour
	}
	if p.MinSamples == 0 {
		p.MinSamples = 60
	}
	def(&p.CPUPercentile, 0.9)
	def(&p.CPUMargin, 0.15)
	def(&p.MemoryMargin, 0.2)
	def(&p.ThrottleThreshold, 0.1)
	def(&p.Hysteresis, 0.1)
	if p.MinCPUMillis == 0 {
		p.MinCPUMillis = 10
	}
	if p.MinMemBytes == 0 {
		p.MinMemBytes = 16 * mib
	}
	return p
}

// Resources are a workload's per-replica requests and limits. A zero limit
// means unlimited.
type Resources struct {
	Requests cluster.Resources
	Limits   cluster.Resources
}

// Recommendation is the recommender's output.
type Recommendation struct {
	Resources
	Sufficient bool     // enough data to recommend
	Change     bool     // differs meaningfully from the current resources
	Reasons    []string // why, for display
}

// Recommend computes a recommendation from observations of all replicas.
func Recommend(p Policy, cur Resources, obs []Observation, now time.Time) Recommendation {
	p = p.withDefaults()
	var in []Observation
	for _, o := range obs {
		if now.Sub(o.At) <= p.Window && !o.At.After(now) {
			in = append(in, o)
		}
	}
	keep := Recommendation{Resources: cur}
	if len(in) < p.MinSamples {
		keep.Reasons = []string{fmt.Sprintf("insufficient data: %d samples, need %d", len(in), p.MinSamples)}
		return keep
	}
	sort.Slice(in, func(i, j int) bool { return in[i].At.Before(in[j].At) })
	if span := in[len(in)-1].At.Sub(in[0].At); span < p.MinWindow {
		keep.Reasons = []string{fmt.Sprintf("insufficient data: %s observed, need %s", span.Round(time.Minute), p.MinWindow)}
		return keep
	}

	cpu := make([]float64, len(in))
	var peak uint64
	var throttled float64
	var ooms uint64
	for i, o := range in {
		cpu[i] = o.CPUCores
		peak = max(peak, o.MemoryBytes)
		throttled += o.ThrottledRatio
		ooms += o.OOMKills
	}
	throttled /= float64(len(in))
	sustained := percentile(cpu, p.CPUPercentile)

	rec := Recommendation{Sufficient: true}
	rec.Requests.CPUMillis = max(p.MinCPUMillis, roundUp(int64(math.Ceil(sustained*(1+p.CPUMargin)*1000)), 10))
	rec.Requests.MemBytes = max(p.MinMemBytes, roundUp(int64(math.Ceil(float64(peak)*(1+p.MemoryMargin))), mib))
	rec.Reasons = append(rec.Reasons,
		fmt.Sprintf("cpu p%.0f %.3f cores + %.0f%% headroom", p.CPUPercentile*100, sustained, p.CPUMargin*100),
		fmt.Sprintf("memory peak %d MiB + %.0f%% headroom", peak/mib, p.MemoryMargin*100))

	rec.Limits = cur.Limits
	if ooms > 0 && cur.Limits.MemBytes > 0 {
		// The observed peak is capped by the old limit, so it understates need.
		rec.Requests.MemBytes = max(rec.Requests.MemBytes, roundUp(int64(float64(cur.Limits.MemBytes)*1.2), mib))
		rec.Limits.MemBytes = roundUp(int64(float64(cur.Limits.MemBytes)*1.5), mib)
		rec.Reasons = append(rec.Reasons, fmt.Sprintf("%d OOM kill(s) at the memory limit: raise request and limit", ooms))
	}
	if throttled > p.ThrottleThreshold && cur.Limits.CPUMillis > 0 {
		rec.Limits.CPUMillis = roundUp(int64(float64(cur.Limits.CPUMillis)*1.5), 10)
		rec.Reasons = append(rec.Reasons, fmt.Sprintf("CPU throttled %.0f%% of periods: raise limit", throttled*100))
	}
	// A limit is never below its request.
	if rec.Limits.CPUMillis > 0 {
		rec.Limits.CPUMillis = max(rec.Limits.CPUMillis, rec.Requests.CPUMillis)
	}
	if rec.Limits.MemBytes > 0 {
		rec.Limits.MemBytes = max(rec.Limits.MemBytes, rec.Requests.MemBytes)
	}

	limitsChanged := rec.Limits != cur.Limits
	if !limitsChanged &&
		!differs(cur.Requests.CPUMillis, rec.Requests.CPUMillis, p.Hysteresis) &&
		!differs(cur.Requests.MemBytes, rec.Requests.MemBytes, p.Hysteresis) {
		rec.Requests = cur.Requests
		rec.Reasons = append(rec.Reasons, "within hysteresis: keep current resources")
		return rec
	}
	rec.Change = true
	return rec
}

func differs(cur, rec int64, frac float64) bool {
	if cur == 0 {
		return rec != 0
	}
	return math.Abs(float64(rec-cur))/float64(cur) > frac
}

func roundUp(v, step int64) int64 {
	if v <= 0 {
		return 0
	}
	return (v + step - 1) / step * step
}

// percentile uses nearest-rank on a copy of xs.
func percentile(xs []float64, q float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	idx := int(math.Ceil(q*float64(len(s)))) - 1
	return s[max(0, min(len(s)-1, idx))]
}
