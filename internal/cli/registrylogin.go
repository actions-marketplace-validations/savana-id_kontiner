package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/savana-id/kontiner/internal/image"
)

const registryLoginUsage = `Usage: kt worker registry-login HOST --username USER --password-stdin [--data-dir DIR]
       kt worker registry-logout HOST [--data-dir DIR]
       kt worker registry-list [--data-dir DIR]
Stores this worker's pull credentials in <data-dir>/registry-auth.json (0600).
The running agent uses them on its next pull. Workloads can also bring their
own credentials from a Box Secret (imagePullSecrets), which go first.`

// runRegistryLogin manages the worker's local pull credentials.
func runRegistryLogin(verb string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt worker "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, registryLoginUsage) }
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "worker data directory")
	username := fs.String("username", "", "registry user name")
	passwordStdin := fs.Bool("password-stdin", false, "read the password or token from stdin")
	var host string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		host, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || (verb == "registry-list") != (host == "") {
		fmt.Fprintln(stderr, registryLoginUsage)
		return 2
	}
	path := filepath.Join(*dataDir, registryAuthFile)
	kc, err := image.FileKeychain{Path: path}.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if kc == nil {
		kc = image.StaticKeychain{}
	}
	host = image.CanonicalHost(host)
	switch verb {
	case "registry-list":
		hosts := make([]string, 0, len(kc))
		for h := range kc {
			hosts = append(hosts, h)
		}
		slices.Sort(hosts)
		for _, h := range hosts {
			fmt.Fprintf(stdout, "%s\t%s\n", h, kc[h].Username)
		}
		return 0
	case "registry-logout":
		if _, ok := kc[host]; !ok {
			fmt.Fprintf(stderr, "no credentials for %s\n", host)
			return 1
		}
		delete(kc, host)
	case "registry-login":
		if !*passwordStdin {
			fmt.Fprintln(stderr, "--password-stdin is required: the password is never taken from the command line")
			return 2
		}
		if strings.ContainsAny(host, " \t") || host == "" {
			fmt.Fprintln(stderr, "invalid registry host")
			return 2
		}
		pass, err := readSecretLine(stdin)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		kc[host] = authn.AuthConfig{Username: *username, Password: pass}
	}
	if err := writeRegistryAuth(path, kc); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, host)
	return 0
}

func readSecretLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, 64<<10)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", errors.New("empty password on stdin")
	}
	return line, nil
}

func writeRegistryAuth(path string, kc image.StaticKeychain) error {
	type entry struct {
		Username      string `json:"username,omitempty"`
		Password      string `json:"password,omitempty"`
		IdentityToken string `json:"identitytoken,omitempty"`
		RegistryToken string `json:"registrytoken,omitempty"`
	}
	f := struct {
		Registries map[string]entry `json:"registries"`
	}{Registries: map[string]entry{}}
	for h, c := range kc {
		f.Registries[h] = entry{c.Username, c.Password, c.IdentityToken, c.RegistryToken}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'), 0o600)
}
