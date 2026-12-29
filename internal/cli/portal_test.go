package cli

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/logrelay"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/portal"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/sdk"
)

const firstPassword = "dummy-first-Passw0rd"

type portalEnv struct {
	*cliEnv
	t   *testing.T
	log *logBuffer // of the master and the worker
}

// startPortal runs a cluster whose worker w1 reports every instance ready, and
// answers kt exec as the portal's image does.
func startPortal(t *testing.T) *portalEnv {
	t.Helper()
	logs := &logBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	poll := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = poll })
	e := startAPI(t)
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	w, data := joinWorker(t, e, "w1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		volumes, ips := []string{}, map[string]string{}
		for ctx.Err() == nil {
			_ = e.m.Reconcile(time.Now())
			// Creates the volumes that the master asks for.
			known, _ := e.m.ListVolumes()
			for _, v := range known {
				if v.Requested == "w1" && !slices.Contains(volumes, v.Name) {
					volumes = append(volumes, v.Name)
					_ = w.ReportStatus(ctx, api.StatusReport{AgentVersion: version.Version, FreeDiskBytes: 50 << 30, Volumes: volumes})
				}
			}
			assigned, _ := e.m.NodeAssignments("w1")
			for _, a := range assigned {
				if ips[a.InstanceID] == "" {
					ips[a.InstanceID] = fmt.Sprintf("10.88.0.%d", len(ips)+2)
				}
				s := master.InstanceStatus{InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration,
					FenceEpoch: a.PlacedEpoch, Phase: instance.PhaseReady, Ready: true, IP: ips[a.InstanceID]}
				if a.Stop {
					s.Phase, s.Ready, s.VolumesUnmounted = instance.PhaseStopped, false, true
				}
				_, _ = e.m.ReportInstances("w1", a.PlacedEpoch, []master.InstanceStatus{s}, time.Now())
			}
			// Confirms the routes, as the ingress agent does.
			if c, err := e.m.IngressConfig(); err == nil {
				_, _ = e.m.AckIngress(c.Generation)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	go (&agent.LogServer{API: w, Dir: filepath.Join(data, "instances"), Log: logs,
		Exec: func(_ context.Context, r logrelay.ExecRequest) logrelay.ExecResult {
			if !slices.Equal(r.Command, []string{"/portal", "first-password"}) {
				return logrelay.ExecResult{ExitCode: 1, Stderr: []byte("usage")}
			}
			return logrelay.ExecResult{Stdout: []byte(firstPassword + "\n")}
		}}).Run(ctx)
	return &portalEnv{cliEnv: e, t: t, log: logs}
}

const portalMaster = "https://10.0.0.5:9443"

// setup runs kt setup portal, which must succeed.
func (e *portalEnv) setup(args ...string) string {
	e.t.Helper()
	code, out, stderr := run(append([]string{"setup", "portal", "--timeout", "8s"}, args...)...)
	if code != 0 {
		e.t.Fatalf("kt setup portal %v: %d %s %s", args, code, out, stderr)
	}
	return out
}

func (e *portalEnv) traefik() {
	e.t.Helper()
	if code, out, stderr := run("setup", "traefik", "--master-url", portalMaster, "--timeout", "8s"); code != 0 {
		e.t.Fatalf("kt setup traefik: %d %s %s", code, out, stderr)
	}
}

func (e *portalEnv) install() string {
	e.t.Helper()
	e.traefik()
	return e.setup("--host", "portal.lab.example", "--allow-from", "10.0.0.0/8", "--master-url", portalMaster)
}

// instance is the portal's only running instance.
func (e *portalEnv) instance() master.InstanceSummary {
	e.t.Helper()
	list, err := e.m.ListInstances()
	if err != nil {
		e.t.Fatal(err)
	}
	var out []master.InstanceSummary
	for _, i := range list {
		if i.Box == portal.Box && !i.Stopping {
			out = append(out, i)
		}
	}
	if len(out) != 1 {
		e.t.Fatalf("instances: %+v", out)
	}
	return out[0]
}

func (e *portalEnv) secret() map[string][]byte {
	e.t.Helper()
	v, err := e.m.SecretValues(portal.Box, master.PortalIdentitySecret)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

// state is all that kt setup portal could change, except the kinds of keys in
// skip.
func (e *portalEnv) state(skip ...string) string {
	e.t.Helper()
	items, err := e.m.KV.List("")
	if err != nil {
		e.t.Fatal(err)
	}
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(items)) {
		// The worker's reports go on by themselves.
		if kind, _, _ := strings.Cut(k, "/"); !slices.Contains(append(skip, "nodes", "assign", "rollout", "ingress"), kind) {
			b.WriteString(k + "=" + string(items[k].Value) + "\n")
		}
	}
	return b.String()
}

func TestSetupPortalRefuses(t *testing.T) {
	e := startPortal(t)
	first := []string{"--host", "portal.lab.example", "--allow-from", "10.0.0.0/8", "--master-url", portalMaster}
	before := e.state()
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no host":          {first[2:], "needs --host and --allow-from"},
		"no range":         {append([]string{"--master-url", portalMaster}, first[:2]...), "needs --host and --allow-from"},
		"bad range":        {append([]string{"--allow-from", "10.0.0.0/40"}, first...), "not an address range"},
		"empty range":      {append([]string{"--allow-from", ""}, first...), "not an address range"},
		"bad host":         {append(slices.Clone(first), "--host", "https://portal.lab.example"), "bad host"},
		"bad TLS Secret":   {append(slices.Clone(first), "--tls-ref", "No/Name"), "TLS"},
		"loopback master":  {first[:4], "pass --master-url"},
		"without Traefik":  {first, "run kt setup traefik first"},
		"another argument": {append(slices.Clone(first), "x"), "Usage"},
	} {
		code, out, stderr := run(append([]string{"setup", "portal"}, c.args...)...)
		if code != deploy.ExitInvalid || !strings.Contains(stderr, c.want) || out != "" {
			t.Errorf("%s: %d %q %q", name, code, out, stderr)
		}
	}
	if s := e.state(); s != before {
		t.Errorf("a refused run changed something:\n%s\n%s", before, s)
	}
}

func TestSetupPortal(t *testing.T) {
	e := startPortal(t)
	e.traefik()
	before := e.state()
	first := []string{"--host", "Portal.lab.example", "--allow-from", "10.1.2.3/8", "--allow-from", "192.0.2.7", "--master-url", portalMaster}
	printed := e.setup(append([]string{"--print"}, first...)...)
	if e.state() != before {
		t.Error("--print changed the cluster before the first install")
	}
	if strings.Contains(printed, "PRIVATE KEY") || !strings.Contains(printed, portal.Image+":"+portal.Version) {
		t.Errorf("printed: %s", printed)
	}

	out := e.setup(first...)
	for _, want := range []string{"revision 1 recorded", "https://portal.lab.example/\n", "user: admin", "kt exec " + e.instance().ID + " -- /portal first-password"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in: %s", want, out)
		}
	}
	rec, err := e.m.GetBox(portal.Box)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := portal.Installed(rec.Bundle)
	if err != nil || opts.Host != "portal.lab.example" || strings.Join(opts.AllowFrom, " ") != "10.0.0.0/8 192.0.2.7/32" || opts.TLSRef != portal.DefaultTLSRef || opts.MasterURL != portalMaster {
		t.Errorf("installed: %+v %v", opts, err)
	}
	cert := parsePEMCert(t, e.secret()["client.crt"])
	if cert.Subject.CommonName != "portal" || ca.RoleOf(cert) != ca.RoleOperator || time.Until(cert.NotAfter) < 300*24*time.Hour {
		t.Errorf("certificate: %v %v", cert.Subject, cert.NotAfter)
	}

	// Again: nothing changes, and nothing restarts.
	// Only the finished operation is recorded.
	ran := []string{"boxstate", "idempotency", "ops", "operations"}
	id, installed := e.instance().ID, e.state(ran...)
	if out := e.setup(); !strings.Contains(out, "no changes") || strings.Contains(out, "issued") {
		t.Errorf("second run: %s", out)
	}
	if s := e.state(ran...); s != installed || e.instance().ID != id {
		t.Errorf("a run without a change changed something:\n%s\n%s", installed, s)
	}
	installed = e.state()
	if e.setup("--print") != printed {
		t.Error("--print of an installed portal is not what was installed")
	}
	e.setup("--print", "--host", "other.lab.example")
	if e.state() != installed || e.instance().ID != id {
		t.Error("--print changed an installed portal")
	}

	// A restored volume: it stays in use, and the old one is not touched.
	e.setup("--volume", "portal-restored")
	id = e.instance().ID
	if out := e.setup(); !strings.Contains(out, "no changes") || e.instance().ID != id {
		t.Errorf("after another volume: %s", out)
	}
	list, _ := e.m.ListVolumes()
	used := map[string]string{}
	for _, v := range list {
		used[v.Name] = v.UsedBy
	}
	if old, kept := used["portal-data"]; !kept || old != "" || used["portal-restored"] != id {
		t.Errorf("volumes: %v", used)
	}

	// A setting: the others stay.
	if out := e.setup("--allow-from", "172.16.0.0/12"); !strings.Contains(out, "revision 3 recorded") {
		t.Errorf("new range: %s", out)
	}
	rec, _ = e.m.GetBox(portal.Box)
	if opts, _ := portal.Installed(rec.Bundle); opts.Host != "portal.lab.example" || opts.Volume != "portal-restored" || strings.Join(opts.AllowFrom, " ") != "172.16.0.0/12" {
		t.Errorf("after a new range: %+v", opts)
	}
}

