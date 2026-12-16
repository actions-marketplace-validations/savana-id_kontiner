# Plugin kinds

A plugin can add its own kind of document to Kontiner, similar to a
Kubernetes CustomResourceDefinition. Users then list objects of that kind as
members of their Boxes, next to their Workloads and Services. The plugin
watches those objects across every Box, acts on them, and reports a status
that `kt get` shows.

Kontiner stores the objects, checks them against the kind's schema when a
Box is applied, and tells the owning plugin when they change. It does not
act on them itself.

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
  | The plugin that owns the kind | ❌ | every Box | ✅ |
  | Any other plugin | ❌ | ❌ | ❌ |

## Writing a plugin that provides kinds

### 1. Declare the kinds in the descriptor

A descriptor with `kinds` describes a cluster-wide plugin: one installation,
in the Box `boxPrefix` (or `plugin-NAME`), owning those kinds in every Box.

```json
{
  "name": "backup",
  "version": "v0.1.0",
  "apiVersion": "v1",
  "image": "registry.example.net/plugins/backup@sha256:...",
  "manifest": "manifest.yaml.tmpl",
  "inputs": {},
  "kinds": [
    {
      "kind": "Backup",
      "group": "backup.example.io",
      "version": "v1",
      "schema": {
        "type": "object",
        "required": ["volume"],
        "additionalProperties": false,
        "properties": {
          "volume": {"type": "string", "pattern": "^[a-z0-9-]+$"},
          "keep":   {"type": "integer", "minimum": 1, "maximum": 365}
        }
      }
    }
  ]
}
```

### 2. Give the plugin's Box API access with scope `objects`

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
  replicas: 1
  scaling: {mode: manual}          # a controller runs as one instance
  resources: {requests: {cpu: 25m, memory: 32Mi}}
  env: [{name: KONTINER_API_URL, value: {{ quote .APIURL }}}]
```

The installer requires exactly one replica and `scaling: {mode: manual}`.

### 3. Install it

```sh
kt setup backup --descriptor backup.json --api-url https://master.internal:9433
```

The installer registers each kind with the plugin's Box as owner, then
applies the Box. Running it again with a new version updates the kinds. A
new schema is refused while existing objects would break it. Before you
remove a plugin, delete its objects, then remove its kinds with
`DELETE /api/v1/kinds/KIND`. A kind with objects cannot be removed.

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
| `PUT /api/v1/kinds/KIND/objects/BOX/NAME/status` | owner plugin, operator | `{"status": {...}, "observedRevision": N}` |
