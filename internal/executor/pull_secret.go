package executor

import (
	"context"
	"fmt"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/image"
)

// pullContext returns ctx carrying the credentials of the workload's
// imagePullSecrets, fetched from the master for this assignment just before
// the pull (never written to disk). It waits while a Secret is missing, as
// for mounted Secrets, and fails on a Secret that holds no usable
// credentials. Earlier Secrets win for a host; the node's own
// registry-auth.json is the fallback for hosts none of them names.
func (e *Executor) pullContext(ctx context.Context, in *inst) (context.Context, error) {
	refs := in.a.Spec.ImagePullSecrets
	if len(refs) == 0 {
		return ctx, nil
	}
	for {
		reply, err := e.cfg.Material.InstanceMaterial(ctx, in.a.InstanceID, in.a.PlacementGeneration, "")
		if err == nil {
			missing := ""
			kc := image.StaticKeychain{}
			for _, ref := range refs {
				values, ok := reply.Secrets[ref.Ref]
				if !ok {
					missing = ref.Ref
					break
				}
				c, err := image.PullSecretCredentials(values)
				if err != nil {
					return nil, fmt.Errorf("imagePullSecrets %s: %w", ref.Ref, err)
				}
				kc.Merge(c)
			}
			if missing == "" {
				return image.WithCredentials(ctx, kc), nil
			}
			e.set(in, func(st *agent.ExecStatus) { st.Reason = "image pull secret " + missing + " not available" })
		} else {
			e.set(in, func(st *agent.ExecStatus) { st.Reason = "image pull secrets not available" })
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
