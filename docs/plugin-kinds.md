# Plugin kinds

A plugin can add its own kind of document to Kontiner, similar to a
Kubernetes CustomResourceDefinition. Users then list objects of that kind as
members of their Boxes, next to their Workloads and Services. The plugin
watches those objects across every Box, acts on them, and reports a status
that `kt get` shows.

Kontiner stores the objects, checks them against the kind's schema when a
Box is applied, and tells the owning plugin when they change. It does not
act on them itself.

## Two parts: a central operator and a per-Box agent

A plugin that provides kinds has up to two parts, both declared in its
descriptor. It needs at least one.

| | Central operator (`operator`) | Per-Box agent (`boxAgent`) |
| --- | --- | --- |
| How many | One, in the plugin's Box (`plugin-NAME`) | One in each Box that has at least one object of the plugin's kinds; none when no Box has any |
| Created by | The installer, like any plugin Box | The master: it adds the agent to a Box when the Box's first object appears, and removes it with the last object or with the Box |
| Runs in | The plugin's Box | The user's Box: its network, DNS, isolation, and logs |
| Sees objects | In every Box | In its own Box only |
| Reports status | For any object of its kinds | For its own Box's objects |
| Use it for | Cluster-wide work: summaries, metrics, external systems, shared credentials | Work that must happen inside the Box, such as reaching the Box's Services, which Box isolation hides from everything outside |

For example, an uptime checker: each Box's agent checks the URLs of the
`UptimeCheck` objects in its Box (only something inside the Box can reach
`http://web:8080`) and reports up or down as their status. The central
operator reads every check's status and serves one cluster-wide page and
Prometheus metrics. The working sample is in
[plugins/uptime](../plugins/uptime/README.md).

### The per-Box agent

- **Name:** `NAME-agent` (for the plugin `uptime`, the workload
  `uptime-agent`). A Box cannot have its own workload with that name.
- **Shape:** the descriptor's `boxAgent.manifest` is one Workload document.
  The installer renders it with the plugin's inputs and digest-pinned image
  and registers it with the master, which adds it to each Box that needs it.
  It runs one replica with `scaling: {mode: manual}`, and has no volumes or
  Secrets for now.
- **Environment:** the master sets `KONTINER_BOX` (the Box it serves) and
  `KONTINER_PLUGIN` (the plugin's name) in the agent.
- **Lifecycle:** the agent is part of the Box's desired state, so it appears
  in `kt get wl -b BOX` and `kt describe box`, rolls out with the Box's
  revisions, and is deleted with the Box. When a Box's objects or the
  plugin change (a new version, or the plugin is removed), the master
  records a new revision of each affected Box. A Box with an operation in
  progress is updated once that operation ends.
- **A stuck agent:** replace its instance with `kt delete instance ID`
  (`kt get instances` lists the IDs). The new instance is ready before the old
  one stops, and the agent's configuration and the Box's other instances stay
  as they are. This needs an operator, or a deployer that may use the Box.
  Nobody can change or restart the agent workload itself. The plugin's own Box,
  `plugin-NAME`, is a system Box: there, only an operator may replace an
  instance.
- **API access:** only the agent workload of the Box gets an API identity,
  not the Box's other workloads. With it, the agent can watch and report
  status for its plugin's kinds in its own Box, and nothing else.

## Example

A backup plugin registers the kind `Backup` in the group `backup.example.io`.
A user adds a backup to the `notes` Box:

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: notes}
spec:
  members:
    - {kind: Workload, name: web}
    - {kind: Backup, name: nightly}     # a plugin kind is a member like any other
---
apiVersion: backup.example.io/v1        # GROUP/VERSION of the kind
kind: Backup
metadata: {name: nightly}
spec:
  volume: notes-data
  keep: 7
