package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
)

// kt delete instance replaces a stuck agent of a plugin: only that instance,
// with the same configuration, and only for those who may use its Box.
func TestReplaceAgentInstance(t *testing.T) {
	e := newEnv(t)
	w1 := e.joinLive("w1")
	op := e.role("alice", ca.RoleOperator)
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	agent := manifest.WorkloadSpec{Image: "registry.lab.example/backup:1", Replicas: 1, Args: []string{"agent"}, Scaling: manifest.Scaling{Mode: "manual"},
		Resources: manifest.Resources{Requests: manifest.ResourceList{CPU: "10m", Memory: "16Mi"}}}
	must(e.m.RegisterKind(master.KindDef{Kind: "Backup", Group: "backup.example.io", Version: "v1alpha1", Owner: "plugin-backup"}, time.Now()))
	must(e.m.RegisterPlugin(master.PluginDef{Name: "backup", Box: "plugin-backup", Version: "v0.1.0", Kinds: []string{"Backup"}, Agent: &agent}, time.Now()))

	// The worker reports every instance as ready, or as stopped.
	settle := func() {
		t.Helper()
		for range 60 {
			must(nil, e.m.Reconcile(time.Now()))
			req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/nodes/w1/assignments", nil)
			res, err := w1.Do(req)
			must(nil, err)
			var all AssignmentList
			must(nil, json.NewDecoder(res.Body).Decode(&all))
			res.Body.Close()
			var rep InstanceReport
			for _, a := range all.Items {
				s := master.InstanceStatus{InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration, Phase: instance.PhaseReady, Ready: true}
				if a.Stop {
					s.Phase, s.Ready, s.VolumesUnmounted = instance.PhaseStopped, false, true
				}
				rep.Instances = append(rep.Instances, s)
			}
			if code, out := e.do(w1, "POST", "/api/v1/nodes/w1/instances", rep); code != http.StatusOK {
				t.Fatalf("report = %d %v", code, out)
			}
			if open, _ := e.m.OpenBoxes(); len(open) == 0 && !slices.ContainsFunc(all.Items, func(a master.Assignment) bool { return a.Stop }) {
				return
			}
		}
		t.Fatal("the Boxes do not settle")
	}
	apply := func(doc string) {
		t.Helper()
		if code, body := e.apply(op, doc, "", ""); code != http.StatusAccepted {
			t.Fatalf("apply = %d %s", code, body)
		}
		settle()
	}
	web := strings.Replace(webManifest, "IMAGE", "1", 1)
	apply(strings.Replace(web, "spec: {members: [", "spec: {members: [{kind: Backup, name: nightly}, ", 1) +
		"---\napiVersion: backup.example.io/v1alpha1\nkind: Backup\nmetadata: {name: nightly}\nspec: {volume: data}\n")
	apply(strings.Replace(web, "metadata: {name: web}\nspec: {members", "metadata: {name: plugin-backup}\nspec: {members", 1))

	ids := func(box, workload string) (out []string) {
		all, err := e.m.ListInstances()
		must(nil, err)
		for _, in := range all {
			if in.Box == box && in.Workload == workload {
				out = append(out, in.ID)
			}
		}
		slices.Sort(out)
		return out
	}
	agents := ids("web", "backup-agent")
	users, system := ids("web", "web"), ids("plugin-backup", "web")
	if len(agents) != 1 || len(users) != 2 || len(system) != 2 {
		t.Fatalf("agents %v, others %v, the plugin's own %v", agents, users, system)
	}
	before, err := e.m.GetBox("web")
	must(nil, err)

	scoped := func(name string, boxes ...string) *http.Client {
		c, k, err := e.m.CA.IssueClientFor(name, ca.RoleDeployer, time.Hour, boxes...)
		must(nil, err)
		return e.client(c, k)
	}
	mine, other, all := scoped("ci-web", "web"), scoped("ci-api", "api"), e.role("ci-all", ca.RoleDeployer)
	named := scoped("ci-plugin", "plugin-backup")
	for name, x := range map[string]struct {
		c  *http.Client
		id string
	}{
		"another Box's deployer":           {other, agents[0]},
		"a worker":                         {w1, agents[0]},
		"monitoring":                       {e.role("prom", ca.RoleMonitoring), agents[0]},
		"the Box's deployer, plugin Box":   {mine, system[0]},
		"every Box's deployer, plugin Box": {all, system[0]},
		"a deployer naming the plugin Box": {named, system[0]},
	} {
		if code, _ := e.do(x.c, "DELETE", "/api/v1/instances/"+x.id, nil); code != http.StatusForbidden {
			t.Errorf("%s = %d", name, code)
		}
	}
	settle()
	if !slices.Equal(ids("web", "backup-agent"), agents) || !slices.Equal(ids("plugin-backup", "web"), system) {
		t.Fatal("a refused call replaced an instance")
	}

	for name, c := range map[string]*http.Client{"the Box's deployer": mine, "operator": op} {
		old := ids("web", "backup-agent")
		code, out := e.do(c, "DELETE", "/api/v1/instances/"+old[0], nil)
		if code != http.StatusAccepted || out["changed"] != false {
			t.Fatalf("%s = %d %v", name, code, out)
		}
		settle()
		if o, err := e.m.Operations.Get(out["operationId"].(string)); err != nil || o.Phase != operation.Succeeded {
			t.Errorf("%s: %+v %v", name, o, err)
		}
		if now := ids("web", "backup-agent"); len(now) != 1 || now[0] == old[0] {
			t.Errorf("%s: agents %v, before %v", name, now, old)
		}
		if !slices.Equal(ids("web", "web"), users) || !slices.Equal(ids("plugin-backup", "web"), system) {
			t.Errorf("%s: other instances were replaced", name)
		}
		if after, err := e.m.GetBox("web"); err != nil || after.Revision != before.Revision || !reflect.DeepEqual(after.Bundle, before.Bundle) {
			a, _ := json.Marshal(after)
			t.Errorf("%s: the Box changed: %s %v", name, a, err)
		}
	}
	if code, _ := e.do(op, "DELETE", "/api/v1/instances/"+system[0], nil); code != http.StatusAccepted {
		t.Errorf("operator, plugin Box = %d", code)
	}
	settle()
	if now := ids("plugin-backup", "web"); len(now) != 2 || slices.Contains(now, system[0]) || !slices.Contains(now, system[1]) {
		t.Errorf("the plugin's own: %v, before %v", now, system)
	}
}
