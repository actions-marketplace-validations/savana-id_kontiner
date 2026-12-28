package sdk_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/sdk"
)

// boxOf returns workload web as the SDK reads it from the given spec.
func boxOf(t *testing.T, spec string) *sdk.Workload {
	t.Helper()
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"name":"shop","revision":1,"bundle":{"workloads":[{"name":"web","spec":`+spec+`}]}}`)
	})
	w, err := c.GetWorkload(t.Context(), "shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// Every spec is what the master sends, and the mode is what it acts on.
func TestWorkloadLimits(t *testing.T) {
	cpu := manifest.ResourceList{CPU: "100m", Memory: "64Mi"}
	volumes := []manifest.VolumeMount{{Name: "data", MountPath: "/data"}}
	for name, x := range map[string]struct {
		spec manifest.WorkloadSpec
		mode string
	}{
		"nothing set":        {manifest.WorkloadSpec{Replicas: 1}, sdk.ScalingHorizontal},
		"no replicas":        {manifest.WorkloadSpec{}, sdk.ScalingManual},
		"volumes":            {manifest.WorkloadSpec{Replicas: 1, Volumes: volumes}, sdk.ScalingManual},
		"manual":             {manifest.WorkloadSpec{Replicas: 1, Scaling: manifest.Scaling{Mode: "manual"}}, sdk.ScalingManual},
		"horizontal":         {manifest.WorkloadSpec{Replicas: 1, Scaling: manifest.Scaling{Mode: "horizontal", MaxReplicas: 4}}, sdk.ScalingHorizontal},
		"horizontal at 0":    {manifest.WorkloadSpec{Scaling: manifest.Scaling{Mode: "horizontal"}}, sdk.ScalingHorizontal},
		"only a minimum":     {manifest.WorkloadSpec{Scaling: manifest.Scaling{MinReplicas: 1}}, sdk.ScalingHorizontal},
		"only a maximum":     {manifest.WorkloadSpec{Scaling: manifest.Scaling{MaxReplicas: 3}}, sdk.ScalingHorizontal},
		"only a target":      {manifest.WorkloadSpec{Scaling: manifest.Scaling{TargetCPUUtilization: 0.5}}, sdk.ScalingHorizontal},
		"vertical recommend": {manifest.WorkloadSpec{Replicas: 1, Scaling: manifest.Scaling{Mode: "verticalRecommend"}}, sdk.ScalingVerticalRecommend},
	} {
		for _, pids := range []int64{0, 128} {
			x.spec.Resources = manifest.Resources{Requests: cpu, Limits: manifest.ResourceList{CPU: "1", Memory: "128Mi", PIDs: pids}}
			raw, err := json.Marshal(x.spec)
			if err != nil {
				t.Fatal(err)
			}
			w := boxOf(t, string(raw))
			if w.ScalingMode != x.mode || w.PIDs != pids || w.Limits != (sdk.Resources{CPUMillis: 1000, MemBytes: 128 << 20}) {
				t.Errorf("%s: mode %q, pids %d, limits %+v", name, w.ScalingMode, w.PIDs, w.Limits)
			}
			if _, scales := x.spec.Autoscale(); scales != (w.ScalingMode == sdk.ScalingHorizontal) {
				t.Errorf("%s: the master scales it: %v, the SDK says %q", name, scales, w.ScalingMode)
			}
		}
	}
}

// A master that does not send the fields: not known is not manual.
func TestWorkloadLimitsOlderMaster(t *testing.T) {
	w := boxOf(t, `{"image":"x","replicas":1,"resources":{"requests":{"cpu":"100m","memory":"64Mi"}}}`)
	if w.ScalingMode != "" || w.PIDs != 0 || w.Requests.CPUMillis != 100 || w.Limits != (sdk.Resources{}) {
		t.Errorf("%+v", w)
	}
	if w := boxOf(t, `{"image":"x","replicas":1,"resources":{"requests":{"memory":"64Mi"}},"scaling":{"mode":""}}`); w.ScalingMode != sdk.ScalingManual {
		t.Errorf("without a CPU request: %q", w.ScalingMode)
	}
}
