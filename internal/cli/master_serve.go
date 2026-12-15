package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/master"
)

func runMasterServe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt master serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "master data directory")
	listen := fs.String("listen", ":8443", "HTTPS listen address")
	interval := fs.Duration("reconcile-interval", 2*time.Second, "how often cluster-wide tasks run and a rollout in progress is checked again")
	workers := fs.Int("controller-workers", 8, "how many Boxes the controller rolls out at once")
	systemd := fs.Bool("systemd", false, "notify a systemd Type=notify service when the API is ready")
	storeOpts := etcdFlags(fs)
	hosts := fs.String("advertise", "", "comma-separated DNS names and IPs workers use to reach the API (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *systemd {
		if err := requireSystemdSocket(); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	var names []string
	for _, h := range strings.Split(*hosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			names = append(names, h)
		}
	}
	if len(names) == 0 {
		fmt.Fprintln(stderr, "--advertise is required, e.g. --advertise kontiner.lab.example,10.0.0.5")
		return 2
	}
	so, err := storeOpts()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	m, err := master.BootstrapWith(*dataDir, so)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer m.Close()
	certPEM, keyPEM, issued, err := m.APIServerCert(names, time.Now())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if issued {
		fmt.Fprintf(stdout, "issued API server certificate for %s\n", strings.Join(names, ", "))
	}
	tlsCfg, err := api.TLSConfig(m.CA, certPEM, keyPEM)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	handler, err := (&api.Server{M: m}).Handler()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *listen)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer ln.Close()
	srv := &http.Server{
		Handler: handler, TLSConfig: tlsCfg,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second,
		IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
	}
	if *workers < 1 {
		fmt.Fprintln(stderr, "kt master serve: --controller-workers must be at least 1")
		return 2
	}
	if *systemd {
		if err := notifySystemdReady(); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	go (&master.Controller{M: m, Workers: *workers, Interval: *interval, Log: stderr}).Run(ctx)
	fmt.Fprintf(stdout, "kontiner API listening on https://%s\n", ln.Addr())
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(stderr, err)
			return 1
		}
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shut); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "kontiner API stopped")
	}
	return 0
}

// runMasterUser issues a client identity on the master host (which holds the
// CA key) for an operator, CI pipeline, or Prometheus.
func runMasterUser(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "create" {
		fmt.Fprintln(stderr, "Usage: kt master user create NAME --role operator|deployer|monitoring --out DIR")
		return 2
	}
	fs := flag.NewFlagSet("kt master user create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "master data directory")
	role := fs.String("role", "operator", "operator (people), deployer (CI: apply and its own operations), or monitoring (Prometheus: metrics only)")
	out := fs.String("out", "", "directory to write client.crt, client.key, ca.crt (created, mode 0700)")
	validFor := fs.Duration("valid-for", 0, "certificate lifetime (default: 720h for deployer, 8760h otherwise; 1h-8760h)")
	var boxes stringList
	fs.Var(&boxes, "box", "deployer only: limit the identity to this Box (repeatable; default every Box)")
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		fmt.Fprintln(stderr, "Usage: kt master user create NAME --role operator|deployer|monitoring --out DIR")
		return 2
	}
	name := args[1]
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	roles := map[string]string{"operator": ca.RoleOperator, "monitoring": ca.RoleMonitoring, "deployer": ca.RoleDeployer}
	r, ok := roles[*role]
	if !ok || *out == "" {
		fmt.Fprintln(stderr, "--role must be operator, deployer, or monitoring, and --out is required")
		return 2
	}
	m, err := master.OpenAuthority(*dataDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *validFor == 0 {
		*validFor = ca.MaxClientValidity
		if r == ca.RoleDeployer {
			*validFor = 30 * 24 * time.Hour // CI identities are short-lived: rotate the secret monthly
		}
	}
	for _, b := range boxes {
		if master.SystemBox(b) {
			fmt.Fprintf(stderr, "Box %s is a system Box: only operators may use it, so a deployer cannot be scoped to it\n", b)
			return 2
		}
	}
	certPEM, keyPEM, err := m.CA.IssueClientFor(name, r, *validFor, boxes...)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, f := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{{"client.key", keyPEM, 0o600}, {"client.crt", certPEM, 0o644}, {"ca.crt", m.CA.CertPEM(), 0o644}} {
		p := filepath.Join(*out, f.name)
		if err := os.WriteFile(p, f.data, f.mode); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if err := os.Chmod(p, f.mode); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	fmt.Fprintf(stdout, "issued %s identity %q to %s (valid until %s)\n", *role, name, *out,
		time.Now().Add(*validFor).UTC().Format(time.RFC3339))
	if len(boxes) > 0 {
		fmt.Fprintf(stdout, "scoped to Box(es): %s\n", strings.Join(boxes, ", "))
	}
	return 0
}

func runMasterBackup(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt master backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "master data directory")
	out := fs.String("out", "", "backup file to write (mode 0600)")
	storeOpts := etcdFlags(fs)
	if err := fs.Parse(args); err != nil || *out == "" {
		fmt.Fprintln(stderr, "Usage: kt master backup --out FILE")
		return 2
	}
	so, err := storeOpts()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	tmp := *out + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	err = master.BackupWith(*dataDir, so, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, *out)
	}
	if err != nil {
		os.Remove(tmp)
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "control-plane state backed up to %s (back up %s separately and securely)\n", *out, filepath.Join(*dataDir, "master", "pki"))
	return 0
}

func runMasterRestore(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt master restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "master data directory")
	from := fs.String("from", "", "backup file written by `kt master backup`")
	force := fs.Bool("force", false, "restore even if the backup records workers that cannot honour the restore hold")
	storeOpts := etcdFlags(fs)
	if err := fs.Parse(args); err != nil || *from == "" {
		fmt.Fprintln(stderr, "Usage: kt master restore --from FILE [--force]   (with the master stopped)")
		return 2
	}
	so, err := storeOpts()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	f, err := os.Open(*from)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer f.Close()
	epoch, err := master.RestoreChecked(*dataDir, so, f, master.RestoreOptions{Force: *force})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "state restored; control-plane epoch is now %d.\n", epoch)
	fmt.Fprintln(stdout, "Restore hold: workloads with volumes stay stopped and no volume copy is deleted until every worker has resynced and reported its copies. Start the master, then follow it with `kt restore status`.")
	return 0
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }
