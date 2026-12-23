package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/manifest"
)

const runUsage = "Usage: kt run IMAGE BOX [--port PORT [--node-port PORT]] [-e NAME=VALUE]... [--replicas N] [--print] [-- ARG...]"

// runOptions describe the Box kt run creates.
type runOptions struct {
	Image, Box  string
	Args        []string
	Env         []manifest.EnvVar
	Replicas    int
	CPU, Memory string
	User        string
	Port        int // the application's port; 0 makes no Service
	NodePort    int // 0 lets the master choose
}

// runRun creates a Box with one workload from an image, without a manifest.
func runRun(args []string, stdout, stderr io.Writer) int {
	opts := runOptions{}
	fs := flag.NewFlagSet("kt run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, runUsage+`

Creates the Box BOX with one workload that runs IMAGE. Names without a
registry come from Docker Hub: nginx is docker.io/library/nginx:latest.
Arguments after -- replace the image's CMD.

BOX must not exist yet: change an existing Box with kt apply. --print writes the
manifest instead of applying it, to start one from.

`)
		fs.PrintDefaults()
	}
	fs.IntVar(&opts.Port, "port", 0, "port the application listens on (1024 or above); opens it on every worker as a NodePort")
	fs.IntVar(&opts.NodePort, "node-port", 0, "with --port: the port on the workers, 30000-32767 (default: chosen by the master)")
	fs.IntVar(&opts.Replicas, "replicas", 1, "number of instances")
	fs.StringVar(&opts.CPU, "cpu", "100m", "CPU request of each instance")
	fs.StringVar(&opts.Memory, "memory", "128Mi", "memory request of each instance")
	fs.StringVar(&opts.User, "user", "", "run as this user (name, uid, name:group, or uid:gid) instead of the image's USER")
	fs.Func("e", "environment variable, `NAME=VALUE`; repeatable (not for secrets: it is stored with the Box)", func(v string) error {
		name, value, ok := strings.Cut(v, "=")
		if !ok {
			return errors.New("must be NAME=VALUE")
		}
		opts.Env = append(opts.Env, manifest.EnvVar{Name: name, Value: value})
		return nil
	})
	printOnly := fs.Bool("print", false, "print the manifest instead of applying it")
	wait := fs.Bool("wait", true, "wait until the instances are ready")
	timeout := fs.Duration("timeout", 15*time.Minute, "stop waiting after this long (the rollout keeps going)")
	o := connFlags(fs)

	// Flags may come before, between, and after IMAGE and BOX.
	for i, a := range args {
		if a == "--" {
			args, opts.Args = args[:i], args[i+1:]
			break
		}
	}
	var names []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return deploy.ExitInvalid
		}
		if fs.NArg() == 0 {
			break
		}
		names, rest = append(names, fs.Arg(0)), fs.Args()[1:]
	}
	if len(names) != 2 {
		fmt.Fprintln(stderr, runUsage)
		return deploy.ExitInvalid
	}
	opts.Box = names[1]
	if !manifest.ValidName(opts.Box) {
		fmt.Fprintf(stderr, "invalid Box name %q: lowercase letters, digits and -, at most 63 characters\n%s\n", opts.Box, runUsage)
		return deploy.ExitInvalid
	}
	if opts.NodePort != 0 && opts.Port == 0 {
		fmt.Fprintln(stderr, "--node-port needs --port, the port the application listens on")
		return deploy.ExitInvalid
	}
	var err error
	if opts.Image, err = hubImage(names[0]); err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	raw, err := runManifest(opts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	if *printOnly {
		_, _ = stdout.Write(raw)
		return 0
	}

	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	// Applying over an existing Box would remove its other members.
	var ae *client.APIError
	switch err := c.JSON(ctx, "GET", "/api/v1/boxes/"+opts.Box, nil, nil); {
	case err == nil:
		fmt.Fprintf(stderr, "box %s already exists; kt run only creates new ones.\nChange it with kt apply (kt run ... --print writes a manifest), or remove it with: kt delete box %s\n", opts.Box, opts.Box)
		return deploy.ExitConflict
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
	default:
		return apiExit(err, stderr)
	}
	hdr := http.Header{"Content-Type": {"application/yaml"}, "Idempotency-Key": {newKey()}}
	res, err := submitApply(ctx, c, hdr, raw)
	if err != nil {
		return apiExit(err, stderr)
	}
	fmt.Fprintf(stdout, "box %s: running %s; operation %s %s\n", res.Box, opts.Image, res.OperationID, res.Phase)
	if *wait {
		if code := waitFor(ctx, c, res.Result, *timeout, "text", stdout, stderr); code != deploy.ExitSucceeded {
			fmt.Fprintf(stderr, "See why: kt describe box %s, and kt logs %s\n", opts.Box, opts.Box)
			return code
		}
		if opts.Port != 0 {
			port := nodePortOf(ctx, c, opts.Box, opts.Box, opts.NodePort)
			if port == 0 {
				fmt.Fprintf(stdout, "\nOpen on every worker; the port: kt get svc -b %s\n", opts.Box)
			} else {
				fmt.Fprintln(stdout, "\nOpen on every worker:")
				for _, a := range workerAddresses(ctx, c) {
					fmt.Fprintf(stdout, "  %s   (worker %s)\n", net.JoinHostPort(a.Address, strconv.Itoa(port)), a.Name)
				}
			}
		}
	}
	fmt.Fprintf(stdout, "\nLogs: kt logs %s   Remove: kt delete box %s\n", opts.Box, opts.Box)
	return 0
}

// hubImage completes a short image name the way docker does: Docker Hub when
// it names no registry, library/ for official images, and the tag latest.
func hubImage(name string) (string, error) {
	ref, err := image.ParseReference(name)
	if err != nil {
		return "", err
	}
	if ref.Domain == "" {
		ref.Domain = "docker.io"
	}
	if ref.Domain == "docker.io" && !strings.Contains(ref.Repository, "/") {
		ref.Repository = "library/" + ref.Repository
	}
	return ref.String(), nil
}

// runManifest is the Box manifest for o: a workload named like the Box, and
// with a port a NodePort Service of the same name. The replica count is
// fixed, as asked for; a manifest can turn on autoscaling.
func runManifest(o runOptions) ([]byte, error) {
	type meta struct {
		Name string `yaml:"name"`
	}
	type doc struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   meta   `yaml:"metadata"`
		Spec       any    `yaml:"spec"`
	}
	// Not manifest.WorkloadSpec: it would print its empty fields too.
	type workload struct {
		Image     string            `yaml:"image"`
		Args      []string          `yaml:"args,omitempty"`
		User      string            `yaml:"user,omitempty"`
		Env       []manifest.EnvVar `yaml:"env,omitempty"`
		Replicas  int               `yaml:"replicas"`
		Resources struct {
			Requests struct {
				CPU    string `yaml:"cpu"`
				Memory string `yaml:"memory"`
			} `yaml:"requests"`
		} `yaml:"resources"`
		Scaling struct {
			Mode string `yaml:"mode"`
		} `yaml:"scaling"`
	}
	w := workload{Image: o.Image, Args: o.Args, User: o.User, Env: o.Env, Replicas: o.Replicas}
	w.Resources.Requests.CPU, w.Resources.Requests.Memory = o.CPU, o.Memory
	w.Scaling.Mode = "manual"

	members := []manifest.Member{{Kind: "Workload", Name: o.Box}}
	docs := []doc{{Kind: "Box"}, {Kind: "Workload", Spec: w}}
	if o.Port != 0 {
		members = append(members, manifest.Member{Kind: "Service", Name: o.Box})
		docs = append(docs, doc{Kind: "Service", Spec: manifest.ServiceSpec{Workload: o.Box, Protocol: "tcp",
			Port: o.Port, TargetPort: o.Port, Type: manifest.ServiceTypeNodePort, NodePort: o.NodePort}})
	}
	docs[0].Spec = manifest.BoxSpec{Members: members}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	for _, d := range docs {
		d.APIVersion, d.Metadata.Name = manifest.APIVersion, o.Box
		if err := enc.Encode(d); err != nil {
			return nil, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	if _, err := manifest.Parse(bytes.NewReader(out.Bytes())); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
