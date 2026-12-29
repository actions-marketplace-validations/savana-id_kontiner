# Go SDK

The `github.com/savana-id/kontiner/sdk` package is the public Go client for the Kontiner API. Other modules can import it, and it depends only on the Go standard library.

## API version

| SDK | API | Endpoint |
| --- | --- | --- |
| `sdk.APIVersion = "v1"` | `/api/v1` | a Kontiner master of the same or a newer version in the v1 series |

## Coverage

| Method | API | Identity |
| --- | --- | --- |
| `Apply(ctx, manifest, ApplyOptions)` | `POST /api/v1/apply` | operator, deployer |
| `PreviewApply(ctx, manifest)` | `POST /api/v1/apply?dryRun=true&preview=true` | operator, deployer |
| `WaitOperation(ctx, id, WaitOptions)` | `GET /api/v1/operations/{id}/result` (polling) | operator, deployer |
| `OperationResult(ctx, id)` | `GET /api/v1/operations/{id}/result` | operator, deployer |
| `GetOperation(ctx, id)` | `GET /api/v1/operations/{id}` | operator, deployer |
| `GetBox(ctx, name)`, `GetWorkload(ctx, box, workload)` | `GET /api/v1/boxes/{name}` | operator, deployer |
| `PatchWorkload`, `SetEnv`, `UnsetEnv`, `SetImage`, `Scale` | `PATCH /api/v1/boxes/{name}/workloads/{workload}` | operator, deployer |
| `ListRevisions(ctx, box, RevisionOptions)`, `GetRevision(ctx, box, revision)` | `GET /api/v1/boxes/{name}/revisions`, `.../revisions/{revision}` | operator, deployer (its Boxes) |
| `GetManifest(ctx, box)` | `GET /api/v1/boxes/{name}/manifest` | operator, deployer (its Boxes) |
| `Rollback(ctx, box, toRevision, ActionOptions)` | `POST /api/v1/boxes/{name}/rollback` | operator, deployer |
| `RestartWorkload(ctx, box, workload, ActionOptions)` | `POST /api/v1/boxes/{name}/workloads/{workload}/restart` | operator, deployer |
| `DeleteInstance(ctx, id, ActionOptions)` | `DELETE /api/v1/instances/{id}` | operator, deployer |
| `DeleteBox(ctx, box, ActionOptions)` | `DELETE /api/v1/boxes/{name}`; with `IfRevision` `POST …/delete` | operator |
| `AbortOperation(ctx, id, reason)` | `POST /api/v1/operations/{id}/abort` | operator, deployer (its own applies) |
| `ListInstances(ctx)` | `GET /api/v1/instances` | operator, deployer (its Boxes) |
| `ListCronJobs(ctx)` | `GET /api/v1/cronjobs` | operator, deployer (its Boxes) |
| `ListBoxes(ctx)` | `GET /api/v1/boxes` | operator, deployer (its Boxes) |
| `ListWorkloads(ctx)`, with the last out-of-memory kill (`LastOOM`) | `GET /api/v1/workloads` | operator, deployer (its Boxes) |
| `ListServices(ctx)` | `GET /api/v1/services` | operator, deployer (its Boxes) |
| `ListIngresses(ctx)` | `GET /api/v1/ingresses` | operator, deployer (its Boxes) |
| `ListVolumes(ctx)` | `GET /api/v1/volumes` | operator, deployer (declared by its Boxes) |
| `CreateVolume(ctx, name, node)` | `POST /api/v1/volumes` | operator |
| `MigrationTargets(ctx, instance)` | `GET /api/v1/instances/{id}/targets` | operator |
| `MigrateInstance(ctx, instance, node, ActionOptions)` | `POST /api/v1/instances/{id}/migrate` | operator |
| `GetMigration(ctx, operation)` | `GET /api/v1/migrations/{id}` | operator |
| `Logs(ctx, LogOptions)` | `GET /api/v1/logs` | operator, deployer (its Boxes) |
| `ListConfigs(ctx)`, `GetConfig(ctx, box, name)` | `GET /api/v1/configs`, `GET /api/v1/boxes/{name}/configs/{config}` | operator, deployer (its Boxes) |
| `SetConfig(ctx, box, name, data)`, `DeleteConfig(ctx, box, name)` | `PUT`, `DELETE /api/v1/boxes/{name}/configs/{config}` | operator, deployer (its Boxes) |
| `SetConfigAt(ctx, box, name, version, data)`, `DeleteConfigAt(ctx, box, name, version)` | `PUT` with `ifVersion`, `DELETE …/configs/{config}/versions/{version}` | operator, deployer (its Boxes) |
| `Exec(ctx, instance, command, ExecOptions)` | `POST /api/v1/exec` | operator |
| `StartSession(ctx, instance, command, SessionOptions)` | `POST /api/v1/exec/session` | operator |
| `ListNodes(ctx)` | `GET /api/v1/nodes` | operator |
| `CordonNode(ctx, node)`, `UncordonNode(ctx, node)` | `POST /api/v1/nodes/{node}/cordon`, `…/uncordon` (also ends a drain) | operator |
| `PreviewDrain(ctx, node)` | `GET /api/v1/nodes/{node}/drain/preview` | operator |
| `CreateJoinToken(ctx, ttl)` (a token for one worker, with the CA fingerprint and the version to install) | `POST /api/v1/enrollment-tokens` | operator |
| `DrainNode(ctx, node, DrainOptions)`, `GetDrain(ctx, node)` | `POST /api/v1/nodes/{node}/drain`, `…/drain/versions/{version}`, `GET …/drain` | operator |