```

```sh
kt apply -f notes.yaml        # refused if Backup is not registered or the spec breaks its schema
kt get kinds                  # registered kinds: KIND, APIVERSION, OWNER
kt get backups                # every Backup the caller may see (also: kt get objects Backup -b notes)
```

```
BOX    NAME     REVISION  STATUS                                   REPORTED
notes  nightly  4         {"lastRun":"2026-12-16T02:00:00Z","ok":true}  3m
```

## Rules

- **The kind's name** starts with an uppercase letter and is not a built-in
  kind (Box, Workload, Service, Ingress, CronJob, ExternalSecret, Volume).
  Kind names are unique across the cluster, whatever their group.
- **The group** is a DNS name with at least one dot, outside `kontiner.io`.
  **The version** looks like `v1`, `v1alpha1`, or `v2beta1`.
- **Objects belong to a Box.** They are applied, rolled back, and deleted
  with it. Deleting the Box deletes its objects and their statuses, and the
  plugin sees them disappear.
- **The schema** is JSON Schema, limited to `type`, `properties`,
  `required`, `additionalProperties`, `items`, `enum`, `const`, `minimum`,
  `maximum`, `minLength`, `maxLength`, `pattern`, `minItems`, `maxItems`,
  and `description`. A schema with any other keyword is refused, so a rule
  is never silently skipped. Without a schema, any mapping is accepted.
- **Limits:** a spec is at most 64 KiB, a status at most 16 KiB.
- **Who can do what:**

  | Caller | Register or delete kinds | Read objects | Report status |
  | --- | --- | --- | --- |
  | Operator | ✅ | every Box | ✅ |
  | Deployer | ❌ | the Boxes it may use | ❌ |
  | The plugin's central operator | ❌ | every Box | ✅ |
  | The plugin's agent in a Box | ❌ | that Box | that Box |
  | Any other plugin | ❌ | ❌ | ❌ |

## Writing a plugin that provides kinds

### 1. Declare the kinds and the parts in the descriptor

```json
{
  "name": "uptime",
  "version": "v0.1.0",
  "apiVersion": "v1",
  "image": "registry.example.net/plugins/uptime@sha256:...",
  "inputs": {},
  "kinds": [
    {
      "kind": "UptimeCheck",
      "group": "uptime.example.io",
      "version": "v1",
      "schema": {
        "type": "object",
        "required": ["url"],
        "additionalProperties": false,
        "properties": {
          "url":     {"type": "string", "pattern": "^https?://"},
          "every":   {"type": "string"},
          "timeout": {"type": "string"}
        }
      }
    }
  ],
  "operator": {"manifest": "operator.yaml.tmpl"},
  "boxAgent": {"manifest": "agent.yaml.tmpl"}
}
```

The plugin's Box is `boxPrefix` (or `plugin-NAME`). It owns the kinds even
when the plugin has no central operator.

### 2. Write the manifests

The central operator is a Box, with API access scope `objects`:

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: {{ quote .Box }}}
spec:
  members: [{kind: Workload, name: operator}]
  apiAccess: {scope: objects}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: operator}
spec:
  image: {{ quote .Image }}
  args: [operator]
  replicas: 1
  scaling: {mode: manual}          # a controller runs as one instance
  resources: {requests: {cpu: 25m, memory: 32Mi}}
  env: [{name: KONTINER_API_URL, value: {{ quote .APIURL }}}]
```

The per-Box agent is one Workload document:

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: agent}
spec:
  image: {{ quote .Image }}
  args: [agent]
  replicas: 1
  scaling: {mode: manual}
  resources: {requests: {cpu: 10m, memory: 16Mi}}
  env: [{name: KONTINER_API_URL, value: {{ quote .APIURL }}}]
```

### 3. Install it

```sh
kt setup uptime --descriptor uptime.json --api-url https://master.internal:9433
```

The installer registers each kind with the plugin's Box as owner, registers
the plugin and its agent template, then applies the operator's Box.
Running it again with a new version updates all of them, and the master
rolls the agents in every Box to the new version. A new schema is refused
while existing objects would break it. Before you remove a plugin, delete
its objects, then remove it with `DELETE /api/v1/plugins/NAME` and its kinds
with `DELETE /api/v1/kinds/KIND`. Neither can be removed while objects
exist.

### 4. Watch and report status

The plugin uses the [Go SDK](sdk.md) with the identity the worker mounts in
its instance:

```go
c, err := sdk.InCluster()
if err != nil {
	log.Fatal(err)
}
err = c.Watch(ctx, "Backup", func(list *sdk.ObjectList) error {
	for _, o := range list.Items {
		var spec struct{ Volume string }
		_ = o.DecodeSpec(&spec)
		// ... make the backup of o.Box match spec ...
		_ = c.SetObjectStatus(ctx, "Backup", o.Box, o.Name, map[string]any{"ok": true}, o.Revision)
	}
	// ... and undo what belongs to objects no longer listed.
	return nil
})
```

An agent runs the same loop. The master limits it to its own Box's
objects, so its list only ever holds them.

`Watch` hands over the **full list** of the kind's objects every time: once
at the start, right after any change, and at least every 25 seconds. Write
the callback to make the world match the list, and it stays correct after
a plugin restart, a lost connection, or several changes arriving together.

## How changes reach the plugin

`GET /api/v1/kinds/KIND/objects?since=VERSION&wait=25s` is a long poll. The
master answers as soon as an object of the kind is added, changed, or
removed in any Box, or after `wait` (at most 25s) with `"changed": false`.
Every answer carries the full list and the new `version`, which the next
call passes as `since`.

| Step | Delay |
| --- | --- |
| `kt apply` records the Box revision and bumps the kind's version | immediate |
| The plugin's waiting request returns | milliseconds |

A change to another member of the Box (an image, a Service) does not wake
the watchers of a kind. A status report does not either.

## API

| Method and path | Who | What |
| --- | --- | --- |
| `GET /api/v1/kinds` | operator, deployer, plugin | List kinds |
| `GET /api/v1/kinds/KIND` | operator, deployer, plugin | One kind, with its schema |
| `PUT /api/v1/kinds/KIND` | operator | Register or update: `{"group", "version", "owner", "schema"}` |
| `DELETE /api/v1/kinds/KIND` | operator | Remove a kind no object uses |
| `GET /api/v1/kinds/KIND/objects[?box=B][&since=V&wait=D]` | see the table above | List, or wait for a change |
| `PUT /api/v1/kinds/KIND/objects/BOX/NAME/status` | owner plugin, its agent in BOX, operator | `{"status": {...}, "observedRevision": N}` |
| `GET /api/v1/plugins` | operator, deployer | Registered plugins with kinds and an agent |
| `PUT /api/v1/plugins/NAME` | operator | Register or update: `{"box", "version", "kinds", "agent"}` (`agent` is a Workload spec) |
| `DELETE /api/v1/plugins/NAME` | operator | Remove a plugin no object uses |
