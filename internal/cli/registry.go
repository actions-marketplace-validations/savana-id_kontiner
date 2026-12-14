package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/registryauth"
	"github.com/savana-id/kontiner/internal/standalone"
	"github.com/savana-id/kontiner/internal/worker"
)

// The private registry (KON-1.3) is a bootstrap container: CNCF
// Distribution in its own network namespace, reachable only through the
// agent's HTTPS front, which checks push/pull credentials.
const (
	registryBox       = "kontiner-registry"
	registryWorkload  = "registry"
	registryVolume    = "kontiner-registry-data"
	registryPort      = 5000
	registryFrontFile = "front.json"
	registryUsersFile = "users.json"
)

func registryDir(dataDir string) string { return filepath.Join(dataDir, "registry") }

// registryManifest is the bootstrap Box running the registry image (pinned
// by digest, so it starts from the local cache).
func registryManifest(img string) string {
	return `# Written by kontiner registry init. The agent runs it from the local image
# cache without a master; the registry is reachable only through the agent's
# authenticated HTTPS front (` + filepath.Join("<data-dir>", "registry", registryFrontFile) + `).
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: ` + registryBox + `}
spec:
  members:
    - {kind: Workload, name: ` + registryWorkload + `}
    - {kind: Volume, name: ` + registryVolume + `}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: ` + registryWorkload + `}
spec:
  image: ` + img + `
  replicas: 1
  resources: {requests: {cpu: 250m, memory: 256Mi}}
  volumes: [{name: ` + registryVolume + `, mountPath: /var/lib/registry}]
  readiness: {path: /v2/, port: ` + fmt.Sprint(registryPort) + `}
`
}

// runBootstrap runs the bootstrap Box manifests and, when configured, the
// registry front, until ctx ends.
func runBootstrap(ctx context.Context, dataDir, node string, ex *executors, log io.Writer) error {
	c := &standalone.Controller{Dir: filepath.Join(dataDir, bootstrapDir), Exec: ex.Bootstrap, Node: node, Log: log, Name: "bootstrap"}
	errc := make(chan error, 2)
	go func() { errc <- c.Run(ctx) }()
	front, ok, err := registryauth.LoadFront(filepath.Join(registryDir(dataDir), registryFrontFile))
	if err != nil {
		return err
	}
	if ok {
		p := &registryauth.Proxy{
			Store:     registryauth.Store{Path: filepath.Join(registryDir(dataDir), registryUsersFile)},
			Upstream:  &url.URL{Scheme: "http", Host: "registry.bootstrap"},
			Transport: bootstrapTransport(ex, front),
			Log:       log,
		}
		go func() { errc <- registryauth.Serve(ctx, front, p) }()
	}
	return <-errc
}

// bootstrapTransport reaches the front's workload: a ready instance of it,
// dialed inside its network namespace.
func bootstrapTransport(ex *executors, f registryauth.Front) http.RoundTripper {
	prefix := f.Box + "-" + f.Workload + "-"
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var ids []string
			for _, st := range ex.Bootstrap.Instances() {
				if strings.HasPrefix(st.InstanceID, prefix) && st.Ready {
					ids = append(ids, st.InstanceID)
				}
			}
			if len(ids) == 0 {
				return nil, fmt.Errorf("%s/%s has no ready instance", f.Box, f.Workload)
			}
			sort.Strings(ids)
			return ex.Bootstrap.Dial(ctx, ids[0], f.Port)
		},
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
	}
}

func runRegistry(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: kontiner registry <init|user add|user rotate|user remove|user list>")
		return 2
	}
	switch args[0] {
	case "init":
		return runRegistryInit(args[1:], stdout, stderr)
	case "user":
		return runRegistryUser(args[1:], stdout, stderr)
	}
	fmt.Fprintf(stderr, "Unknown registry command: %q\n", args[0])
	return 2
}

func runRegistryInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kontiner registry init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "worker data directory")
	img := fs.String("image", "", "registry image pinned by digest (REPO@sha256:...), imported with kontiner image import")
	listen := fs.String("listen", ":5000", "address of the HTTPS front")
	cert := fs.String("cert", "", "TLS certificate (PEM) for the front, valid for the registry's host name")
	key := fs.String("key", "", "TLS private key (PEM)")
	userNS := fs.Bool("userns", true, "the worker runs workloads in a user namespace (selects the image cache)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if err := registryInit(*dataDir, *img, *listen, *cert, *key, *userNS, stdout); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func registryInit(dataDir, img, listen, cert, key string, userNS bool, stdout io.Writer) error {
	ref, err := image.ParseReference(img)
	if err != nil {
		return fmt.Errorf("--image: %w", err)
	}
	if ref.Digest.IsZero() {
		return errors.New("--image must be pinned by digest (REPO@sha256:...) so the registry starts from the local cache")
	}
	if cert == "" || key == "" {
		return errors.New("--cert and --key are required: the front serves HTTPS only")
	}
	if cert, err = filepath.Abs(cert); err != nil {
		return err
	}
	if key, err = filepath.Abs(key); err != nil {
		return err
	}
	doc := registryManifest(img)
	if _, err := manifest.Parse(strings.NewReader(doc)); err != nil {
		return fmt.Errorf("registry manifest: %w", err)
	}
	f := registryauth.Front{Listen: listen, CertFile: cert, KeyFile: key, Box: registryBox, Workload: registryWorkload, Port: registryPort}
	if err := f.Validate(); err != nil {
		return err
	}
	front, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	for _, d := range []string{registryDir(dataDir), filepath.Join(dataDir, bootstrapDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := writeFileAtomic(filepath.Join(registryDir(dataDir), registryFrontFile), append(front, '\n'), 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dataDir, bootstrapDir, registryBox+".yaml"), []byte(doc), 0o600); err != nil {
		return err
	}
	cache, _ := imageStore(worker.NewLayout(dataDir), userNS)
	fmt.Fprintf(stdout, "registry configured: front https://%s, image %s\n", listen, img)
	if !cache.Has(ref.Digest) {
		fmt.Fprintf(stdout, "warning: %s is not in the local image cache; import it (kontiner image import) or the worker must reach %s to start the registry\n", ref.Digest, ref.Domain)
	}
	fmt.Fprintln(stdout, "next: kontiner registry user add ci --role push; kontiner registry user add <worker> --role pull; restart the worker agent")
	return nil
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func runRegistryUser(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: kontiner registry user <add|rotate|remove|list> [NAME] [--role push|pull]")
		return 2
	}
	verb := args[0]
	fs := flag.NewFlagSet("kontiner registry user "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "worker data directory")
	role := fs.String("role", registryauth.RolePull, "push (CI: read and write) or pull (workers: read only)")
	rest := args[1:]
	var name string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	store := registryauth.Store{Path: filepath.Join(registryDir(*dataDir), registryUsersFile)}
	if verb != "list" && name == "" {
		fmt.Fprintf(stderr, "kontiner registry user %s: NAME is required\n", verb)
		return 2
	}
	var err error
	switch verb {
	case "add", "rotate":
		var secret string
		if verb == "add" {
			secret, err = store.Add(name, *role)
		} else {
			secret, err = store.Rotate(name, *role)
		}
		if err == nil {
			fmt.Fprintf(stderr, "registry user %s (%s). The secret is shown once; store it as the %s credential:\n", name, *role, map[string]string{registryauth.RolePush: "CI's push", registryauth.RolePull: "worker's pull"}[*role])
			fmt.Fprintln(stdout, secret)
		}
	case "remove":
		err = store.Remove(name)
		if err == nil {
			fmt.Fprintf(stdout, "removed %s\n", name)
		}
	case "list":
		var users [][2]string
		users, err = store.List()
		for _, u := range users {
			fmt.Fprintf(stdout, "%s\t%s\n", u[0], u[1])
		}
	default:
		fmt.Fprintf(stderr, "Unknown registry user command: %q\n", verb)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func runImage(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "import" {
		fmt.Fprintln(stderr, "Usage: kontiner image import [--data-dir DIR] PATH (OCI layout directory or docker save archive)")
		return 2
	}
	fs := flag.NewFlagSet("kontiner image import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "worker data directory")
	userNS := fs.Bool("userns", true, "the worker runs workloads in a user namespace (selects the image cache)")
	if err := fs.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "kontiner image import: exactly one PATH is required")
		return 2
	}
	l := worker.NewLayout(*dataDir)
	if err := l.Ensure(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	cache, shift := imageStore(l, *userNS)
	dig, err := image.Importer{Cache: cache, Shift: shift}.Import(fs.Arg(0), image.CurrentPlatform())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, dig)
	return 0
}
