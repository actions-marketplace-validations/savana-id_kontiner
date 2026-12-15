package executor

import (
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/runtime"
	"github.com/savana-id/kontiner/internal/secretenv"
)

type envRuntime interface {
	RunCommandWithFD(string, string, *os.File) *exec.Cmd
}

type secretEnvPipe struct {
	read, write *os.File
	data        []byte
}

func (p *secretEnvPipe) close() {
	_ = p.read.Close()
	_ = p.write.Close()
}

func (p *secretEnvPipe) start() {
	_ = p.read.Close()
	go func() {
		defer p.write.Close()
		_, _ = p.write.Write(p.data)
	}()
}

func (e *Executor) prepareSecretEnv(ctx context.Context, in *inst, base []string) (runtime.Mount, error) {
	if _, ok := e.cfg.Runtime.(envRuntime); !ok {
		return runtime.Mount{}, errors.New("runtime does not support secret environment delivery")
	}
	self, err := os.Executable()
	if err != nil {
		return runtime.Mount{}, err
	}
	binary, err := elf.Open(self)
	if err != nil {
		return runtime.Mount{}, err
	}
	for _, p := range binary.Progs {
		if p.Type == elf.PT_INTERP {
			_ = binary.Close()
			return runtime.Mount{}, errors.New("secretEnvFrom requires a statically built kt worker")
		}
	}
	_ = binary.Close()
	for {
		reply, err := e.cfg.Material.InstanceMaterial(ctx, in.a.InstanceID, in.a.PlacementGeneration, "")
		if err == nil {
			var sets []map[string][]byte
			missing := ""
			for _, ref := range in.a.Spec.SecretEnvFrom {
				set, ok := reply.Secrets[ref.Ref]
				if !ok {
					missing = ref.Ref
					break
				}
				sets = append(sets, set)
			}
			if missing == "" {
				values, err := secretenv.Merge(base, sets...)
				if err != nil {
					return runtime.Mount{}, err
				}
				data, err := json.Marshal(values)
				if err != nil || len(data) > secretenv.Limit {
					return runtime.Mount{}, errors.New("cannot encode secret environment")
				}
				read, write, err := os.Pipe()
				if err != nil {
					return runtime.Mount{}, err
				}
				in.envPipe = &secretEnvPipe{read: read, write: write, data: data}
				return runtime.Mount{Destination: "/.kontiner-secret-env", Source: self, Type: "bind", Options: []string{"bind", "ro", "nosuid", "nodev"}}, nil
			}
			e.set(in, func(st *agent.ExecStatus) { st.Reason = "secret " + missing + " not available" })
		} else {
			e.set(in, func(st *agent.ExecStatus) { st.Reason = "instance material not available" })
		}
		select {
		case <-ctx.Done():
			return runtime.Mount{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
