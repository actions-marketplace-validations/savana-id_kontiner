package cli

import (
	"bytes"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"text/template"

	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
)

//go:embed boxtemplates/gitea-postgres.yaml.tmpl
var giteaPostgresTemplate string

var boxTemplate = template.Must(template.New("box").Parse(giteaPostgresTemplate))

// boxInitParams fills the sample Box template.
type boxInitParams struct {
	Name, App, DB, Secret string
	File, Host, RootURL   string
	NodePort              int
}

func runBox(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "init" {
		fmt.Fprintln(stderr, "Usage: kt box init [NAME] [-f FILE] [--host HOST] [--node-port PORT] [--force]")
		return deploy.ExitInvalid
	}
	return runBoxInit(args[1:], stdout, stderr)
}

// runBoxInit writes a ready-to-apply sample Box: a web app with a web UI
// (Gitea) and the database it depends on (PostgreSQL), both from Docker Hub.
func runBoxInit(args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("kt box init", flag.ContinueOnError)
	set.SetOutput(stderr)
	file := set.String("f", "box.yaml", `file to write ("-" for stdout)`)
	host := set.String("host", "", "also route this public host to the app through an Ingress (TLS from kv/ingress/NAME)")
	nodePort := set.Int("node-port", 30300, "port that opens the web UI on every worker (30000-32767)")
	force := set.Bool("force", false, "overwrite FILE if it exists")
	set.Usage = func() {
		fmt.Fprintln(stderr, "Usage: kt box init [NAME] [-f FILE] [--host HOST] [--node-port PORT] [--force]\n\nWrite a sample Box: Gitea (web UI) with its PostgreSQL database. NAME defaults to gitea.")
		set.PrintDefaults()
	}
	// Accept NAME before or after the flags.
	name, named := "gitea", false
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		name, args, named = args[0], args[1:], true
	}
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return deploy.ExitInvalid
	}
	if set.NArg() == 1 && !named {
		name = set.Arg(0)
	} else if set.NArg() != 0 {
		set.Usage()
		return deploy.ExitInvalid
	}
	// The longest derived name is NAME-db-data; keep it a valid name.
	if !manifest.ValidName(name) || len(name) > 55 {
		fmt.Fprintf(stderr, "invalid Box name %q: lowercase letters, digits and -, at most 55 characters\n", name)
		return deploy.ExitInvalid
	}
	if *nodePort < 30000 || *nodePort > 32767 {
		fmt.Fprintln(stderr, "--node-port must be between 30000 and 32767")
		return deploy.ExitInvalid
	}

	p := boxInitParams{Name: name, App: name, DB: name + "-db", Secret: "credentials",
		File: *file, Host: *host, NodePort: *nodePort, RootURL: fmt.Sprintf("http://localhost:%d/", *nodePort)}
	if *file == "-" {
		p.File = "box.yaml"
	}
	if *host != "" {
		p.RootURL = "https://" + *host + "/"
	}
	var buf bytes.Buffer
	if err := boxTemplate.Execute(&buf, p); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	// Never hand out a manifest that apply would reject.
	if _, err := manifest.Parse(bytes.NewReader(buf.Bytes())); err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}

	if *file == "-" {
		_, _ = stdout.Write(buf.Bytes())
		return 0
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if *force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(*file, flags, 0o644)
	if errors.Is(err, fs.ErrExist) {
		fmt.Fprintf(stderr, "%s already exists (use --force to overwrite)\n", *file)
		return 1
	}
	if err == nil {
		_, err = f.Write(buf.Bytes())
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, `wrote %s: Box %s with Gitea (web UI) and PostgreSQL

Next:
  kt secret set %s %s \
    --from-literal db_password=$(openssl rand -hex 24) \
    --from-literal secret_key=$(openssl rand -hex 32)
  kt apply -f %s --wait
  open http://WORKER_IP:%d/ and register: the first account becomes admin
`, *file, name, name, p.Secret, *file, *nodePort)
	return 0
}
