package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/sdk"
)

const configUsage = `Usage: kt config set BOX NAME --from-file KEY=PATH | --from-literal KEY=VALUE [--wait [--timeout 15m]]
       kt config edit BOX NAME [--wait [--timeout 15m]]
       kt config get BOX NAME [--output yaml|json]
       kt config delete BOX NAME
List them with kt get configs [--box BOX]. Setting or editing a Config rolls
out every workload of the Box that uses it (spec.configs, spec.configEnvFrom).`

type configReply struct {
	Config    sdk.BoxConfigMetadata `json:"config"`
	Workloads []string              `json:"workloads"`
	Rollout   *applyResponse        `json:"rollout"`
	Warning   string                `json:"warning"`
}

func configPath(box, name string) string {
	return "/api/v1/boxes/" + url.PathEscape(box) + "/configs/" + url.PathEscape(name)
}

// runConfig handles kt config: Box Configs, plain-text values that can be
// read back and edited, unlike Secrets.
func runConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) < 3 || !manifest.ValidName(args[1]) || !manifest.ValidName(args[2]) {
		fmt.Fprintln(stderr, configUsage)
		return deploy.ExitInvalid
	}
	action, box, name := args[0], args[1], args[2]
	fs := flag.NewFlagSet("kt config "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var files, literals stringList
	var wait *bool
	var timeout *time.Duration
	output := new(string)
	switch action {
	case "set":
		fs.Var(&files, "from-file", "key=path (repeatable)")
		fs.Var(&literals, "from-literal", "key=value (repeatable)")
		fallthrough
	case "edit":
		wait = fs.Bool("wait", false, "wait until the workloads using the Config are rolled out")
		timeout = fs.Duration("timeout", 15*time.Minute, "with --wait: stop waiting after this long")
	case "get":
		fs.StringVar(output, "output", "yaml", "yaml or json")
		fs.StringVar(output, "o", "yaml", "yaml or json")
	case "delete":
	default:
		fmt.Fprintln(stderr, configUsage)
		return deploy.ExitInvalid
	}
	o := connFlags(fs)
	if err := fs.Parse(args[3:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, configUsage)
		return deploy.ExitInvalid
	}
	var data map[string]string
	var edit *configEdit
	if action == "set" {
		var ok bool
		if data, ok = configValues(files, literals, stderr); !ok {
			return deploy.ExitInvalid
		}
	}
	if action == "get" && *output != "yaml" && *output != "yml" && *output != "json" {
		fmt.Fprintln(stderr, "--output must be yaml or json")
		return deploy.ExitInvalid
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	ctx := context.Background()
	switch action {
	case "get":
		var cfg sdk.BoxConfig
		if err := c.JSON(ctx, http.MethodGet, configPath(box, name), nil, &cfg); err != nil {
			return apiExit(err, stderr)
		}
		if *output == "json" {
			printJSON(stdout, cfg.Data)
		} else {
			raw, _ := yaml.Marshal(cfg.Data)
			stdout.Write(raw)
		}
		return 0
	case "delete":
		if err := c.JSON(ctx, http.MethodDelete, configPath(box, name), nil, nil); err != nil {
			return apiExit(err, stderr)
		}
		fmt.Fprintf(stdout, "config %s/%s deleted\n", box, name)
		return 0
	case "edit":
		var ok bool
		if edit, ok = editConfig(ctx, c, box, name, stderr); !ok {
			return deploy.ExitInvalid
		}
		if edit == nil {
			fmt.Fprintln(stdout, "no changes")
			return 0
		}
		data = edit.data
	}
	update := sdk.BoxConfigUpdate{Data: data}
	if edit != nil {
		update.IfVersion = &edit.version
	}
	var reply configReply
	if err := c.JSON(ctx, http.MethodPut, configPath(box, name), update, &reply); err != nil {
		if edit != nil {
			return edit.failed(err, box, name, stderr)
		}
		return apiExit(err, stderr)
	}
	if edit != nil {
		os.RemoveAll(filepath.Dir(edit.file))
	}
	fmt.Fprintf(stdout, "config %s/%s saved (%d keys)\n", box, name, len(reply.Config.Keys))
	switch {
	case reply.Warning != "":
		fmt.Fprintln(stderr, "warning:", reply.Warning)
	case reply.Rollout != nil:
		fmt.Fprintf(stdout, "box %s: rolling out %s as revision %d; operation %s %s\n", box,
			strings.Join(reply.Workloads, ", "), reply.Rollout.Revision, reply.Rollout.OperationID, reply.Rollout.Phase)
		if *wait {
			return waitFor(ctx, c, reply.Rollout.Result, *timeout, "text", stdout, stderr)
		}
	case len(reply.Workloads) > 0:
		fmt.Fprintf(stdout, "workloads %s already run these contents\n", strings.Join(reply.Workloads, ", "))
	default:
		fmt.Fprintln(stdout, "no workload uses it yet: reference it in spec.configs or spec.configEnvFrom")
	}
	return 0
}

// configValues reads --from-file and --from-literal pairs.
func configValues(files, literals stringList, stderr io.Writer) (map[string]string, bool) {
	values := map[string]string{}
	add := func(pair string, read func(string) (string, error)) bool {
		key, v, ok := strings.Cut(pair, "=")
		if _, dup := values[key]; !ok || key == "" || dup {
			fmt.Fprintf(stderr, "invalid or duplicate Config key in %q\n", pair)
			return false
		}
		val, err := read(v)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return false
		}
		values[key] = val
		return true
	}
	for _, pair := range files {
		if !add(pair, func(path string) (string, error) {
			b, err := readPluginFile(path)
			if err == nil && !utf8.Valid(b) {
				err = fmt.Errorf("%s: a Config holds text; use a Secret for binary data", path)
			}
			return string(b), err
		}) {
			return nil, false
		}
	}
	for _, pair := range literals {
		if !add(pair, func(v string) (string, error) { return v, nil }) {
			return nil, false
		}
	}
	if len(values) == 0 {
		fmt.Fprintln(stderr, configUsage)
		return nil, false
	}
	return values, true
}