## Connecting

The API uses mutual TLS. The cluster CA verifies the server, and a client certificate from `kt master user create NAME --role operator|deployer` identifies the caller.

```go
cfg, err := sdk.ConfigFromFiles("https://203.0.113.10:6443", "ca.crt", "client.crt", "client.key")
c, err := sdk.New(cfg) // or sdk.Config{Server, CACertPEM, CertPEM, KeyPEM} / TLSConfig
```

- **Server.** Only `https://host[:port]`, with no path, query, or userinfo. Redirects are not followed.
- **TLS.** TLS 1.3 at minimum.
- **Timeout.** `Timeout` limits each HTTP request (default 30 seconds). How long to wait for an operation is limited by the caller's `context.Context`.
- **Retries.** Transport failures (network, TLS) are retried `Retries` times (default 2). API errors are never retried.

## Apply, then wait

```go
res, err := c.Apply(ctx, manifest, sdk.ApplyOptions{IdempotencyKey: "shop-" + commitSHA})
if err != nil { ... }
res, err = c.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{})
if err != nil { ... }                       // ctx ended, or an API error
if res.Phase != sdk.PhaseSucceeded { ... }  // Failed or Aborted: see res.Reason and res.Members
```

A complete, compiled example is in `sdk/example_test.go`.

- **`Apply`** returns at once with the rollout operation (`Pending`/`Running`). `Changed=false` means the manifest equals the current revision and no new revision was made.
- **`WaitOperation`** polls until `Succeeded`, `Failed`, or `Aborted`. A failed operation is not a Go error; check `Phase`. When the context ends, the last known result is returned together with the context error, and the operation keeps running on the master. Transport failures while polling are ignored and polling continues.

### Preview, then apply

```go
p, err := c.PreviewApply(ctx, manifest)
for _, x := range p.Changes { fmt.Println(x.Change, x.Kind, x.Name) }
res, err := c.Apply(ctx, manifest, sdk.ApplyOptions{IfRevision: p.Revision, IfNew: p.Revision == 0})
if errors.Is(err, sdk.ErrPrecondition) { ... } // the Box changed: preview again
```

- **`PreviewApply`** records nothing. `Changes` names what differs from the Box's current revision, without values but for the image and the number of replicas.
- **`IfRevision` and `IfNew`** apply the manifest only to what the preview compared it with. A master too old for them is `ErrIncompatible`: it never applies without the condition.
- In the API they are the headers `If-Match: REVISION` and `If-None-Match: *`.

## Changing one workload

Change a single workload directly, without rebuilding the manifest. Each change becomes a new Box revision and runs as a normal operation: follow it with `WaitOperation`, and `kt rollback` still applies.

