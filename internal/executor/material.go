package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/runtime"
	"github.com/savana-id/kontiner/internal/secret"
	"github.com/savana-id/kontiner/internal/worker"
	"golang.org/x/sys/unix"
)

type materialSource interface {
	InstanceMaterial(context.Context, string, uint64, string) (api.InstanceMaterial, error)
}

type instanceMaterial struct {
	dir      string
	uid, gid int
	key, csr []byte
	renewAt  time.Time
	epoch    int64
	previous map[string]map[string][]byte
}

func (e *Executor) prepareMaterial(ctx context.Context, in *inst, uid, gid uint32) ([]runtime.Mount, error) {
	if len(in.a.Spec.Secrets) == 0 && !in.a.APIAccess {
		return nil, nil
	}
	if e.cfg.Material == nil {
		return nil, errors.New("secrets are not supported by this worker without a control plane connection")
	}
	m := &instanceMaterial{dir: filepath.Join(e.dir(in.a.InstanceID), "material"), uid: int(uid), gid: int(gid)}
	if ids := e.cfg.UserNS; ids != nil {
		if uid >= ids.Size || gid >= ids.Size {
			return nil, errors.New("material owner outside user namespace range")
		}
		m.uid += int(ids.HostUID)
		m.gid += int(ids.HostGID)
	}
	for _, ref := range in.a.Spec.Secrets {
		if !manifest.ValidName(ref.Ref) {
			return nil, errors.New("expected a Box-local Secret name")
		}
	}
	if err := os.Mkdir(m.dir, 0o700); err != nil {
		return nil, err
	}
	if err := unix.Mount("tmpfs", m.dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0711,size=16m"); err != nil {
		_ = os.Remove(m.dir)
		return nil, fmt.Errorf("mount instance material tmpfs: %w", err)
	}
	if in.a.APIAccess {
		var err error
		m.key, m.csr, err = worker.GenerateCSR(in.a.InstanceID)
		if err != nil {
			return nil, err
		}
	}
	var mounts []runtime.Mount
	for i, ref := range in.a.Spec.Secrets {
		host := filepath.Join(m.dir, strconv.Itoa(i))
		if err := m.mkdir(host); err != nil {
			return nil, err
		}
		mounts = append(mounts, secret.BindMount(host, ref.MountPath))
	}
	if in.a.APIAccess {
		host := filepath.Join(m.dir, "identity")
		if err := m.mkdir(host); err != nil {
			return nil, err
		}
		if err := m.write(host, "tls.key", m.key); err != nil {
			return nil, err
		}
		mounts = append(mounts, secret.BindMount(host, "/run/kontiner"))
	}
	for {
		reply, err := e.fetchMaterial(ctx, in, m)
		if err == nil {
			missing := ""
			for _, ref := range in.a.Spec.Secrets {
				if _, available := reply.Secrets[ref.Ref]; !available {
					missing = ref.Ref
					break
				}
			}
			if missing == "" {
				if err = m.update(in.a.Spec.Secrets, reply); err != nil {
					return nil, err
				}
				in.material = m
				break
			}
			e.set(in, func(st *agent.ExecStatus) { st.Reason = "secret " + missing + " not available" })
		} else {
			e.set(in, func(st *agent.ExecStatus) { st.Reason = "instance material not available" })
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return mounts, nil
}

func (e *Executor) fetchMaterial(ctx context.Context, in *inst, m *instanceMaterial) (api.InstanceMaterial, error) {
	csr := ""
	if in.a.APIAccess && time.Now().After(m.renewAt) {
		csr = string(m.csr)
	}
	return e.cfg.Material.InstanceMaterial(ctx, in.a.InstanceID, in.a.PlacementGeneration, csr)
}

func (e *Executor) refreshMaterial(ctx context.Context, in *inst) {
	if in.material == nil {
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reply, err := e.fetchMaterial(ctx, in, in.material)
			if err == nil {
				err = in.material.update(in.a.Spec.Secrets, reply)
			}
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(e.cfg.Log, "executor: %s instance material refresh failed\n", in.a.InstanceID)
			}
		}
	}
}

func (m *instanceMaterial) update(refs []manifest.SecretMount, reply api.InstanceMaterial) error {
	if m.epoch != reply.ControlPlaneEpoch {
		m.epoch = reply.ControlPlaneEpoch
		m.renewAt = time.Time{}
	}
	if reply.Certificate != "" {
		dir := filepath.Join(m.dir, "identity")
		if err := m.write(dir, "ca.crt", []byte(reply.CACertificate)); err != nil {
			return err
		}
		if err := m.write(dir, "tls.crt", []byte(reply.Certificate)); err != nil {
			return err
		}
		m.renewAt = time.Now().Add(12 * time.Hour)
	}
	for i, ref := range refs {
		values, previous := reply.Secrets[ref.Ref], m.previous[ref.Ref]
		if reflect.DeepEqual(values, previous) {
			continue
		}
		dir := filepath.Join(m.dir, strconv.Itoa(i))
		for key, value := range values {
			if err := m.write(dir, key, value); err != nil {
				return err
			}
		}
		for key := range previous {
			if _, ok := values[key]; !ok {
				if err := os.Remove(filepath.Join(dir, key)); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
	}
	m.previous = reply.Secrets
	return nil
}

func (m *instanceMaterial) mkdir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	return os.Chown(dir, m.uid, m.gid)
}

func (m *instanceMaterial) write(dir, key string, value []byte) error {
	if key == "" || key == "." || key == ".." || strings.ContainsAny(key, "/\\") {
		return errors.New("invalid material filename")
	}
	f, err := os.CreateTemp(dir, ".material-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(value)
	if err == nil {
		err = f.Chown(m.uid, m.gid)
	}
	if err == nil {
		err = f.Chmod(0o400)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, key))
}

func cleanupMaterial(dir string) error {
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := unix.Unmount(dir, 0); err != nil && !errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("unmount instance material: %w", err)
	}
	return os.Remove(dir)
}
