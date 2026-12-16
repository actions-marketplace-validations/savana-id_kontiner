package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/sdk"
)

type pluginDescriptor struct {
	Name      string                 `json:"name"`
	Version   string                 `json:"version"`
	API       string                 `json:"apiVersion"`
	Image     string                 `json:"image"`
	Manifest  string                 `json:"manifest"`
	BoxPrefix string                 `json:"boxPrefix,omitempty"`
	Inputs    map[string]pluginInput `json:"inputs"`
	// Kinds, when set, makes the plugin cluster-wide: one installation (Box
	// BoxPrefix, or plugin-NAME) that owns these kinds in every Box. Its
	// manifest has apiAccess scope objects.
	Kinds []pluginKind `json:"kinds,omitempty"`
}

type pluginKind struct {
	Kind    string          `json:"kind"`
	Group   string          `json:"group"`
	Version string          `json:"version"`
	Schema  json.RawMessage `json:"schema,omitempty"`
}

// clusterWide reports whether the plugin owns kinds rather than serving one
// target Box.
func (d pluginDescriptor) clusterWide() bool { return len(d.Kinds) > 0 }

// clusterBox is the Box of a cluster-wide plugin.
func (d pluginDescriptor) clusterBox() string {
	if d.BoxPrefix != "" {
		return d.BoxPrefix
	}
	return "plugin-" + d.Name
}

type pluginInput struct {
	Default  string `json:"default,omitempty"`
	Required bool   `json:"required,omitempty"`
	File     bool   `json:"file,omitempty"`
	JSON     bool   `json:"json,omitempty"`
}

var pluginVersionRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$`)

func runSetupPlugin(name string, args []string, stdout, stderr io.Writer) int {
	if !manifest.ValidName(name) {
		fmt.Fprintln(stderr, "invalid plugin name")
		return deploy.ExitInvalid
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintf(stdout, "Usage: kt setup %s --box BOX [--descriptor FILE] [--version VERSION] [--api-url URL] [--legacy-name] [plugin flags]\n", name)
		return 0
	}
	path, version := flagValue(args, "descriptor"), flagValue(args, "version")
	if version != "" && !pluginVersionRE.MatchString(version) {
		fmt.Fprintln(stderr, "invalid plugin version")
		return deploy.ExitInvalid
	}
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return deploy.ExitInvalid
		}
		path = filepath.Join(dir, "kontiner", "plugins", name+".json")
		if version != "" {
			path = filepath.Join(dir, "kontiner", "plugins", name, version+".json")
		}
	}
	desc, err := loadPlugin(path, name, version)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	fs := flag.NewFlagSet("kt setup "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.String("descriptor", path, "trusted local release descriptor")
	fs.String("version", desc.Version, "plugin release version")
	box := fs.String("box", "", "target Box")
	legacyName := fs.Bool("legacy-name", false, "keep the identity of an already installed operator with a hashed Box name")
	apiURL := fs.String("api-url", "", "master HTTPS URL reachable by instances (defaults to context server)")
	timeout := fs.Duration("timeout", 15*time.Minute, "wait timeout")
	printOnly := fs.Bool("print", false, "print manifest")
	opts := connFlags(fs)
	values := map[string]*string{}
	for key, input := range desc.Inputs {
		if !manifest.ValidName(key) || fs.Lookup(key) != nil || input.JSON && !input.File {
			fmt.Fprintln(stderr, "invalid plugin input definition")
			return deploy.ExitInvalid
		}
		usage := "plugin option"
		if input.File {
			usage = "read plugin configuration from this file"
		}
		values[key] = fs.String(key, input.Default, usage)
	}
	if err = fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return deploy.ExitInvalid
	}
	switch {
	case fs.NArg() != 0 || *timeout <= 0:
		fmt.Fprintln(stderr, "setup takes no arguments and needs a positive timeout")
		return deploy.ExitInvalid
	case desc.clusterWide() && (*box != "" || *legacyName):
		fmt.Fprintf(stderr, "plugin %s is cluster-wide (it provides kinds for every Box): omit --box and --legacy-name\n", name)
		return deploy.ExitInvalid
	case !desc.clusterWide() && !manifest.ValidName(*box):
		fmt.Fprintln(stderr, "setup requires --box with a valid Box name")
		return deploy.ExitInvalid
	}
	if *apiURL == "" {
		resolved, err := opts.Resolve()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return deploy.ExitUnreachable
		}
		*apiURL = resolved.Server
	}
	u, err := url.Parse(*apiURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || loopback(*apiURL) {
		fmt.Fprintln(stderr, "--api-url must be an HTTPS master address reachable from instances")
		return deploy.ExitInvalid
	}
	inputs := map[string]any{}
	for key, input := range desc.Inputs {
		value := *values[key]
		if input.Required && value == "" {
			fmt.Fprintln(stderr, "missing --"+key)
			return deploy.ExitInvalid
		}
		var parsed any = value
		if input.File && value != "" {
			body, err := readPluginFile(value)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return deploy.ExitInvalid
			}
			parsed = string(body)
			if input.JSON && json.Unmarshal(body, &parsed) != nil {
				fmt.Fprintln(stderr, "invalid JSON input --"+key)
				return deploy.ExitInvalid
			}
		}
		inputs[key] = parsed
	}
	hash := sha256.Sum256([]byte(desc.Name + "\x00" + *box))
	legacy := "plugin-" + hex.EncodeToString(hash[:12])
	operatorBox := legacy
	friendly := desc.BoxPrefix + "-" + *box
	useFriendlyName := desc.BoxPrefix != "" && manifest.ValidName(friendly)
	if useFriendlyName && !*legacyName {
		operatorBox = friendly
	}
	if desc.clusterWide() {
		operatorBox, useFriendlyName = desc.clusterBox(), false
	}
	raw, bundle, err := renderPlugin(desc, filepath.Dir(path), operatorBox, *box, "https://"+u.Host, inputs)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	if *printOnly {
		_, _ = stdout.Write(raw)
		return 0
	}
	c, code := connect(opts, stderr)
	if code != 0 {
		return code
	}
	ctx := context.Background()
	var ae *client.APIError
	if useFriendlyName {
		err = c.JSON(ctx, http.MethodGet, "/api/v1/boxes/"+legacy, nil, nil)
		switch {
		case err == nil && !*legacyName:
			fmt.Fprintf(stderr, "operator Box %s already exists; use --legacy-name to update it, or remove it after provisioning identity box:%s\n", legacy, friendly)
			return deploy.ExitConflict
		case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
			if *legacyName {
				fmt.Fprintf(stderr, "operator Box %s does not exist; omit --legacy-name for a new installation\n", legacy)
				return deploy.ExitInvalid
			}
		case err != nil:
			return apiExit(err, stderr)
		}
	}
	// The kinds first: the Box may already list objects of them, and the
	// plugin starts watching as soon as it runs.
	for _, k := range desc.Kinds {
		req := map[string]any{"group": k.Group, "version": k.Version, "owner": bundle.Box, "schema": k.Schema}
		if err := c.JSON(ctx, http.MethodPut, "/api/v1/kinds/"+url.PathEscape(k.Kind), req, nil); err != nil {
			fmt.Fprintf(stderr, "register kind %s: ", k.Kind)
			return apiExit(err, stderr)
		}
		fmt.Fprintf(stdout, "kind %s (%s/%s) registered, owned by %s\n", k.Kind, k.Group, k.Version, bundle.Box)
	}
	h := http.Header{"Content-Type": {"application/yaml"}, "Idempotency-Key": {newKey()}}
	res, err := submitApply(ctx, c, h, raw)
	if errors.As(err, &ae) && ae.Status == http.StatusConflict {
		if active, ok := activePluginApply(ctx, c, bundle); ok {
			res.Result = active
			err = nil
		}
	}
	if err != nil {
		return apiExit(err, stderr)
	}
	fmt.Fprintf(stdout, "plugin %s %s, Box %s, identity box:%s, operation %s\n", name, desc.Version, bundle.Box, bundle.Box, res.OperationID)
	return waitFor(ctx, c, res.Result, *timeout, "text", stdout, stderr)
}

// A repeated installation can resume the existing apply if the desired Box
// is exactly the same. A different configuration must wait for that apply.
func activePluginApply(ctx context.Context, c *client.Client, b *manifest.Bundle) (deploy.Result, bool) {
	var result deploy.Result
	var current struct {
		Digest             string `json:"digest"`
		LastOperation      string `json:"lastOperation"`
		LastOperationPhase string `json:"lastOperationPhase"`
	}
	canonical, err := json.Marshal(b)
	if err != nil {
		return result, false
	}
	sum := sha256.Sum256(canonical)
	if err = c.JSON(ctx, http.MethodGet, "/api/v1/boxes/"+b.Box, nil, &current); err != nil || current.Digest != hex.EncodeToString(sum[:]) ||
		current.LastOperation == "" || (current.LastOperationPhase != "Pending" && current.LastOperationPhase != "Running" && current.LastOperationPhase != "Succeeded") {
		return result, false
	}
	err = c.JSON(ctx, http.MethodGet, "/api/v1/operations/"+url.PathEscape(current.LastOperation)+"/result", nil, &result)
	return result, err == nil
}

func flagValue(args []string, name string) string {
	for i, arg := range args {
		if arg == "--"+name && i+1 < len(args) {
			return args[i+1]
		}
		if value, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
			return value
		}
	}
	return ""
}

func readPluginFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, manifest.MaxBytes+1))
	if err == nil && len(body) > manifest.MaxBytes {
		return nil, errors.New("plugin file is too large")
	}
	return body, err
}

func loadPlugin(path, name, version string) (pluginDescriptor, error) {
	var d pluginDescriptor
	raw, err := readPluginFile(path)
	if err != nil {
		return d, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&d); err != nil {
		return d, fmt.Errorf("plugin descriptor: %w", err)
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return d, errors.New("trailing data in plugin descriptor")
	}
	ref, err := image.ParseReference(d.Image)
	if d.Name != name || d.API != sdk.APIVersion || !pluginVersionRE.MatchString(d.Version) || (version != "" && d.Version != version) ||
		err != nil || ref.Domain == "" || ref.Digest.IsZero() || filepath.Base(d.Manifest) != d.Manifest || d.Manifest == "" || d.Manifest == "." || d.Manifest == ".." {
		return d, errors.New("plugin descriptor needs a matching name, compatible API, release version, local manifest, and digest-pinned registry image")
	}
	if d.BoxPrefix != "" && (!strings.HasPrefix(d.BoxPrefix, "plugin-") || d.BoxPrefix == "plugin-" ||
		!manifest.ValidName(d.BoxPrefix) || !manifest.ValidName(d.BoxPrefix+"-a")) {
		return d, errors.New("plugin Box prefix must start with plugin- and leave room for a target name")
	}
	if d.clusterWide() && !manifest.ValidName(d.clusterBox()) {
		return d, errors.New("cluster-wide plugin Box name is too long: set a shorter boxPrefix")
	}
	seen := map[string]bool{}
	for _, k := range d.Kinds {
		if !manifest.ValidKind(k.Kind) || !manifest.ValidGroup(k.Group) || !manifest.ValidVersion(k.Version) || seen[k.Kind] {
			return d, fmt.Errorf("plugin kind %q: needs a unique kind (Uppercase, not built in), a group with a dot outside kontiner.io, and a version like v1", k.Kind)
		}
		seen[k.Kind] = true
	}
	return d, nil
}

func renderPlugin(d pluginDescriptor, dir, box, target, apiURL string, inputs map[string]any) ([]byte, *manifest.Bundle, error) {
	source, err := readPluginFile(filepath.Join(dir, d.Manifest))
	if err != nil {
		return nil, nil, err
	}
	t, err := template.New(d.Name).Option("missingkey=error").Funcs(template.FuncMap{
		"quote": strconv.Quote,
		"json":  func(v any) (string, error) { b, err := json.Marshal(v); return string(b), err },
	}).Parse(string(source))
	if err != nil {
		return nil, nil, err
	}
	data := struct {
		Box, Target, Image, APIURL string
		Inputs                     map[string]any
	}{box, target, d.Image, apiURL, inputs}
	var raw bytes.Buffer
	if err = t.Execute(&raw, data); err != nil {
		return nil, nil, err
	}
	b, err := manifest.Parse(bytes.NewReader(raw.Bytes()))
	if err != nil {
		return nil, nil, err
	}
	if b.Box != box || b.APIAccess == nil || len(b.Workloads) != 1 ||
		b.Workloads[0].Spec.Image != d.Image || b.Workloads[0].Spec.Replicas != 1 || len(b.CronJobs) != 0 {
		return nil, nil, errors.New("plugin manifest must run one replica of the declared image, with API access")
	}
	if d.clusterWide() {
		if b.APIAccess.Scope != manifest.ScopeObjects {
			return nil, nil, errors.New("a plugin that provides kinds needs apiAccess scope objects")
		}
	} else if b.APIAccess.Scope != manifest.ScopeSecretsWrite || len(b.APIAccess.Boxes) != 1 || b.APIAccess.Boxes[0] != target {
		return nil, nil, errors.New("plugin manifest must have access to the requested Box")
	}
	if sc, _ := b.Workloads[0].Spec.Autoscale(); sc.Mode == "horizontal" {
		return nil, nil, errors.New("a plugin runs one instance: set scaling: {mode: manual} in its workload")
	}
	return raw.Bytes(), b, nil
}
