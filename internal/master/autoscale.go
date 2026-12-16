package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/hpa"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/quantity"
)

// AutoscalerCaller is the identity recorded on the revisions the horizontal
// autoscaler makes.
const AutoscalerCaller = "system:autoscaler"

// hpaKey names a workload in the Autoscaler's state and in metrics.
func hpaKey(box, workload string) string { return box + "/" + workload }

// hpaSpec is the autoscaler spec of a workload's scaling, defaults filled in.
func hpaSpec(s manifest.Scaling) hpa.Spec {
	return hpa.Spec{MinReplicas: s.MinReplicas, MaxReplicas: s.MaxReplicas, TargetCPUUtilization: s.TargetCPUUtilization}
}

// ScaleWorkloads runs one pass of the horizontal autoscaler: for every
// workload that scales horizontally (manifest.WorkloadSpec.Autoscale: mode
// horizontal, or by default) it evaluates the CPU use the workers
// reported and, when the replica count should change, records it as a new
// revision of the Box through PatchWorkload, which only starts or stops
// instances.
//
// A Box with an operation in progress is skipped: the operation holds the
// Box's lock, and its instances are still changing. A CPU sample counts only
// when the worker reported it within HeartbeatGrace. Errors of one workload
// do not stop the others; they are returned together.
func (m *Master) ScaleWorkloads(now time.Time) error {
	if m.Autoscaler == nil {
		return nil
	}
	records, err := m.KV.List("boxes/")
	if err != nil {
		return err
	}
	open, err := m.OpenBoxes()
	if err != nil {
		return err
	}
	busy := map[string]bool{}
	for _, b := range open {
		busy[b] = true
	}
	all, _, err := m.assignments()
	if err != nil {
		return err
	}
	running := map[string][]Assignment{}
	for _, a := range all {
		if !a.Stop && a.Job == "" {
			k := hpaKey(a.Box, a.Workload)
			running[k] = append(running[k], a)
		}
	}

	keys := make([]string, 0, len(records))
	for k := range records {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seen := map[string]bool{}
	var errs []error
	for _, k := range keys {
		var rec BoxRecord
		if err := json.Unmarshal(records[k].Value, &rec); err != nil {
			return err
		}
		for _, w := range rec.Bundle.Workloads {
			sc, ok := w.Spec.Autoscale()
			if !ok {
				continue
			}
			key := hpaKey(rec.Name, w.Name)
			seen[key] = true
			if busy[rec.Name] {
				continue
			}
			if err := m.scaleWorkload(rec, w, sc, running[key], now); err != nil {
				errs = append(errs, fmt.Errorf("autoscale %s: %w", key, err))
			}
		}
	}
	for _, s := range m.Autoscaler.Statuses() {
		if !seen[s.Workload] {
			m.Autoscaler.Forget(s.Workload)
		}
	}
	return errors.Join(errs...)
}

func (m *Master) scaleWorkload(rec BoxRecord, w manifest.Named[manifest.WorkloadSpec], sc manifest.Scaling, instances []Assignment, now time.Time) error {
	millis, err := quantity.ParseCPUMillis(w.Spec.Resources.Requests.CPU)
	if err != nil || millis <= 0 {
		return errors.New("horizontal scaling needs resources.requests.cpu (set scaling.mode manual to keep a fixed count)")
	}
	in := hpa.Input{Now: now, Current: w.Spec.Replicas, RequestCores: float64(millis) / 1000, Placed: len(instances)}
	for _, a := range instances {
		r := hpa.Replica{InstanceID: a.InstanceID}
		if st := a.Status; st != nil && now.Sub(st.ReportedAt) <= HeartbeatGrace {
			r.Ready = st.Ready
			if st.CPUCores != nil {
				r.HasSample, r.UsedCores = true, *st.CPUCores
			}
		}
		in.Replicas = append(in.Replicas, r)
	}
	d, err := m.Autoscaler.Evaluate(hpaKey(rec.Name, w.Name), hpaSpec(sc), in)
	if err != nil || d.Desired == in.Current {
		return err
	}
	patch, _ := json.Marshal(map[string]int{"replicas": d.Desired})
	_, err = m.PatchWorkload(rec.Name, w.Name, patch, rec.Revision, autoscaleKey(rec, w.Name, d.Desired), AutoscalerCaller)
	if errors.Is(err, ErrStaleRevision) || errors.Is(err, operation.ErrTargetBusy) {
		return nil // the Box changed in between: the next pass sees the new revision
	}
	return err
}

// autoscaleKey makes a retried scale of the same revision to the same count
// one operation.
func autoscaleKey(rec BoxRecord, workload string, replicas int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%d", rec.Name, rec.Revision, workload, replicas)))
	return "autoscale-" + hex.EncodeToString(sum[:16])
}

// declaredReplicas is the replica count b declares for each workload.
func declaredReplicas(b *manifest.Bundle) map[string]int {
	out := make(map[string]int, len(b.Workloads))
	for _, w := range b.Workloads {
		out[w.Name] = w.Spec.Replicas
	}
	return out
}

// keepScaledReplicas returns b with, for each workload that scales
// horizontally in both prev and b and whose declared replicas did not change
// since prev was applied, the replica count of prev bounded by b's min/max:
// applying the same manifest again does not undo the autoscaler, while a
// changed replicas is the operator's decision and applies as given. It
// returns nil when nothing changes.
func keepScaledReplicas(prev BoxRecord, b *manifest.Bundle) *manifest.Bundle {
	was := map[string]int{}
	for _, w := range prev.Bundle.Workloads {
		if _, ok := w.Spec.Autoscale(); ok {
			was[w.Name] = w.Spec.Replicas
		}
	}
	var out *manifest.Bundle
	for i, w := range b.Workloads {
		n, ok := was[w.Name]
		sc, scales := w.Spec.Autoscale()
		declared, known := prev.DeclaredReplicas[w.Name]
		if !ok || !scales || !known || declared != w.Spec.Replicas {
			continue
		}
		n = max(sc.MinReplicas, min(sc.MaxReplicas, n))
		if n == w.Spec.Replicas {
			continue
		}
		if out == nil {
			c := *b
			c.Workloads = append([]manifest.Named[manifest.WorkloadSpec](nil), b.Workloads...)
			out = &c
		}
		out.Workloads[i].Spec.Replicas = n
	}
	return out
}