```go
res, err := c.SetEnv(ctx, "shop", "web", map[string]string{"LOG_LEVEL": "debug"}, sdk.PatchOptions{})
res, err = c.UnsetEnv(ctx, "shop", "web", []string{"LOG_LEVEL"}, sdk.PatchOptions{})
res, err = c.SetImage(ctx, "shop", "web", "registry.lab.example/web:1.4", sdk.PatchOptions{})
res, err = c.Scale(ctx, "shop", "web", 5, sdk.PatchOptions{})
// Any field of the Workload spec, as a JSON merge patch (RFC 7386):
res, err = c.PatchWorkload(ctx, "shop", "web", map[string]any{
	"resources": map[string]any{"limits": map[string]any{"memory": "512Mi"}},
	"files":     nil, // nil removes the field
}, sdk.PatchOptions{IfRevision: 7})
```

- **Instances are replaced gradually** when the change affects what runs in an instance: image, env, files, user, resources, volumes, readiness, init. Replacement follows the workload's rollout policy (default: one extra instance at a time, ready instances never below replicas).
- **Replicas restart nothing**: it only adds or stops instances. The same goes for `scaling`, `rollout`, and `progressDeadline`.
- **No change** (`Changed == false`): no new revision and nothing restarts.
- **Concurrent changes.** `IfRevision` makes the change fail (`ErrPrecondition`) if the Box has moved to another revision. `SetEnv` and `UnsetEnv` use it automatically so variables changed by someone else are not overwritten; retry the call if it fails.
- **A plugin's agent** cannot be changed (`ErrInvalid`). `GetWorkload` names its plugin in `Workload.Plugin`.
- The patch result is validated like a manifest (`ErrInvalid` with `Problems`). A deployer can only change Boxes it is allowed to; system Boxes only by an operator.
- The API: `PATCH /api/v1/boxes/{box}/workloads/{workload}` with a JSON merge patch body, and the optional headers `If-Match: REVISION` and `Idempotency-Key`.

## Edit a Box's manifest

```go
m, err := c.GetManifest(ctx, "shop")      // the desired revision, as YAML
p, err := c.PreviewApply(ctx, edited)     // what the edit would change
res, err := c.Apply(ctx, edited, sdk.ApplyOptions{IfRevision: m.Revision})
```

- **Applying it unchanged changes nothing.** The master checks that before it answers; a Box that it cannot write without losing something is `ErrConflict`.
- **It is written anew** from what the master keeps: comments and layout of the file that was applied are gone. An autoscaled workload has the replicas that were asked for, not the current number.
- **It has the values of `env` and `files`**, but of Secrets and Configs only the references.

## Roll back, restart, delete

```go
res, err := c.Rollback(ctx, "shop", 0, sdk.ActionOptions{})            // 0: the last successful revision
res, err = c.RestartWorkload(ctx, "shop", "web", sdk.ActionOptions{})  // like kt rollout restart
res, err = c.DeleteInstance(ctx, "shop-web-1a2b3c4d", sdk.ActionOptions{})
res, err = c.DeleteBox(ctx, "shop", sdk.ActionOptions{})               // operator only; Volumes stay
op, err := c.AbortOperation(ctx, res.OperationID, "wrong image")
```

- **Each is an operation.** Follow `res.OperationID` with `WaitOperation`, as after `Apply`. A rollback and a restart record a new Box revision.
- **`Rollback` with `ActionOptions.IfRevision`** is made only if the Box is still at that revision. Otherwise it fails with `ErrPrecondition`, and nothing changes. A master too old for it refuses the rollback with `ErrIncompatible`; it never rolls back without the condition. In the API it is the body field `ifRevision`.
- **`DeleteBox` with `ActionOptions.IfRevision`** works the same: it deletes the Box only at that revision, also when it was deleted and applied again meanwhile. In the API it is `POST /api/v1/boxes/{name}/delete` with the body field `ifRevision`, because an older master would ignore a condition on the `DELETE` route.
- **`DeleteInstance`** replaces the instance like a rolling update: the new one is ready before the old one stops (an instance with volumes stops first). For a CronJob run it only stops the run, and a finished run is removed from the CronJob's history. `OperationID` is empty when no new operation started: for a CronJob run, and when an operation already running for the Box does the replacement.
- **`AbortOperation`** fails with `ErrConflict` once the operation has ended, and for a Box delete, which cannot be aborted. A deployer may only abort its own applies.
- **Retries** are safe: like `Apply`, each call sends an idempotency key, random unless `ActionOptions.IdempotencyKey` sets one.

## Migrate an instance

