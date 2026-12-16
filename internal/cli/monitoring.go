package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/monitoring"
)

// renewBefore: a monitoring identity closer to expiry than this is replaced.
const renewBefore = 30 * 24 * time.Hour

func runSetup(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: kt setup monitoring [flags] | kt setup traefik [flags] | kt setup PLUGIN [flags]")
		return deploy.ExitInvalid
	}
	switch args[0] {
	case "monitoring":
		return runSetupMonitoring(args[1:], stdout, stderr)
	case "traefik":
		return runSetupTraefik(args[1:], stdout, stderr)
	}
	return runSetupPlugin(args[0], args[1:], stdout, stderr)
}

func runSetupMonitoring(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt setup monitoring", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage: kt setup monitoring [--master-url https://HOST:PORT] [--grafana-port 30300] [--loki-port 30310]

Installs or upgrades the monitoring Box: Grafana Loki, Prometheus, and
Grafana with the Kontiner datasources and dashboards. Workers then ship every
instance's logs to Loki on their own. Safe to re-run: the Grafana password
and Prometheus identity are kept, and an unchanged Box restarts nothing.

`)
		fs.PrintDefaults()
	}
	masterURL := fs.String("master-url", "", "API address instances can reach, for Prometheus to scrape the master (default: the context's server unless it is loopback)")
	grafanaPort := fs.Int("grafana-port", monitoring.DefaultGrafanaPort, "NodePort for Grafana (30000-32767)")
	lokiPort := fs.Int("loki-port", monitoring.DefaultLokiPort, "NodePort for Loki, where the workers ship logs")
	timeout := fs.Duration("timeout", 15*time.Minute, "stop waiting after this long (the rollout keeps going)")
	printOnly := fs.Bool("print", false, "print the generated manifest instead of applying it")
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

	opts := monitoring.Options{GrafanaPort: *grafanaPort, LokiPort: *lokiPort, MasterURL: *masterURL}
	if opts.MasterURL == "" {
		if loopback(r.Server) {
			fmt.Fprintf(stderr, "note: the API server %s is a loopback address that instances cannot reach; Prometheus will not scrape the master (pass --master-url https://HOST:PORT with an address in the master certificate)\n", r.Server)
		} else {
			opts.MasterURL = r.Server
		}
	}

	// Reuse what an earlier run set up: same password, same identity.
	var current struct {
		Bundle *manifest.Bundle `json:"bundle"`
	}
	existing := false
	err = c.JSON(ctx, "GET", "/api/v1/boxes/"+monitoring.Box, nil, &current)
	var ae *client.APIError
	switch {
	case err == nil:
		existing = true
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
	default:
		return apiExit(err, stderr)
	}
	if existing && current.Bundle != nil {
		b := *current.Bundle
		opts.GrafanaPassword = monitoring.GrafanaPassword(monitoring.FileContent(b, "grafana", monitoring.GrafanaINI))
		if opts.MasterURL != "" {
			cert := monitoring.FileContent(b, "prometheus", monitoring.PrometheusCert)
			if validFor(cert) > renewBefore {
				opts.CA = monitoring.FileContent(b, "prometheus", monitoring.PrometheusCA)
				opts.Cert, opts.Key = cert, monitoring.FileContent(b, "prometheus", monitoring.PrometheusKey)
			}
		}
	}
	newPassword := opts.GrafanaPassword == ""
	if newPassword {
		opts.GrafanaPassword = randomPassword()
	}
	if opts.MasterURL != "" && opts.Cert == "" {
		var creds api.MonitoringCredentials
		if err := c.JSON(ctx, "POST", "/api/v1/monitoring/credentials", nil, &creds); err != nil {
			return apiExit(err, stderr)
		}
		opts.CA, opts.Cert, opts.Key = creds.CA, creds.Certificate, creds.Key
	}
	raw, err := monitoring.Manifest(opts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return deploy.ExitInvalid
	}
	if *printOnly {
		_, _ = stdout.Write(raw)
		return 0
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
	fmt.Fprintln(stdout, "pulling the images and starting Loki, Prometheus, and Grafana can take a few minutes on first install")
	if code := waitFor(ctx, c, res.Result, *timeout, "text", stdout, stderr); code != deploy.ExitSucceeded {
		return code
	}
	printMonitoringAccess(ctx, c, opts, newPassword, stdout)
	return 0
}

// printMonitoringAccess tells how to open Grafana: every worker serves the
// NodePort.
func printMonitoringAccess(ctx context.Context, c *client.Client, opts monitoring.Options, newPassword bool, stdout io.Writer) {
	port := opts.GrafanaPort
	var svcs struct {
		Items []master.ServiceSummary `json:"items"`
	}
	if c.JSON(ctx, "GET", "/api/v1/services", nil, &svcs) == nil {
		for _, s := range svcs.Items {
			if s.Box == monitoring.Box && s.Name == "grafana" && s.NodePort > 0 {
				port = s.NodePort
			}
		}
	}
	var nodes struct {
		Items []struct {
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"items"`
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Grafana (every worker serves it):")
	shown := 0
	if c.JSON(ctx, "GET", "/api/v1/nodes", nil, &nodes) == nil {
		for _, n := range nodes.Items {
			if n.Address != "" {
				fmt.Fprintf(stdout, "  http://%s   (worker %s)\n", net.JoinHostPort(n.Address, strconv.Itoa(port)), n.Name)
				shown++
			}
		}
	}
	if shown == 0 {
		fmt.Fprintf(stdout, "  http://WORKER-ADDRESS:%d\n", port)
	}
	fmt.Fprintf(stdout, "  user: admin\n  password: %s\n", opts.GrafanaPassword)
	if !newPassword {
		fmt.Fprintln(stdout, "  (the password set at first install; a password changed in Grafana itself is not shown here)")
	}
	fmt.Fprintln(stdout, "\nWorkers now ship every instance's logs to Loki; dashboards are in the Kontiner folder.")
	fmt.Fprintln(stdout, "Recent logs: kt logs NAME   (Box; also kt logs wk NAME, kt logs ins ID)")
}

// loopback reports whether the API URL's host is a loopback address or
// localhost, which an instance would take to mean itself.
func loopback(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return true
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// validFor is how long a PEM certificate remains valid (0 if unreadable).
func validFor(certPEM string) time.Duration {
	b, _ := pem.Decode([]byte(certPEM))
	if b == nil {
		return 0
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return 0
	}
	return time.Until(c.NotAfter)
}

func randomPassword() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