const editHeader = `# Config %s of box %s. Each key is a file under a workload's
# spec.configs mountPath, or an environment variable (spec.configEnvFrom).
# Save and quit to apply: the workloads using it are rolled out.
# Leave it unchanged, or delete every key, to cancel.
`

// configEdit is a Config as the user edited it. Its file, alone in its
// directory, stays until the edit is saved.
type configEdit struct {
	data    map[string]string
	version string // what the user started from; "" is no Config
	file    string
}

// failed explains why the edit was not saved, and where it still is.
func (e *configEdit) failed(err error, box, name string, stderr io.Writer) int {
	code := deploy.ExitConflict
	var ae *client.APIError
	switch {
	case errors.As(err, &ae) && ae.Status == http.StatusPreconditionFailed:
		fmt.Fprintf(stderr, "config %s/%s was changed or deleted by someone else while you edited it; nothing was saved\n", box, name)
	case errors.As(err, &ae) && ae.Status == http.StatusBadRequest && strings.Contains(ae.Message, `unknown field "ifVersion"`):
		code = deploy.ExitFailed
		fmt.Fprintln(stderr, oldConfigMaster)
	default:
		code = apiExit(err, stderr)
	}
	fmt.Fprintf(stderr, "your edit is in %s\nto see the difference: kt config get %s %s | diff - %s\n", e.file, box, name, e.file)
	return code
}

const oldConfigMaster = "this master cannot tell whether someone else changes the Config while you edit it, so nothing was saved; upgrade the master, or use kt config set, which replaces the whole Config"

// editConfig opens the Config (or a new one) in $KT_EDITOR, $EDITOR, or vi,
// and returns the edit; nil when nothing changed.
func editConfig(ctx context.Context, c *client.Client, box, name string, stderr io.Writer) (edit *configEdit, ok bool) {
	var cur sdk.BoxConfig
	err := c.JSON(ctx, http.MethodGet, configPath(box, name), nil, &cur)
	var ae *client.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		cur.Data = nil
	} else if err != nil {
		apiExit(err, stderr)
		return nil, false
	} else if cur.Version == "" {
		fmt.Fprintln(stderr, oldConfigMaster)
		return nil, false
	}
	body := fmt.Sprintf(editHeader, name, box)
	if len(cur.Data) == 0 {
		body += "# example.conf: |\n#   key = value\n"
	} else {
		raw, _ := yaml.Marshal(cur.Data)
		body += string(raw)
	}
	dir, err := os.MkdirTemp("", "kt-config-")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return nil, false
	}
	defer func() {
		if edit == nil {
			os.RemoveAll(dir)
		}
	}()
	file := filepath.Join(dir, box+"-"+name+".yaml")
	for {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			fmt.Fprintln(stderr, err)
			return nil, false
		}
		if err := runEditor(file); err != nil {
			fmt.Fprintln(stderr, "editor:", err)
			return nil, false
		}
		edited, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return nil, false
		}
		if bytes.Equal(edited, []byte(body)) {
			return nil, true
		}
		var data map[string]string
		if err = yaml.Unmarshal(edited, &data); err == nil && len(data) == 0 {
			return nil, true
		}
		if err == nil {
			if maps.Equal(data, cur.Data) {
				return nil, true
			}
			return &configEdit{data: data, version: cur.Version, file: file}, true
		}
		// Reopen with the error on top, like kubectl edit.
		body = "# ERROR: " + strings.ReplaceAll(err.Error(), "\n", "\n# ") + "\n" + stripErrors(string(edited))
	}
}

func stripErrors(s string) string {
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], "# ERROR: ") {
		i++
		for i < len(lines) && strings.HasPrefix(lines[i], "# ") && !strings.HasPrefix(lines[i], "# Config ") {
			i++
		}
	}
	return strings.Join(lines[i:], "\n")
}

func runEditor(file string) error {
	editor := os.Getenv("KT_EDITOR")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	// Through the shell, so EDITOR may carry arguments ("code --wait").
	cmd := exec.Command("sh", "-c", editor+` "$1"`, "sh", file)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