```go
p, err := c.MigrationTargets(ctx, "shop-db-1a2b3c4d")   // changes nothing
for _, t := range p.Targets { fmt.Println(t.Node, t.Reason) } // "" when it can go there
res, err := c.MigrateInstance(ctx, p.Instance, "worker-b", sdk.ActionOptions{})
m, err := c.GetMigration(ctx, res.OperationID)          // m.Stage, m.Volumes[i].SentBytes, m.NewInstance
```

Moves one instance to a node you choose, with its volumes. Operator identity only. `kt` has no command for it.

- **Without volumes** there is no downtime: the new instance is ready before the old one stops.
- **With volumes** the instance is down from the moment it stops until the new one is ready, mostly the time it takes to copy them. There is only one writer at any time: the old instance has stopped and released its volumes before the first byte is sent, and the new one starts only once every copy is complete.
- **It is refused before anything changes** (`ErrConflict`, with the reason) when the node is cordoned, fenced, silent, too small, of another architecture, or already has a volume of that name; when the instance is not ready, is a CronJob run, or is being replaced; and while another operation runs for the Box. The target needs free disk for what the volumes hold, a tenth more, and 1 GiB. What the volumes really hold is measured on the worker before the instance stops.
- **Both workers must have their volumes on Btrfs** and an agent of this version or later. A nested subvolume in a volume is refused, because a snapshot leaves it out.
- **The copy** is a read-only Btrfs snapshot. It goes through the master, because workers do not connect to each other, so the master's network carries it twice. The master stores none of it. Both sides then compute a digest over names, modes, owners, links, extended attributes, and contents. A transfer that is cut, stalls for 10 minutes, or differs is sent again, at most three times.
- **When it fails, or you abort it** (`AbortOperation`), the instance starts again on the old node, with its volumes as they were when it stopped. What the new instance wrote before it was ready is discarded. `Migration.Reason` says what happened and where everything is. Once the new instance is ready, it can no longer be aborted; the old node then deletes its copies.
- **A volume's size limit does not go along**: `MigrationVolume.LimitBytes` tells which to set again on the new node.
- **A lost node.** If the target does not confirm that the new instance stopped, the instance is not started on the old node by itself: two might run. The volumes there are unchanged.

## Draining a node

```go
p, err := c.PreviewDrain(ctx, "worker-a")
for _, w := range p.Workloads {
	for _, i := range w.Instances { fmt.Println(w.Box, w.Workload, i.ID, i.Outcome, i.Reason) }
	if w.Downtime { fmt.Println("no ready instance for a while") }
}
st, err := c.DrainNode(ctx, "worker-a", sdk.DrainOptions{IfVersion: p.Version})
if errors.Is(err, sdk.ErrPrecondition) { ... } // it would do something else now: preview again
st, err = c.GetDrain(ctx, "worker-a")          // until st.Done
```

- **`PreviewDrain` changes nothing.** The master runs the rollout and the scheduler on a copy of its state, so it follows the same rules as the drain: capacity, `maxSurge`, `maxUnavailable`, and volumes.
- **Outcomes.** An instance `moves`, `stays` (its volumes are there, or nothing else has room), `stops` without a replacement, or, for a CronJob run, `finishes` where it is.
- **It assumes that new instances become ready.** `Targets` and `AllocatedAfter` are what to expect, not a promise: when several Boxes want the last free capacity, another one may get it.
- **`IfVersion`** drains only if the outcome is still the one shown: the same instances, Box revisions, ready counts, and downtime. Otherwise it fails with `ErrPrecondition`. While an operation runs for a Box in `Busy`, it fails with `ErrConflict`. Nothing changes in either case. A master too old for it is `ErrIncompatible`: it never drains without the condition. This call is not retried: after a `TransportError`, `GetDrain` tells whether the drain has started.
- **`Done`** means that only instances with volumes are left. `UncordonNode` ends a drain at any time; what has moved does not come back.

## Instances and CronJobs

```go
ins, err := c.ListInstances(ctx)  // every instance, CronJob runs included
cjs, err := c.ListCronJobs(ctx)   // schedule, next run, and recent runs with their outcome
for _, r := range cjs[0].Runs {
	if r.Phase == sdk.RunFailed { log.Printf("%s/%s run %s: %s", cjs[0].Box, cjs[0].Name, r.Instance, r.Reason) }
}
```

