# uptime: a sample plugin with a central operator and a per-Box agent

This plugin provides the kind `UptimeCheck` (`uptime.example.io/v1`) and
shows both parts a plugin that provides kinds can have
([Plugin kinds](../../docs/plugin-kinds.md)). One binary runs as either part:

| Part | Command | Where | What it does |
| --- | --- | --- | --- |
| Per-Box agent | `uptime agent` | `uptime-agent` in each Box with at least one `UptimeCheck` | Probes each check's URL from inside the Box and reports the result as the check's status |
| Central operator | `uptime operator` | Box `plugin-uptime` | Reads every check and its status every 15s; serves a summary page on `/` and Prometheus metrics on `/metrics` (port 8080, Service `uptime`) |

The agent has to run inside the Box: Box isolation keeps `http://web:8080`
out of reach of anything outside the Box, the central operator included.

## Use it in a Box

```yaml
apiVersion: uptime.example.io/v1
kind: UptimeCheck
metadata: {name: web}
spec:
  url: http://web:8080/healthz   # required, http or https
  every: 30s                     # default 30s, at least 1s
  timeout: 5s                    # default 5s, no longer than every
```

List it among the Box's members (`{kind: UptimeCheck, name: web}`). The
complete Box is in [example-box.yaml](example-box.yaml). When the Box is
applied, the master adds the workload `uptime-agent` to it, and removes it
when the Box no longer has any `UptimeCheck`.

```sh
kt get uptimechecks                  # every check, its revision and last report
kt get objects UptimeCheck -b notes  # one Box's checks
kt get wl -b notes                   # shows uptime-agent next to the Box's own workloads
```

The status a check gets:

```json
{"up": true, "code": 200, "latencyMs": 4, "checkedAt": "2026-12-16T09:00:00Z", "lastFailure": "2026-12-16T08:41:30Z"}
```

`up` means a 2xx or 3xx answer within the timeout. Redirects are not
followed.

## Metrics

```
uptime_check_up{box="notes",check="web"} 1
uptime_check_latency_seconds{box="notes",check="web"} 0.004
```

## Build and install

```sh
podman build -f plugins/uptime/Containerfile -t registry.example.net/kontiner/uptime:v0.1.0 .
podman push registry.example.net/kontiner/uptime:v0.1.0
# put the pushed digest in descriptor.json's "image", then:
kt setup uptime --descriptor plugins/uptime/descriptor.json --api-url https://master.internal:9433
```

The installer registers the kind, then the plugin with its agent, then
applies `plugin-uptime`. Installing a new version rolls the agents in every
Box. To remove the plugin, delete the `UptimeCheck` objects from the Boxes,
then run `DELETE /api/v1/plugins/uptime`, `DELETE /api/v1/kinds/UptimeCheck`,
and `kt delete box plugin-uptime`.

## Files

| File | Purpose |
| --- | --- |
| `descriptor.json` | Name, version, image, the kind and its schema, and the two parts |
| `operator.yaml.tmpl` | The operator's Box, with `apiAccess: {scope: objects}` |
| `agent.yaml.tmpl` | The agent: one Workload document |
| `agent.go`, `operator.go` | The two parts |
