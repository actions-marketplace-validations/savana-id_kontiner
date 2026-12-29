package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/monitoring"
	"github.com/savana-id/kontiner/internal/portal"
	"github.com/savana-id/kontiner/internal/traefik"
)

// showsSecrets reports whether out is a terminal, where the first password may
// be shown; anything else, such as a CI log, may be kept. Tests replace it.
var showsSecrets = func(out io.Writer) bool {
	f, ok := out.(*os.File)
	return ok && isTerminal(f)
}

func runSetupPortal(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt setup portal", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: kt setup portal --host HOST --allow-from RANGE [--allow-from RANGE]...
                       [--tls-ref SECRET] [--master-url https://HOST:PORT] [--print]

Installs or upgrades Kontiner Portal, the web interface, as the system Box
"portal", served at https://HOST/ through Traefik (kt setup traefik first).
Only clients in the --allow-from ranges may use it.

The first install needs --host and --allow-from. Safe to re-run: the settings,
the portal's users, and its certificate are kept, and an unchanged Box restarts
nothing. The --allow-from flags of a run replace all earlier ones. A re-run also
upgrades the portal to the version of this kt, and replaces a certificate that
expires within 60 days.

The portal acts on the cluster as the operator "portal"; its key stays in the
Box's Secret "identity". Resource history needs access to Prometheus, which this
command never gives: see kt setup monitoring --share-prometheus.

`)
		fs.PrintDefaults()
	}
	host := fs.String("host", "", "host name of the portal (default: keep the current one)")
	var allow []string
	fs.Func("allow-from", "`RANGE` of client addresses that may use the portal, such as 10.0.0.0/8; repeatable (default: keep the current ones)", func(v string) error {
		p, err := portal.ParseRange(v)
		if err == nil && !slices.Contains(allow, p) {
			allow = append(allow, p)
		}
		return err
	})
	tlsRef := fs.String("tls-ref", "", "Secret in the Box portal with tls.crt and tls.key for the host; a self-signed one is generated while it is missing (default: keep the current one, or "+portal.DefaultTLSRef+")")
	masterURL := fs.String("master-url", "", "API address instances can reach (default: keep the current one, or the context's server unless it is loopback)")
	volume := fs.String("volume", "", "volume with the portal's users and activity log, for example a restored one (default: keep the current one, or "+portal.DefaultVolume+")")
	image := fs.String("image", "", "another portal image, for example from your own registry (default: "+portal.Image+":"+portal.Version+")")
	timeout := fs.Duration("timeout", 15*time.Minute, "stop waiting after this long (the rollout keeps going)")
	printOnly := fs.Bool("print", false, "print the generated manifest and change nothing")
	o := connFlags(fs)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return deploy.ExitInvalid
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return deploy.ExitInvalid
	}
	r, err := o.Resolve()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitUnreachable
	}
	c, err := client.New(r)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitUnreachable
	}
	ctx := context.Background()

	current, err := boxBundle(ctx, c, portal.Box)
	if err != nil {
		return apiExit(err, stderr)
	}
	var opts portal.Options
	if current != nil {
		if opts, err = portal.Installed(*current); err != nil {
			fmt.Fprintln(stderr, err)
			return deploy.ExitInvalid
		}
	}
	if *image == "" && portal.NewerThanThis(opts.Image) {
		fmt.Fprintf(stderr, "the portal runs %s, which is newer than version %s of this kt: upgrade kt first\n", opts.Image, portal.Version)
		return deploy.ExitInvalid
	}
	if *image == "" && opts.Image != "" && !strings.HasPrefix(opts.Image, portal.Image+":") {
		fmt.Fprintf(stderr, "note: this replaces the image %s with the default one; pass --image to keep your own\n", opts.Image)
	}
	opts.Image = *image
	if *host != "" {
		opts.Host = strings.ToLower(*host)
	}
	if len(allow) > 0 {
		opts.AllowFrom = allow
	}
	if *tlsRef != "" {
		opts.TLSRef = *tlsRef
	}
	if *volume != "" {
		opts.Volume = *volume
	}
	if *masterURL != "" {
		opts.MasterURL = *masterURL
	}
	if opts.Host == "" || len(opts.AllowFrom) == 0 {
		fmt.Fprintln(stderr, "the first install needs --host and --allow-from, for example: kt setup portal --host portal.lab.example --allow-from 10.0.0.0/8")
		return deploy.ExitInvalid
	}
	if opts.MasterURL == "" {
		if loopback(r.Server) {
			fmt.Fprintf(stderr, "the API server %s is a loopback address that the portal cannot reach: pass --master-url https://HOST:PORT with an address in the master certificate\n", r.Server)
			return deploy.ExitInvalid
		}
		opts.MasterURL = r.Server
	}
	raw, err := portal.Manifest(opts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	if *printOnly {
		_, _ = stdout.Write(raw)
		return 0
	}
	ingress, err := boxBundle(ctx, c, traefik.Box)
	if err != nil {
		return apiExit(err, stderr)
	}
	if ingress == nil {
		fmt.Fprintln(stderr, "the portal is served through Traefik, which is not set up: run kt setup traefik first")
		return deploy.ExitInvalid
	}

	// Before the Box: its instance starts with the certificate.
	var cert api.PortalIdentity
	if err := c.JSON(ctx, "POST", "/api/v1/portal/identity", nil, &cert); err != nil {
		return apiExit(err, stderr)
	}
	if cert.Issued {
		fmt.Fprintf(stdout, "issued a certificate for the operator %q, valid until %s\n", master.PortalIdentity, cert.NotAfter.Format(time.DateOnly))
	}
	hdr := http.Header{"Content-Type": {"application/yaml"}, "Idempotency-Key": {newKey()}}
	var res applyResponse
	if err := c.Do(ctx, "POST", "/api/v1/apply", hdr, bytes.NewReader(raw), &res); err != nil {
		return apiExit(err, stderr)
	}
	change := "no changes"
	if res.Changed {
		change = fmt.Sprintf("revision %d recorded", res.Revision)
	}
	fmt.Fprintf(stdout, "box %s: %s; operation %s %s\n", res.Box, change, res.OperationID, res.Phase)
	if code := waitFor(ctx, c, res.Result, *timeout, "text", stdout, stderr); code != deploy.ExitSucceeded {
		return code
	}
	_, httpsPort := traefik.HostPorts(*ingress)
	printPortalAccess(ctx, c, opts.Host, httpsPort, stdout)
	return 0
}

// boxBundle is the manifest of a Box, or nil if there is no such Box.
func boxBundle(ctx context.Context, c *client.Client, box string) (*manifest.Bundle, error) {
	var current struct {
		Bundle *manifest.Bundle `json:"bundle"`
	}
	err := c.JSON(ctx, "GET", "/api/v1/boxes/"+box, nil, &current)
	var ae *client.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return nil, nil
	}
	return current.Bundle, err
}

// printPortalAccess tells how to open the portal and sign in the first time.
func printPortalAccess(ctx context.Context, c *client.Client, host string, httpsPort int, stdout io.Writer) {
	at := host
	if httpsPort != 0 && httpsPort != traefik.DefaultHTTPSPort {
		at = fmt.Sprintf("%s:%d", host, httpsPort)
	}
	fmt.Fprintf(stdout, "\nKontiner Portal (point the host's DNS at the Traefik worker):\n  https://%s/\n", at)
	if id := portalInstance(ctx, c); id != "" {
		command := []string{"/portal", "first-password"}
		show := fmt.Sprintf("kt exec %s -- %s", id, strings.Join(command, " "))
		if !showsSecrets(stdout) {
			fmt.Fprintf(stdout, "  user: admin\n  first password, until it is changed: %s\n", show)
		} else {
			var res api.ExecResponse
			err := c.WithResponseTimeout(time.Minute).JSON(ctx, http.MethodPost, "/api/v1/exec",
				api.ExecRequest{Instance: id, Command: command, TimeoutSeconds: 20}, &res)
			password := strings.TrimSpace(string(res.Stdout))
			switch {
			case err == nil && res.ExitCode == 0 && password != "":
				fmt.Fprintf(stdout, "  user: admin\n  first password: %s   (the portal asks for a new one)\n", password)
			case err == nil && strings.Contains(string(res.Stderr), "changed already"):
				fmt.Fprintln(stdout, "  sign in with your own user; the first password was changed already")
			default:
				fmt.Fprintf(stdout, "  user: admin\n  the first password could not be read; try: %s\n", show)
			}
		}
	}
	// Only a hint: Prometheus holds the metrics of every Box.
	if b, err := boxBundle(ctx, c, monitoring.Box); err == nil && b != nil && !slices.Contains(monitoring.PrometheusClients(*b), portal.Box) {
		fmt.Fprintln(stdout, "\nThe portal has no resource history, as it may not reach Prometheus. To let it read the metrics of every Box:\n  kt setup monitoring --share-prometheus portal")
	}
}

// portalInstance is the ready instance of the portal, or "".
func portalInstance(ctx context.Context, c *client.Client) string {
	var list struct {
		Items []master.InstanceSummary `json:"items"`
	}
	if c.JSON(ctx, "GET", "/api/v1/instances?box="+portal.Box, nil, &list) == nil {
		for _, i := range list.Items {
			if i.Box == portal.Box && i.Workload == portal.Box && i.Ready {
				return i.ID
			}
		}
	}
	return ""
}
