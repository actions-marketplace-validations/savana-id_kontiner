# Images from a private registry

How to run Workloads whose images sit in a private registry, such as a private GitHub
Container Registry (ghcr.io) package, a private Docker Hub repository, or your own registry.
Requires Kontiner **v0.1.28 or newer** on the master and on every worker.

## How workers get pull credentials

A worker looks for credentials for the image's registry host in this order:

1. **The Workload's `imagePullSecrets`.** These are Box Secrets. Before each pull, the
   worker asks the master for them, using the instance's assignment. Only the node
   assigned to run the instance gets them, and they are never written to its disk. If
   several are listed, the first one that names the host wins.
2. **The node's own `<data-dir>/registry-auth.json`**, managed with
   `kt worker registry-login`. The agent reads it again on every pull.
3. **None:** the worker pulls anonymously.

Use `imagePullSecrets` for application images: nothing has to be set up on the nodes, and
new workers can pull right away. Use the node file for standalone workers (no master), or
for a registry that every Box on that node should use.

`docker.io`, `index.docker.io`, and `registry-1.docker.io` are the same host.

## Walkthrough: a private ghcr.io package deployed from GitHub Actions

### 1. A token that can only read packages

The cluster needs a long-lived token. The workflow's `GITHUB_TOKEN` and GitHub App tokens
expire within an hour, but a worker pulls again whenever an instance is replaced or
restarts. GitHub can only create a personal access token on github.com (there is no API
or CLI for it):

- *Settings → Developer settings → Personal access tokens → Tokens (classic) → Generate new token*
- Scope: **`read:packages` only**. Set an expiry date and write it down.
- Better: create it on a bot account that has read access to the package, so it isn't
  tied to a person.

Never give the cluster CI's push token or a broad personal token. A token with `repo` or
`write:packages` scopes stored on the cluster could change your code and packages.

### 2. Store it as a Box Secret

On a machine with an operator context:

```sh
printf %s "$GHCR_PULL_TOKEN" > /tmp/ghcr-token        # a file keeps it out of ps and shell history
kt secret set shop ghcr \
  --from-literal registry=ghcr.io \
  --from-literal username=<github-user-or-bot> \
  --from-file password=/tmp/ghcr-token
rm /tmp/ghcr-token
```

The keys are `registry`, `username`, and `password`. To cover several registries with one
Secret, use a Docker config with inline `auths` instead (credential helpers such as
`credsStore` are not supported):

```sh
kt secret set shop registry-creds --from-file config.json=./docker-config.json
```

```json
{"auths": {"ghcr.io": {"username": "bot", "password": "ghp_..."},
           "docker.io": {"auth": "<base64 of user:token>"}}}
```

A Secret can be created before the Box exists.

### 3. Name it in the Workload

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata:
  name: web
spec:
  image: ghcr.io/acme/shop:IMAGE_TAG
  imagePullSecrets:
    - ref: ghcr
  replicas: 1
  resources:
    requests: { cpu: 100m, memory: 96Mi }
```

At most 8 entries per Workload. Each must be a Box-local Secret name.

### 4. Deploy from CI

Nothing changes in the workflow. Use the deploy action at v0.1.28 or newer:

```yaml
env:
  KONTINER_VERSION: v0.1.28
# ...
      - uses: savana-id/kontiner@v0.1.28
        with:
          kontiner-version: ${{ env.KONTINER_VERSION }}
          manifest: deploy/box.yaml
          # server, ca-cert, client-cert, client-key as usual
