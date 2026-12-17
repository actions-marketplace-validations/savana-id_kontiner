package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/sdk"
)

func runSecret(args []string, stdout, stderr io.Writer) int {
	const usage = "Usage: kt secret set BOX NAME --from-file KEY=PATH | --from-literal KEY=VALUE\n       kt secret delete BOX NAME\nSetting a Secret rolls out the workloads of the Box that use it."
	if len(args) < 3 || (args[0] != "set" && args[0] != "delete") || !manifest.ValidName(args[1]) || !manifest.ValidName(args[2]) {
		fmt.Fprintln(stderr, usage)
		return deploy.ExitInvalid
	}
	action, box, name := args[0], args[1], args[2]
	fs := flag.NewFlagSet("kt secret "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var files, literals stringList
	if action == "set" {
		fs.Var(&files, "from-file", "key=path (repeatable)")
		fs.Var(&literals, "from-literal", "key=value (repeatable)")
	}
	o := connFlags(fs)
	if err := fs.Parse(args[3:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return deploy.ExitInvalid
	}
	method := http.MethodDelete
	var data any
	if action == "set" {
		method = http.MethodPut
		values := map[string][]byte{}
		for _, pair := range files {
			key, path, ok := strings.Cut(pair, "=")
			if _, existing := values[key]; !ok || key == "" || existing {
				fmt.Fprintln(stderr, "invalid or duplicate Secret key")
				return deploy.ExitInvalid
			}
			value, err := readPluginFile(path)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return deploy.ExitInvalid
			}
			values[key] = value
		}
		for _, pair := range literals {
			key, value, ok := strings.Cut(pair, "=")
			if _, existing := values[key]; !ok || key == "" || existing {
				fmt.Fprintln(stderr, "invalid or duplicate Secret key")
				return deploy.ExitInvalid
			}
			values[key] = []byte(value)
		}
		if len(values) == 0 {
			fmt.Fprintln(stderr, usage)
			return deploy.ExitInvalid
		}
		data = sdk.SecretUpdate{Values: values}
	}
	c, code := connect(o, stderr)
	if code != 0 {
		return code
	}
	var reply configReply // the same rollout fields
	if err := c.JSON(context.Background(), method, "/api/v1/boxes/"+url.PathEscape(box)+"/secrets/"+url.PathEscape(name), data, &reply); err != nil {
		return apiExit(err, stderr)
	}
	fmt.Fprintln(stdout, box+"/"+name)
	switch {
	case reply.Warning != "":
		fmt.Fprintln(stderr, "warning:", reply.Warning)
	case reply.Rollout != nil:
		fmt.Fprintf(stdout, "box %s: rolling out %s as revision %d; operation %s %s\n", box,
			strings.Join(reply.Workloads, ", "), reply.Rollout.Revision, reply.Rollout.OperationID, reply.Rollout.Phase)
	}
	return 0
}
