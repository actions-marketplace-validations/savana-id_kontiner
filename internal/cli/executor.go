package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/executor"
	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/internal/runtime"
	"github.com/savana-id/kontiner/internal/volume"
	"github.com/savana-id/kontiner/internal/worker"
	"golang.org/x/sys/unix"
)

// Default user namespace for workloads: container IDs 0..65535 map to host
// 100000..165535 on every worker, so volumes keep their owners across moves.
const (
	defaultUserNSBase uint32 = 100000
	defaultUserNSSize uint32 = 65536
)

// registryAuthFile holds the worker's pull credentials (never the CI push
// credentials): {"registries": {"host[:port]": {"username": "...", "password": "..."}}}.
const registryAuthFile = "registry-auth.json"

// registryCAFile is an optional PEM bundle trusted for the registry in
// addition to the system roots (e.g. the cluster CA).
const registryCAFile = "registry-ca.pem"

type executorOptions struct {
	DataDir       string
	Node          string
	UserNS        bool
	AllowNonBtrfs bool
	Log           io.Writer
	Material      *agent.Master
	// Net gives workload instances internal IPs (bootstrap containers
	// keep only loopback).
	Net *podnet.Network
}

// Bootstrap containers (the registry) run in their own executor: separate
// instance directory, runc state, and cgroup parent, so the master's
// assignments never see or stop them. Their Box manifests live in
// <data-dir>/bootstrap and run in standalone and connected mode alike.
const (
	bootstrapDir          = "bootstrap"
	bootstrapCgroupParent = "/kontiner-bootstrap"
)

// executors are the worker's workload and bootstrap executors.
type executors struct {
	Work, Bootstrap *executor.Executor
	// Import adds images to the cache both use.
	Import image.Importer
	// Volumes and Snap back move cleanup in connected mode.
	Volumes *volume.Store
	Snap    volume.Snapshotter
}

// newExecutor builds the workload executor (see newExecutors).
func newExecutor(ctx context.Context, o executorOptions) (*executor.Executor, error) {
	ex, err := newExecutors(ctx, o)
	if err != nil {
		return nil, err
	}
	return ex.Work, nil
}

// imageStore returns the image cache for this worker's ID mapping, and
// the shift applied to image files.
func imageStore(l worker.Layout, userNS bool) (image.Cache, *image.IDShift) {
	if !userNS {
		return image.NewCache(filepath.Join(l.Images, "plain")), nil
	}
	return image.NewCache(filepath.Join(l.Images, fmt.Sprintf("userns-%d-%d", defaultUserNSBase, defaultUserNSSize))),
		&image.IDShift{UID: defaultUserNSBase, GID: defaultUserNSBase, Size: defaultUserNSSize}
}

// newExecutors builds the runc executors for this worker and cleans up
// after a previous agent run.
func newExecutors(ctx context.Context, o executorOptions) (*executors, error) {
	l := worker.NewLayout(o.DataDir)
	if err := l.Ensure(); err != nil {
		return nil, err
	}
	bootDir := filepath.Join(o.DataDir, bootstrapDir)
	bootInstances := filepath.Join(bootDir, "instances")
	if err := os.MkdirAll(bootInstances, 0o700); err != nil {
		return nil, err
	}
	var idmap *runtime.IDMap
	cache, shift := imageStore(l, o.UserNS)
	if o.UserNS {
		// The namespace's root (an unprivileged host UID) must reach
		// instance rootfs and volumes below the data dir: search only.
		for _, d := range []string{o.DataDir, l.Instances, l.Volumes, bootDir, bootInstances} {
			if err := os.Chmod(d, 0o711); err != nil {
				return nil, err
			}
		}
		idmap = &runtime.IDMap{HostUID: defaultUserNSBase, HostGID: defaultUserNSBase, Size: defaultUserNSSize}
	}
	kc, err := loadRegistryAuth(filepath.Join(o.DataDir, registryAuthFile))
	if err != nil {
		return nil, err
	}
	tr, err := registryTransport(filepath.Join(o.DataDir, registryCAFile))
	if err != nil {
		return nil, err
	}
	reg := image.Registry{Keychain: kc, Transport: tr, Shift: shift}

	var sv volume.Subvolumer = volume.BtrfsSubvolumer{}
	if !onBtrfs(l.Volumes) {
		if !o.AllowNonBtrfs {
			return nil, fmt.Errorf("%s is not on btrfs", l.Volumes)
		}
		sv = volume.DirSubvolumer{}
		fmt.Fprintf(o.Log, "worker: volumes in %s are plain directories (--allow-non-btrfs): no snapshots or moves\n", l.Volumes)
	}
	vols := volume.NewStore(l.Volumes, sv)

	cfg := executor.Config{
		Dir:      l.Instances,
		Runtime:  runtime.Runc{Root: filepath.Join(o.DataDir, "runc")},
		Puller:   image.Puller{Resolver: reg, Fetcher: reg, Cache: cache},
		RootFS:   image.RootFS{Cache: cache, Snapshotter: image.CopySnapshotter{}},
		Platform: image.CurrentPlatform(),
		Volumes:  &vols,
		Node:     o.Node,
		UserNS:   idmap,
		Log:      o.Log,
	}
	if o.Material != nil {
		cfg.Material = o.Material
	}
	if o.Net != nil {
		cfg.Net = o.Net
	}
	boot := cfg
	boot.Net = nil
	boot.Material = nil
	boot.Dir = bootInstances
	boot.Runtime = runtime.Runc{Root: filepath.Join(bootDir, "runc")}
	boot.CgroupParent = bootstrapCgroupParent
	var snap volume.Snapshotter = volume.DirSnapshotter{}
	if bs, ok := sv.(volume.BtrfsSubvolumer); ok {
		snap = volume.BtrfsSnapshotter{BtrfsSubvolumer: bs}
	}
	ex := &executors{Work: executor.New(cfg), Bootstrap: executor.New(boot), Import: image.Importer{Cache: cache, Shift: shift},
		Volumes: &vols, Snap: snap}
	for _, e := range []*executor.Executor{ex.Work, ex.Bootstrap} {
		if err := e.Recover(ctx); err != nil {
			// Reported per instance as well; the agent keeps going so the
			// master learns about them.
			fmt.Fprintf(o.Log, "worker: cleanup after restart incomplete: %v\n", err)
		}
	}
	return ex, nil
}

func loadRegistryAuth(path string) (authn.Keychain, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // anonymous pulls
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds credentials and must not be readable by group or others (chmod 600)", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f struct {
		Registries map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"registries"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	kc := image.StaticKeychain{}
	for host, c := range f.Registries {
		kc[host] = authn.AuthConfig{Username: c.Username, Password: c.Password}
	}
	return kc, nil
}

func registryTransport(caPath string) (http.RoundTripper, error) {
	b, err := os.ReadFile(caPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // system roots
	}
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("%s holds no PEM certificate", caPath)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	return tr, nil
}

func onBtrfs(path string) bool {
	var st unix.Statfs_t
	return unix.Statfs(path, &st) == nil && st.Type == unix.BTRFS_SUPER_MAGIC
}