- An `Instance` of a finished CronJob run shows the run's outcome as its `Phase`: `Succeeded` or `Failed`.
- `Box.Events` is what happened to a Box, oldest first: its operations with their progress and end, and the last out-of-memory kill of each workload. `Type` says which (`sdk.Event*`), and is `""` when the master is too old.
- `Instance.Reason` (why an instance failed, from `GetBox` and `GetWorkload`), `Instance.IP`, `Instance.Box`, and `Instance.CreatedAt` (from `ListInstances`) are filled when the API reports them.
- `Instance.Usage` has the CPU cores and memory at the worker's last report, and when that was. A value is `nil` when it is not known: not measured yet, not running, or reported more than 30 seconds ago. Do not show it as 0, which means that the instance uses nothing. `Usage` itself is `nil` before the first report, and from an older master.
- `Workload.Requests` and `Workload.Limits` are per replica, as numbers, and 0 when none is set. Without a CPU limit an instance may use every free core. Without a memory limit, its memory request is the cap.
- `Workload.PIDs` is the most processes per replica, and 0 when none is set (then 4096). `Workload.ScalingMode` is the mode in effect, also for a workload that sets none, and `""` when the master does not say.
- A deployer only sees the Boxes it may use.

## Configs

```go
cfg, err := c.GetConfig(ctx, "shop", "settings")
cfg.Data["LOG_LEVEL"] = "debug"
ch, err := c.SetConfig(ctx, "shop", "settings", cfg.Data)
if ch.Rollout != nil { ... } // follow ch.Rollout.OperationID with WaitOperation
```

- **`SetConfig` replaces every key.** The last writer wins: it does not notice a change made since `GetConfig`. To notice it, use `SetConfigAt(ctx, box, name, cfg.Version, data)` and `DeleteConfigAt(ctx, box, name, cfg.Version)`. They fail with `ErrPrecondition` and change nothing when the Config has changed: read it again. With version `""`, `SetConfigAt` only makes a new Config.
- **An older master** gives no `Version`, and both calls fail with `ErrIncompatible` without changing anything.
- **It restarts the workloads that use the Config**, by the usual rollout. `Workload.Configs` names the Configs of a workload, so you can tell beforehand. When another operation runs on the Box, the Config is saved, `Rollout` is `nil`, and `Warning` says that the rollout comes later.
- **`DeleteConfig`** fails with `ErrConflict` while a workload uses the Config.
- **A Config synced by a plugin** has a `Source`. `SetConfig` refuses it with `ErrConflict`.
- `ListConfigs` returns names and keys only. Secret values cannot be read at all.

## Revision history

```go
page, err := c.ListRevisions(ctx, "shop", sdk.RevisionOptions{}) // the newest 50
for page != nil && page.Next != 0 {
	page, err = c.ListRevisions(ctx, "shop", sdk.RevisionOptions{Before: page.Next})
}
```

- Each `Revision` has its time, who made it (`Caller`), how (`Action`), the result of its rollout (`Phase`, `Reason`), and what differs from the revision before (`Changes`).
- `Changes` gives names only. Values are left out, because environment variables and files can hold anything; the image and the number of replicas are the exception.
- `Action` is empty for revisions recorded before Kontiner kept it.

## Lists

`ListBoxes`, `ListWorkloads`, `ListServices`, `ListIngresses`, and `ListVolumes` return what the matching `kt get` shows, for all Boxes at once:

```go
boxes, err := c.ListBoxes(ctx)
for _, b := range boxes {
	if b.Ready < b.Instances { log.Printf("%s: %d of %d ready", b.Name, b.Ready, b.Instances) }
}
```

`GetBox` and `GetWorkload` have the details of one.

## Logs

```go
l, err := c.Logs(ctx, sdk.LogOptions{Box: "shop", Workload: "web", Since: 10 * time.Minute})
for _, x := range l.Lines { fmt.Println(x.Time, x.Instance, x.Stream, x.Text) }
for _, e := range l.Errors { log.Printf("%s on %s: %s", e.Instance, e.Node, e.Message) }
```

- **What to read:** a `Box`, a `Workload` of a `Box`, or one `Instance`. Lines of all its instances come merged, oldest first.
- **Which lines:** the newest `Limit` lines of each instance (default 100, at most 1000), and with `Since` only those newer than that.
- **Check `Errors`.** An instance whose node is down is listed there, and the call still succeeds with the other instances' lines.
- **Recent logs only.** They come from the workers, for instances the cluster still lists. Older history is in Loki ([Observability](observability.md)). There is no streaming call: to follow a log, call `Logs` again with a short `Since`, and skip the lines you have.