```

CI pushes the image with its own `GITHUB_TOKEN`, then applies the manifest. The workers
pull with the Box Secret. A complete example is the `shop` Box in the
[demo-kontiner](https://github.com/savana-id/demo-kontiner) repository
(`deploy/box.yaml` and `.github/workflows/deploy.yml`).

## Other registries

| Registry | `registry` key | username / password |
|---|---|---|
| GitHub (ghcr.io) | `ghcr.io` | GitHub user / PAT with `read:packages` |
| Docker Hub | `docker.io` | Docker ID / access token (read-only) |
| GitLab | `registry.gitlab.com` | any name / deploy token with `read_registry` |
| Kontiner's own registry ([setup-worker.md](setup-worker.md#a-private-registry-on-the-worker)) | `registry.lab.example:5000` | a `pull` user from `kt registry user add NAME --role pull` |

Image references must always name the registry host (`docker.io/acme/app:1`, not
`acme/app:1`). Registries are reached over HTTPS only. For a registry with a private CA,
put the CA in `<data-dir>/registry-ca.pem` on each worker.

## Credentials on the node instead

```sh
printf %s "$TOKEN" | sudo kt worker registry-login ghcr.io --username bot --password-stdin
sudo kt worker registry-list               # hosts and user names, never passwords
sudo kt worker registry-logout ghcr.io
```

This writes `<data-dir>/registry-auth.json` (mode 0600). The file can also be written by
hand, in Kontiner's format (`{"registries": {"ghcr.io": {"username": "...", "password": "..."}}}`)
or as a Docker `config.json`. Changes take effect on the next pull, without a restart.
This is the only option on standalone workers: `imagePullSecrets` needs the master.

## Rotating the token

```sh
kt secret set shop ghcr --from-literal registry=ghcr.io --from-literal username=bot --from-file password=/tmp/new-token
```

Changing a pull Secret does **not** roll the Workload out. Running instances keep running,
and the next pull uses the new token. Revoke the old token on GitHub only after the new
Secret is stored.

## Making an existing public image private

Order matters. A running instance doesn't notice the change, but the next pull fails:
after a deploy, a replaced instance, or a worker or agent restart.

1. Upgrade the master, then every worker, to v0.1.28 or newer ([upgrade.md](upgrade.md)).
   An older master rejects `imagePullSecrets`, and an older worker ignores it.
2. Create the pull Secret (`kt secret set ...`).
3. Add `imagePullSecrets` to the Workload and deploy. With a public image this changes
   nothing yet. Bump `KONTINER_VERSION` and the action tag in the workflow at the same time.
4. Only then make the package private on GitHub.

## Troubleshooting

**The instance never starts; the reason says `image pull secret NAME not available`.**
The Secret doesn't exist in that Box yet: `kt get secrets --box BOX`. The instance waits
and retries every 2 seconds, so creating the Secret is enough.

**The instance fails with `imagePullSecrets NAME: a pull Secret needs key config.json, or keys registry, username, and password`.**
The Secret has other key names. Set it again with the keys above.

**The instance keeps being replaced, and the worker shows `pull: resolve ...: UNAUTHORIZED: authentication required`.**
No credentials matched the host, or the token can't read the package. Check:
- the Workload lists the Secret: `kt describe workload web --box shop` shows `imagePullSecrets`;
- the Secret's `registry` matches the host in `image:` exactly (`ghcr.io`, not `https://ghcr.io/v2`);
- the token has `read:packages` and has not expired, and its account can see the package;
- the master and worker run v0.1.28 or newer (`kt get nodes`, column VERSION).

The failure is written to the instance's log on the worker:
`sudo sh -c 'tail /var/lib/kontiner/instances/<instance-id>/logs/*'`.

**`kt apply` returns `another operation is in progress (409)` while instances fail to pull.**
The controller's repair operation keeps retrying with the old spec. Find it with
`kt describe box BOX` (*Last operation*), stop it with `kt operation abort ID`, and apply
the fixed manifest.

**A CI deploy fails with `internal error (500 internal)` and leaves an operation `Pending`.**
This is not a credentials problem: the master timed out. Check the load on the master
host (`uptime`, `free -h`, `master/etcd.log` showing `apply request took too long`).
Once it responds again, abort the stuck operation (`kt operation abort ID`) and re-run the
deploy job.

## Security notes

- Pull Secrets are encrypted in the master's store like every Box Secret. Operators and
  deployers of the Box can overwrite them but never read their values from the API.
- An image already in a worker's cache, and pinned by digest, can be started by any Box
  on that node without asking the registry again. Tags are always resolved against the
  registry, with credentials.
- Use one read-only token per cluster, or per Box, with an expiry date, so a leaked token
  can't push images.
