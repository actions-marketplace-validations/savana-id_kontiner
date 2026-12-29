package master

import (
	"slices"

	"github.com/savana-id/kontiner/internal/manifest"
)

// BoxManifest is a Box's desired revision as a manifest.
type BoxManifest struct {
	Box      string `json:"box"`
	Revision int64  `json:"revision"`
	Manifest string `json:"manifest"`
}

// Manifest returns a manifest that changes nothing when it is applied to the
// Box at this revision. It has the replicas that were asked for, not those
// that the autoscaler chose since. It fails with manifest.ErrNotRenderable
// rather than leave something out.
func (m *Master) Manifest(box string) (BoxManifest, error) {
	rec, _, err := m.getBox(box)
	if err != nil {
		return BoxManifest{}, err
	}
	b := rec.Bundle
	b.Workloads = slices.Clone(b.Workloads)
	for i := range b.Workloads {
		if n, ok := rec.DeclaredReplicas[b.Workloads[i].Name]; ok {
			b.Workloads[i].Spec.Replicas = n
		}
	}
	raw, err := manifest.Render(&b)
	if err != nil {
		return BoxManifest{}, err
	}
	return BoxManifest{Box: rec.Name, Revision: rec.Revision, Manifest: string(raw)}, nil
}