## Running commands

```go
r, err := c.Exec(ctx, "shop-web-1a2b3c4d", []string{"ls", "/data"}, sdk.ExecOptions{})
if err == nil { fmt.Printf("exit %d\n%s%s", r.ExitCode, r.Stdout, r.Stderr) }

s, err := c.StartSession(ctx, "shop-web-1a2b3c4d", []string{"sh"}, sdk.SessionOptions{
	Stdin: true, TTY: true, Cols: 80, Rows: 24, Term: "xterm-256color", Stdout: os.Stdout})
if err != nil { ... }
defer s.Close()
go io.Copy(s, os.Stdin)
code, err := s.Wait()
```

- **Operators only**, because a command can read the instance's environment and Secrets. Think twice before you offer it to your own users. The master logs who, where, and the program, but not the arguments.
- **`Exec`** has no input and returns when the command ends, at most 320 KiB of each output. It stops the command at `Timeout`. It is never sent twice, so after a `TransportError` check whether the command ran. The end of `ctx` does not stop it.
- **`StartSession`** streams. `Close`, or the end of `ctx`, stops the command. A session without input or output for 30 minutes ends, and a master has at most 64 at once.
- **An error of `Wait`** means that the command could not run or the connection broke. A command that failed has only an exit code.

`Node.Usage` has the CPU and memory that the whole host uses, its capacity, and the size of its data disk, as of `LastHeartbeat`. Check `Node.Ready` before showing it as current. It is `nil` from an older worker or master.

`Volume.Usage` has what a volume uses and its own limit, where the worker's Btrfs has quotas on ([Volumes](deploy-box.md#1-volumes)). It is `nil` when that is not known. `Unlimited` says that the volume has no limit of its own; the free space of its node still ends it, which is `Node.FreeDiskBytes`.

`CreateVolume` asks a node to create an empty volume, before a Box uses it. It returns at once: `ListVolumes` shows `Creating` until the node has reported it. The master does not look at whether the node is up or has room, and a volume has no size ([Volumes](deploy-box.md#1-volumes)).

The master's optional public listener serves only `ListBoxes` and `ListNodes` of these.

## Plugin kinds

A plugin that owns a kind watches its objects in every Box with `Watch`,
which calls a function with the full list at the start, after each change,
and at least every 25 seconds, and reports each object's status with
`SetObjectStatus`. `ListKinds`, `GetKind`, `ListObjects`, and
`WatchObjects` are the underlying calls. See [Plugin kinds](plugin-kinds.md)
and `Example_watchPluginKind` in `sdk/example_test.go`.

## Idempotency keys

Every `Apply` sends an `Idempotency-Key` header of at most 128 characters.

- **No key from the caller.** The SDK creates a random key and uses it for every retry of that call. A request that reached the master before the connection dropped is not applied twice.
- **Retries across processes.** For retries across processes or CI jobs, pass your own stable key (for example from the commit SHA). The same key with the same manifest returns the same operation. The same key with a different manifest is rejected with `ErrConflict`.
- **Scope.** A key applies per calling identity.

## Errors

API errors have the type `*sdk.APIError` (`Status`, `Code`, `Message`, `Problems`) and match sentinels with `errors.Is`:

| Sentinel | API code | Example |
| --- | --- | --- |
| `ErrInvalid` | `invalid` (400) | invalid manifest; every problem is in `Problems` |
| `ErrUnauthenticated` | `unauthenticated` (401) | no valid client certificate |
| `ErrForbidden` | `forbidden` (403) | a deployer calls `ListNodes`, or a Box outside its permissions |
| `ErrNotFound` | `not_found` (404) | the Box, workload, or operation does not exist |
| `ErrConflict` | `conflict` (409) | another operation is running on the Box, or a key was reused for a different request |
| `ErrPrecondition` | `conflict` (412) | the Box changed since `IfRevision` of `PatchOptions` or `ApplyOptions`, or of `ActionOptions` for a rollback; also matches `ErrConflict` |
| `ErrIncompatible` | `incompatible_version` (409) | incompatible version |

Failures to reach the API have the type `*sdk.TransportError`, returned once the retries run out.