// An upgrade keeps the volume, on its node, and the settings; an older kt does
// not take it back.
func TestSetupPortalUpgrade(t *testing.T) {
	e := startPortal(t)
	e.traefik()
	first := []string{"--host", "portal.lab.example", "--allow-from", "10.0.0.0/8", "--master-url", portalMaster}
	e.setup(append(first, "--image", portal.Image+":0.0.1")...)
	old := e.instance()
	volume := func() (out []master.VolumeSummary) {
		list, err := e.m.ListVolumes()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range list {
			if v.Name == "portal-data" {
				out = append(out, v)
			}
		}
		return out
	}
	before := volume()
	key := string(e.secret()["client.key"])
	if out := e.setup(); !strings.Contains(out, "revision 2 recorded") {
		t.Errorf("upgrade: %s", out)
	}
	after := volume()
	if len(before) != 1 || len(after) != 1 || before[0].Owner != after[0].Owner || !slices.Equal(before[0].Nodes, []string{"w1"}) || !slices.Equal(after[0].Nodes, []string{"w1"}) || after[0].UsedBy != e.instance().ID {
		t.Errorf("volume: %+v, then %+v", before, after)
	}
	if e.instance().ID == old.ID || string(e.secret()["client.key"]) != key {
		t.Error("the upgrade kept the instance, or replaced the certificate")
	}
	rec, _ := e.m.GetBox(portal.Box)
	if opts, _ := portal.Installed(rec.Bundle); opts.Image != portal.Image+":"+portal.Version || opts.Host != "portal.lab.example" {
		t.Errorf("after the upgrade: %+v", opts)
	}

	e.setup("--image", portal.Image+":99.0.0")
	state := e.state()
	if code, _, stderr := run("setup", "portal"); code != deploy.ExitInvalid || !strings.Contains(stderr, "upgrade kt first") {
		t.Errorf("older kt: %d %s", code, stderr)
	}
	if e.state() != state {
		t.Error("an older kt changed the portal")
	}
}

// A certificate that expires within 60 days is replaced, and the portal
// restarts with the new one.
func TestSetupPortalRenews(t *testing.T) {
	e := startPortal(t)
	e.install()
	put := func(days int) {
		t.Helper()
		cert, key, err := e.m.CA.IssueClientFor("portal", ca.RoleOperator, time.Duration(days)*24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.m.PutSecret(portal.Box, master.PortalIdentitySecret, "", sdk.SecretUpdate{Values: map[string][]byte{
			"ca.crt": e.m.CA.CertPEM(), "client.crt": cert, "client.key": key}}); err != nil {
			t.Fatal(err)
		}
	}
	put(62)
	if out := e.setup(); strings.Contains(out, "issued a certificate") {
		t.Errorf("62 days left: %s", out)
	}
	id := e.instance().ID
	put(59)
	if out := e.setup(); !strings.Contains(out, "issued a certificate") || !strings.Contains(out, "recorded") {
		t.Errorf("59 days left: %s", out)
	}
	if cert := parsePEMCert(t, e.secret()["client.crt"]); time.Until(cert.NotAfter) < 300*24*time.Hour || e.instance().ID == id {
		t.Errorf("not renewed: %v", cert.NotAfter)
	}
}

// The first password goes to a terminal only, and neither it nor the key to
// any log.
func TestSetupPortalSecrets(t *testing.T) {
	e := startPortal(t)
	out := e.install()
	key := string(e.secret()["client.key"])
	hidden := func(what, text string) {
		t.Helper()
		if text == "" || strings.Contains(text, firstPassword) || strings.Contains(text, "PRIVATE KEY") || strings.Contains(text, strings.Split(key, "\n")[1]) {
			t.Errorf("%s: %s", what, text)
		}
	}
	hidden("output to a file", out)
	old := showsSecrets
	showsSecrets = func(io.Writer) bool { return true }
	defer func() { showsSecrets = old }()
	if out := e.setup(); !strings.Contains(out, "first password: "+firstPassword) || strings.Contains(out, "PRIVATE KEY") {
		t.Errorf("on a terminal: %s", out)
	}
	hidden("logs of the master and the worker", e.log.String())
	rec, _ := e.m.GetBox(portal.Box)
	if w := rec.Bundle.Workloads[0].Spec; len(w.Files) != 0 || len(w.Env) != 4 {
		t.Errorf("the revision has more than settings: %+v", w)
	}
}

// Prometheus stays closed to the portal until it is shared by name. Sharing and
// taking it back do not restart the portal.
func TestSetupPortalPrometheus(t *testing.T) {
	e := startPortal(t)
	monitoring := func(args ...string) {
		t.Helper()
		if code, out, stderr := run(append([]string{"setup", "monitoring", "--master-url", portalMaster, "--timeout", "8s"}, args...)...); code != 0 {
			t.Fatalf("kt setup monitoring %v: %d %s %s", args, code, out, stderr)
		}
	}
	reaches := func() bool {
		t.Helper()
		p, err := e.m.NetworkPlan("w1")
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range p.Shared {
			if strings.HasPrefix(s.Name(), "prometheus.monitoring") && slices.Contains(s.Clients, portal.Box) {
				return true
			}
		}
		return false
	}
	const hint = "kt setup monitoring --share-prometheus portal"
	monitoring()
	out := e.install()
	id := e.instance().ID
	e.setup("--print")
	if reaches() || !strings.Contains(out, hint) {
		t.Errorf("before it is shared: reaches %v, %s", reaches(), out)
	}
	monitoring("--share-prometheus", "portal")
	if !reaches() || strings.Contains(e.setup(), hint) || e.instance().ID != id {
		t.Error("sharing did not take effect without a restart")
	}
	monitoring("--share-prometheus", "")
	if e.setup(); reaches() || e.instance().ID != id {
		t.Error("taking it back did not take effect without a restart")
	}
}

// A Box of the same name made by hand is taken over, unless that would remove
// something.
func TestSetupPortalOverManualBox(t *testing.T) {
	e := startPortal(t)
	e.traefik()
	doc := strings.ReplaceAll(cliManifest, "name: web", "name: portal")
	apply := func(doc string) {
		t.Helper()
		file := filepath.Join(e.dir, "portal.yaml")
		if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, out, stderr := run("apply", "-f", file, "--wait", "--timeout", "8s"); code != 0 {
			t.Fatalf("apply: %d %s %s", code, out, stderr)
		}
	}
	args := []string{"setup", "portal", "--timeout", "8s", "--allow-from", "10.0.0.0/8", "--host", "portal.lab.example", "--master-url", portalMaster}
	apply(strings.Replace(doc, "members: [", "members: [{kind: Workload, name: other}, ", 1) +
		"---\n" + strings.Replace(doc[strings.Index(doc, "---\n")+4:], "name: portal", "name: other", 1))
	if code, _, stderr := run(args...); code != deploy.ExitInvalid || !strings.Contains(stderr, "the Workload other") {
		t.Errorf("another Workload: %d %s", code, stderr)
	}
	apply(doc)
	if code, _, stderr := run("setup", "portal"); code != deploy.ExitInvalid || !strings.Contains(stderr, "needs --host") {
		t.Errorf("without settings: %d %s", code, stderr)
	}
	if code, out, stderr := run(args...); code != 0 || !strings.Contains(stderr, "replaces the image") {
		t.Errorf("take over: %d %s %s", code, out, stderr)
	}
}

func parsePEMCert(t *testing.T, raw []byte) *x509.Certificate {
	t.Helper()
	b, _ := pem.Decode(raw)
	if b == nil {
		t.Fatal("no certificate")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
