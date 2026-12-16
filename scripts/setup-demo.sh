#!/usr/bin/env bash
# One-machine Kontiner demo: a master and a worker on this host.
#
#   scripts/setup-demo.sh up        start (or resume) master and worker
#   scripts/setup-demo.sh tour      deploy the Redis sample Box, showing each kt command
#   scripts/setup-demo.sh monitoring  install Loki, Prometheus, and Grafana (kt setup monitoring)
#   scripts/setup-demo.sh vault     start Vault dev TLS, install the operator, and verify secret env
#   scripts/setup-demo.sh postgres  deploy PostgreSQL and run the replication check
#   scripts/setup-demo.sh postgres-check  insert on the primary and read from the standby
#   scripts/setup-demo.sh network   deploy box1 (foo, bar) and box2 (der, dor), then test
#                                   connections from inside: same Box allowed, cross-Box blocked
#   scripts/setup-demo.sh status    show processes and nodes
#   scripts/setup-demo.sh restart   rebuild, purge, then up: a fresh demo
#   scripts/setup-demo.sh down      stop worker, its containers, and master
#   scripts/setup-demo.sh purge     down, then delete all demo state
#                                   and its network (internal IP, NodePort, firewall)
#
# Run as your normal user; sudo is used only for the worker. Settings
# (environment variables):
#   PORT=9443                         master API port
#   DEMO_DIR=~/kontiner-demo          master state, credentials, logs, CLI config
#   WORKER_DIR=/mnt/btrfs/kontiner-demo   worker data (should be on Btrfs)
#   NODE=local                        worker node name
#   SYSTEM_WORKER=1                   reserve the local worker for system Boxes
#                                     (fresh monitoring/Vault-only demo defaults to 1)
#   SYSTEM_WORKER=0                   share one regular worker across all demo Boxes
#   ADVERTISE=localhost,127.0.0.1,<first IP>   names/IPs in the API certificate
#   WORKER_CPU=2 WORKER_MEMORY=4Gi    what the worker offers to workloads
#   ALLOW_NON_BTRFS=1                 lab only: worker data not on Btrfs
#   INSTALL_PATH=/usr/local/bin/kt    where up/restart install the CLI
#                                     (empty: do not install)
#   REDIS=1                           up/restart: deploy Redis and run the tour
#   POSTGRES=1                        run the PostgreSQL demo (defaults to up with no subcommand)
#   NETWORK=1                         up/restart: run the network isolation demo
#   MONITORING=1                      up/restart: kt setup monitoring
#   VAULT_DEMO=1                      up/restart: run the Vault demo
#   VAULT_DEMO_PORT=18200             Vault dev TLS port on the Kontiner bridge
#   VAULT_DEMO_API_URL=https://IP:9443  master URL reachable from the operator
#
# The demo uses its own CLI config ($DEMO_DIR/config.json); to use it from
# your shell:  export KONTINER_CONFIG=$DEMO_DIR/config.json
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
K=$root/bin/kt
PORT=${PORT:-9443}
DEMO_DIR=${DEMO_DIR:-$HOME/kontiner-demo}
WORKER_DIR=${WORKER_DIR:-/mnt/btrfs/kontiner-demo}
NODE=${NODE:-local}
WORKER_CPU=${WORKER_CPU:-2}
WORKER_MEMORY=${WORKER_MEMORY:-4Gi}
INSTALL_PATH=${INSTALL_PATH-/usr/local/bin/kt}
ip=$(hostname -I 2>/dev/null | awk '{print $1}')
ADVERTISE=${ADVERTISE:-localhost,127.0.0.1${ip:+,$ip}}

M=$DEMO_DIR/master
vault_dir=$DEMO_DIR/vault
export KONTINER_CONFIG=$DEMO_DIR/config.json
server=https://127.0.0.1:$PORT

say() { printf '\033[1m==> %s\033[0m\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
alive() { [[ -f $1 ]] && kill -0 "$(cat "$1")" 2>/dev/null; }
alive_root() { [[ -f $1 ]] && sudo kill -0 "$(cat "$1")" 2>/dev/null; }

check() {
	[[ $(id -u) != 0 ]] || die "run as your normal user, not root (sudo is used where needed)"
	[[ -n $WORKER_DIR && $WORKER_DIR != / && -n $DEMO_DIR && $DEMO_DIR != / ]] || die "WORKER_DIR and DEMO_DIR must be set"
	command -v sudo >/dev/null || die "sudo is required for the worker"
}

# build compiles bin/kt from the current source and installs it as
# the kt on PATH, so the CLI never lags behind the master and worker.
build() {
	say "building kt"
	make -C "$root" build >/dev/null
	if [[ -n $INSTALL_PATH ]] && ! cmp -s "$K" "$INSTALL_PATH"; then
		say "installing $INSTALL_PATH"
		sudo install -m 0755 "$K" "$INSTALL_PATH"
	fi
}

start_master() {
	mkdir -p "$DEMO_DIR"
	if alive "$DEMO_DIR/master.pid"; then
		say "master already running (pid $(cat "$DEMO_DIR/master.pid"))"
		return
	fi
	if ss -ltn "sport = :$PORT" | grep -q LISTEN; then
		die "port $PORT is in use (sudo ss -ltnp 'sport = :$PORT' shows by whom); choose another: PORT=9444 $0 up"
	fi
	if [[ ! -d $M/master/pki ]]; then
		say "initializing master in $M"
		"$K" master init --data-dir "$M" >/dev/null
	fi
	say "starting master API on :$PORT (advertise $ADVERTISE)"
	nohup "$K" master serve --data-dir "$M" --listen ":$PORT" --advertise "$ADVERTISE" \
		> "$DEMO_DIR/master.log" 2>&1 &
	echo $! > "$DEMO_DIR/master.pid"
	for _ in $(seq 50); do
		grep -q 'listening' "$DEMO_DIR/master.log" 2>/dev/null && break
		alive "$DEMO_DIR/master.pid" || { cat "$DEMO_DIR/master.log" >&2; die "master exited"; }
		sleep 0.2
	done
	grep -q 'listening' "$DEMO_DIR/master.log" || die "master did not start; see $DEMO_DIR/master.log"

	if [[ ! -f $DEMO_DIR/alice/client.crt ]]; then
		"$K" master user create alice --role operator --data-dir "$M" --out "$DEMO_DIR/alice" >/dev/null
	fi
	"$K" context add demo --server "$server" --credentials "$DEMO_DIR/alice" --use >/dev/null
}

configure_worker_mode() {
	local joined_name= worker_mode=${SYSTEM_WORKER:-}
	case "$worker_mode" in
		""|0|1) ;;
		*) die "SYSTEM_WORKER must be 0 or 1" ;;
	esac
	if [[ $1 != restart ]] && sudo test -f "$WORKER_DIR/cluster.json"; then
		# kt writes this field in cluster.json on every successful join.
		joined_name=$(sudo sed -nE 's/.*"nodeName"[[:space:]]*:[[:space:]]*"([a-z0-9.-]+)".*/\1/p' "$WORKER_DIR/cluster.json")
		[[ $joined_name =~ ^[a-z0-9][a-z0-9.-]*$ ]] || die "cannot read worker identity in $WORKER_DIR"
	fi
	if [[ -z $worker_mode ]]; then
		worker_mode=0
		if [[ $joined_name == master-worker-node ]] ||
			[[ -z $joined_name && ${REDIS:-0} != 1 && ${POSTGRES:-0} != 1 && ${NETWORK:-0} != 1 && ( ${MONITORING:-0} == 1 || ${VAULT_DEMO:-0} == 1 ) ]]; then
			worker_mode=1
		fi
	fi
	if [[ $worker_mode == 1 ]]; then
		if [[ ${REDIS:-0} == 1 || ${POSTGRES:-0} == 1 || ${NETWORK:-0} == 1 ]]; then
			die "master-worker-node runs system Boxes; Redis/PostgreSQL/network need a regular worker. Start a fresh demo (deletes demo state): SYSTEM_WORKER=0 $0 restart"
		fi
		if [[ -n $joined_name && $joined_name != master-worker-node ]]; then
			die "worker data belongs to $joined_name; use fresh demo and worker directories for a dedicated system worker"
		fi
		NODE=master-worker-node
	elif [[ $joined_name == master-worker-node || $NODE == master-worker-node ]]; then
		die "master-worker-node requires SYSTEM_WORKER=1; use fresh demo and worker directories for a regular worker"
	elif [[ -n $joined_name ]]; then
		NODE=$joined_name
	fi
}

start_worker() {
	sudo -v # ask for the password once, before anything runs in the background
	sudo mkdir -p "$WORKER_DIR"
	if alive_root "$DEMO_DIR/worker.pid"; then
		say "worker already running (pid $(cat "$DEMO_DIR/worker.pid"))"
		return
	fi
	local joined=0 extra=()
	[[ ${ALLOW_NON_BTRFS:-} == 1 ]] && extra=(--allow-non-btrfs)
	if sudo test -f "$WORKER_DIR/cluster.json"; then
		joined=1
	else
		say "worker preflight"
		if ! sudo "$K" worker preflight --data-dir "$WORKER_DIR"; then
			[[ ${ALLOW_NON_BTRFS:-} == 1 ]] || die "preflight failed; fix the findings above (or ALLOW_NON_BTRFS=1 for a lab without Btrfs)"
		fi
	fi
	if [[ $NODE == master-worker-node ]]; then
		sudo "$K" master join-system-worker --data-dir "$M" --worker-data-dir "$WORKER_DIR" \
			--server "$server" --cpu "$WORKER_CPU" --memory "$WORKER_MEMORY"
	elif [[ $joined == 0 ]]; then
		say "joining worker $NODE"
		local out token fp
		out=$("$K" node token create --ttl 10m --data-dir "$M")
		token=$(awk '/^enrollment token/ {print $NF}' <<<"$out")
		fp=$(awk '/^cluster CA:/ {print $3}' <<<"$out")
		[[ -n $token && -n $fp ]] || die "could not read the enrollment token"
		sudo "$K" node join --server "$server" --token "$token" --ca-sha256 "$fp" \
			--name "$NODE" --data-dir "$WORKER_DIR" --cpu "$WORKER_CPU" --memory "$WORKER_MEMORY" >/dev/null
	fi
	say "starting worker $NODE ($WORKER_DIR)"
	# The shell, not root, writes the log, so it stays yours.
	sudo nohup "$K" worker run --data-dir "$WORKER_DIR" "${extra[@]}" > "$DEMO_DIR/worker.log" 2>&1 &
	echo $! > "$DEMO_DIR/worker.pid"
	for _ in $(seq 60); do
		"$K" get nodes 2>/dev/null | awk -v n="$NODE" '$1 == n && $2 == "Ready" {f=1} END {exit !f}' && return
		alive_root "$DEMO_DIR/worker.pid" || { tail -20 "$DEMO_DIR/worker.log" >&2; die "worker exited"; }
		sleep 0.5
	done
	die "worker did not become Ready; see $DEMO_DIR/worker.log"
}

stop_all() {
	if alive_root "$DEMO_DIR/worker.pid"; then
		say "stopping worker agent"
		sudo kill "$(cat "$DEMO_DIR/worker.pid")" || true
		for _ in $(seq 50); do alive_root "$DEMO_DIR/worker.pid" || break; sleep 0.2; done
		if alive_root "$DEMO_DIR/worker.pid"; then
			die "worker is still running; retry after it stops"
		fi
	fi
	rm -f "$DEMO_DIR/worker.pid"
	# The agent keeps containers on exit by design; the demo removes them.
	local r id containers
	for r in "$WORKER_DIR/runc" "$WORKER_DIR/bootstrap/runc"; do
		sudo test -d "$r" || continue
		containers=$(sudo runc --root "$r" list -q) || die "could not list containers in $r"
		for id in $containers; do
			say "removing container $id"
			sudo runc --root "$r" delete --force "$id" || die "could not remove container $id"
		done
	done
	if alive "$DEMO_DIR/master.pid"; then
		say "stopping master"
		kill "$(cat "$DEMO_DIR/master.pid")" || true
	fi
	rm -f "$DEMO_DIR/master.pid"
	if alive "$vault_dir/vault.pid"; then
		say "stopping Vault dev server"
		kill "$(cat "$vault_dir/vault.pid")" || true
		for _ in $(seq 50); do alive "$vault_dir/vault.pid" || break; sleep 0.2; done
	fi
	rm -f "$vault_dir/vault.pid"
	unmount_demo_material
}

# Direct runc deletion skips the executor's normal tmpfs cleanup.
unmount_demo_material() {
	local material fs
	if ! sudo test -d "$WORKER_DIR/instances"; then
		return 0
	fi
	sudo find "$WORKER_DIR/instances" -mindepth 2 -maxdepth 2 -type d -name material -print0 |
		while IFS= read -r -d '' material; do
			fs=$(sudo findmnt -rn -o FSTYPE --mountpoint "$material") || continue
			[[ $fs == tmpfs ]] || die "unexpected filesystem at $material ($fs)"
			say "unmounting $material"
			sudo umount -- "$material" || die "could not unmount $material"
		done
}

# remove_network undoes what the worker set up for the instance network:
# the bridge, the firewall tables, routes to other workers, Docker exceptions.
remove_network() {
	if ip link show kontiner0 >/dev/null 2>&1; then
		say "removing the instance network (kontiner0, nft tables inet/bridge kontiner)"
		sudo ip link del kontiner0 || true
	fi
	sudo nft delete table inet kontiner 2>/dev/null || true
	sudo nft delete table bridge kontiner 2>/dev/null || true
	sudo ip route flush proto 201 2>/dev/null || true
	if sudo iptables -n -L DOCKER-USER >/dev/null 2>&1; then
		for d in -s -d; do
			while sudo iptables -D DOCKER-USER "$d" 10.88.0.0/16 -j ACCEPT 2>/dev/null; do :; done
		done
	fi
}

purge() {
	stop_all
	remove_network
	if sudo test -d "$WORKER_DIR"; then
		say "deleting $WORKER_DIR"
		# Volumes are Btrfs subvolumes: delete them (deepest first) before the tree.
		if command -v btrfs >/dev/null; then
			sudo find "$WORKER_DIR" -xdev -depth -type d -inum 256 2>/dev/null |
				while read -r sv; do [[ $sv == "$WORKER_DIR" ]] || sudo btrfs subvolume delete "$sv" >/dev/null || true; done
		fi
		sudo rm -rf --one-file-system -- "$WORKER_DIR"
	fi
	say "deleting $DEMO_DIR"
	rm -rf "$DEMO_DIR"
}

status() {
	alive "$DEMO_DIR/master.pid" && echo "master: running (pid $(cat "$DEMO_DIR/master.pid"), $server)" || echo "master: stopped"
	alive_root "$DEMO_DIR/worker.pid" && echo "worker: running (pid $(cat "$DEMO_DIR/worker.pid"), $WORKER_DIR)" || echo "worker: stopped"
	if [[ -d $vault_dir ]]; then
		alive "$vault_dir/vault.pid" && echo "Vault dev: running (pid $(cat "$vault_dir/vault.pid"))" || echo "Vault dev: stopped"
	fi
	alive "$DEMO_DIR/master.pid" && "$K" get nodes || true
}

# show prints a kt command as you would type it, then runs it with the
# freshly built binary.
show() {
	shift # "kt": there for the call to read like the command
	printf '\n\033[1;36m$ kt %s\033[0m\n' "$*"
	"$K" "$@"
}

# monitoring installs the monitoring Box. Prometheus reaches the master on
# the host's first IP, which is in the API certificate (ADVERTISE).
monitoring() {
	say "monitoring: Loki, Prometheus, and Grafana as the monitoring Box (first install pulls three images)"
	if [[ -n $ip ]]; then
		show kt setup monitoring --master-url "https://$ip:$PORT"
	else
		show kt setup monitoring
	fi
}

# The dev root token is used only by the host-side provisioner. The operator
# authenticates to Vault with the mTLS identity issued for its system Box.
start_demo_vault() {
	local gateway=$1 port=$2
	if ! alive "$vault_dir/vault.pid"; then
		if ss -Hltn "sport = :$port" | grep -q .; then
			die "Vault dev port $port is in use; choose another with VAULT_DEMO_PORT"
		fi
		say "starting a temporary Vault dev server on the Kontiner bridge ($gateway:$port)"
		[[ -s $vault_dir/admin-token ]] || openssl rand -hex 32 > "$vault_dir/admin-token"
		VAULT_DEV_ROOT_TOKEN_ID=$(cat "$vault_dir/admin-token") nohup vault server \
			-dev -dev-tls -dev-no-store-token -dev-tls-cert-dir="$vault_dir" \
			-dev-listen-address="$gateway:$port" -dev-tls-san="$gateway" \
			> /dev/null 2> "$vault_dir/vault.log" &
		echo $! > "$vault_dir/vault.pid"
	fi
	for _ in $(seq 50); do
		if [[ -s $VAULT_CACERT ]] && vault status >/dev/null 2>&1; then
			return
		fi
		alive "$vault_dir/vault.pid" || die "Vault exited; see $vault_dir/vault.log"
		sleep 0.2
	done
	die "Vault did not become ready at $VAULT_ADDR; see $vault_dir/vault.log"
}

provision_demo_vault() {
	local role=$1
	local VAULT_TOKEN
	VAULT_TOKEN=$(cat "$vault_dir/admin-token")
	export VAULT_TOKEN
	if ! vault auth list -format=json | jq -e '.["cert/"].type == "cert"' >/dev/null; then
		vault auth enable cert >/dev/null
	fi
	vault policy write kontiner-demo-read - >/dev/null <<'EOF'
path "secret/data/kontiner/vault-demo/*" {
  capabilities = ["read"]
}
EOF
	vault write "auth/cert/certs/$role" \
		certificate=@"$M/master/pki/ca.crt" allowed_common_names="box:$role" \
		token_policies=kontiner-demo-read token_no_default_policy=true \
		token_ttl=2m token_max_ttl=5m >/dev/null
	vault kv put -mount=secret kontiner/vault-demo/app \
		DEMO_MESSAGE=hello-from-vault DEMO_REGION=lab >/dev/null
}

vault_demo() (
	umask 077
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	local dep
	for dep in vault docker jq openssl; do
		command -v "$dep" >/dev/null || die "$dep is required for the Vault demo"
	done
	local gateway port=${VAULT_DEMO_PORT:-18200} api_url=${VAULT_DEMO_API_URL:-}
	[[ $port =~ ^[1-9][0-9]{0,4}$ ]] && (( port > 1023 && port <= 65535 )) || die "VAULT_DEMO_PORT must be between 1024 and 65535"
	if [[ -z $api_url ]]; then
		[[ -n $ip ]] || die "set VAULT_DEMO_API_URL to the master HTTPS URL reachable by workloads"
		api_url=https://$ip:$PORT
	fi
	for _ in $(seq 50); do
		gateway=$(ip -o -4 addr show dev kontiner0 2>/dev/null | awk 'NR == 1 {split($4, addr, "/"); print addr[1]}') || true
		[[ -z $gateway ]] || break
		sleep 0.2
	done
	[[ -n $gateway ]] || die "worker network is missing an IPv4 address on kontiner0"
	mkdir -p "$vault_dir"
	export VAULT_ADDR="https://$gateway:$port" VAULT_CACERT="$vault_dir/vault-ca.pem"
	export NO_PROXY="$gateway${NO_PROXY:+,$NO_PROXY}" no_proxy="$gateway${no_proxy:+,$no_proxy}"

	local name=external-secret-operator-vault tag=localhost/kontiner/external-secret-operator-vault:demo
	local package="$root/plugins/$name" descriptor="$vault_dir/$name.json"
	local build_dir digest role
	build_dir=$(mktemp -d "$vault_dir/image.XXXXXX")
	trap 'rm -rf -- "$build_dir"' EXIT
	say "building the Vault operator image and importing it into the worker cache"
	docker build -f "$package/Containerfile" -t "$tag" "$root"
	docker save -o "$build_dir/operator.tar" "$tag"
	digest=$(sudo "$K" image import --data-dir "$WORKER_DIR" "$build_dir/operator.tar")
	jq --arg image "${tag%:*}@$digest" '.image = $image' "$package/descriptor.json" > "$descriptor"
	cp "$package/manifest.yaml.tmpl" "$vault_dir/"

	start_demo_vault "$gateway" "$port"
	local setup_args=(--box vault-demo --descriptor "$descriptor"
		--api-url "$api_url" --vault-addr "$VAULT_ADDR" --vault-ca "$VAULT_CACERT" --vault-mount secret)
	role=$("$K" setup external-secret-operator-vault "${setup_args[@]}" --print | awk -F '"' '/^metadata:/ && !seen++ {print $2}')
	[[ $role == plugin-vault-vault-demo ]] || die "could not read the operator Box identity"
	say "configuring cert auth and a read-only Vault role for box:$role"
	provision_demo_vault "$role"
	show kt setup external-secret-operator-vault "${setup_args[@]}" --timeout 3m
	show kt apply -f "$root/scripts/samples/vault-demo.yaml" --wait --timeout 4m
	show kt get secrets --box vault-demo
	say "workload readiness verified both Vault environment variables"
)

postgres_demo() (
	umask 077
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	local dep
	for dep in flock jq openssl; do
		command -v "$dep" >/dev/null || die "$dep is required for the PostgreSQL demo"
	done
	exec 9> "$DEMO_DIR/postgres-demo.lock"
	flock -n 9 || die "the PostgreSQL demo is already being set up"

	local boxes workloads secrets volumes creds
	boxes=$("$K" get boxes --output json)
	if jq -e 'any(.[]; .name == "postgres-ha")' <<< "$boxes" >/dev/null; then
		say "using the existing PostgreSQL Box"
		show kt get instances --box postgres-ha
		workloads=$("$K" get workloads --box postgres-ha --output json)
		if ! jq -e 'any(.[]; .name == "pg-primary" and .replicas > 0) and any(.[]; .name == "pg-standby" and .replicas > 0)' \
			<<< "$workloads" >/dev/null; then
			say "the write/read check requires both original PostgreSQL workloads; skipping it"
			return
		fi
		postgres_check
		return
	fi
	secrets=$("$K" get secret --box postgres-ha --output json)
	if jq -e 'any(.[]; .name == "pg-credentials")' <<< "$secrets" >/dev/null; then
		jq -e 'any(.[]; .name == "pg-credentials" and (.keys | index("admin_password") != null and index("replication_password") != null))' \
			<<< "$secrets" >/dev/null || die "pg-credentials must contain admin_password and replication_password"
	else
		volumes=$("$K" get volumes --output json)
		if jq -e 'any(.[]; .name == "pg-primary-data" or .name == "pg-standby-data")' <<< "$volumes" >/dev/null; then
			die "PostgreSQL demo volumes already exist; restore or provision the matching pg-credentials before starting the Box"
		fi
		creds=$(mktemp -d)
		trap 'rm -rf -- "$creds"' EXIT
		openssl rand -hex 32 > "$creds/admin"
		openssl rand -hex 32 > "$creds/replication"
		say "creating pg-credentials in Box postgres-ha"
		"$K" secret set postgres-ha pg-credentials --from-file "admin_password=$creds/admin" \
			--from-file "replication_password=$creds/replication" >/dev/null
		rm -rf -- "$creds"
		trap - EXIT
	fi

	show kt apply -f "$root/scripts/samples/postgres-active-passive.yaml" --wait
	postgres_check
	show kt get instances --box postgres-ha
)

postgres_psql() {
	local id=$1
	shift
	sudo runc --root "$WORKER_DIR/runc" exec --user 999:999 "$id" \
		psql -XAtq -v ON_ERROR_STOP=1 -U postgres -d postgres "$@"
}

postgres_check() (
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	command -v jq >/dev/null || die "jq is required for the PostgreSQL check"
	sudo -v
	umask 077
	postgres_replication_check 2>&1 | tee -a -- "$DEMO_DIR/postgres-check.log"
)

postgres_replication_check() {
	say "waiting for WAL streaming on the local standby"
	local instances primary standby streaming=
	for _ in $(seq 90); do
		instances=$("$K" get instances --box postgres-ha --output json)
		primary=$(jq -r --arg node "$NODE" '[.[] | select(.node == $node and .workload == "pg-primary" and .ready and (.stopping != true))][0].id // empty' <<< "$instances")
		standby=$(jq -r --arg node "$NODE" '[.[] | select(.node == $node and .workload == "pg-standby" and .ready and (.stopping != true))][0].id // empty' <<< "$instances")
		if [[ -n $primary && -n $standby ]] && streaming=$(postgres_psql "$standby" \
			-c "SELECT pg_is_in_recovery() AND EXISTS (SELECT 1 FROM pg_stat_wal_receiver WHERE status = 'streaming');" 2>/dev/null) && [[ $streaming == t ]]; then
			break
		fi
		sleep 2
	done
	[[ $streaming == t ]] || die "could not verify WAL streaming on $NODE; run this check with both original PostgreSQL workloads active"

	local create_sql insert_sql select_sql inserted replicated row_id
	create_sql='CREATE TABLE IF NOT EXISTS public.kontiner_replication_demo (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, message text NOT NULL);'
	insert_sql="INSERT INTO public.kontiner_replication_demo (message) VALUES ('hello-from-primary') RETURNING id, message;"
	printf '\n[pg-primary] SQL\n%s\n%s\n' "$create_sql" "$insert_sql"
	inserted=$(postgres_psql "$primary" -c "$create_sql" -c "$insert_sql")
	row_id=${inserted%%|*}
	[[ $row_id =~ ^[0-9]+$ && $inserted == "$row_id|hello-from-primary" ]] || die "could not read the row inserted on pg-primary"
	printf '[pg-primary] Result\nid | message\n%s\n' "${inserted/|/ | }"

	select_sql="SELECT id, message FROM public.kontiner_replication_demo WHERE id = $row_id AND pg_is_in_recovery();"
	printf '\n[pg-standby] SQL\n%s\n' "$select_sql"
	for _ in $(seq 30); do
		if replicated=$(postgres_psql "$standby" -c "$select_sql" 2>/dev/null) && [[ $replicated == "$inserted" ]]; then
			printf '[pg-standby] Result\nid | message\n%s\n' "${replicated/|/ | }"
			return
		fi
		sleep 2
	done
	die "row $row_id was committed on pg-primary but was not visible on pg-standby within 60 seconds"
}

# network_demo deploys two Boxes, box1 (foo, bar) and box2 (der, dor), and
# checks from inside their instances that a Box reaches its own workloads by
# name and internal IP, and reaches neither the names nor the IPs of the other.
network_demo() (
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	command -v jq >/dev/null || die "jq is required for the network demo"
	# box1/box2 are application Boxes: they need a worker other than
	# master-worker-node, which runs system Boxes only.
	if ! "$K" get nodes --output json | jq -e 'any(.[]; .name != "master-worker-node")' >/dev/null; then
		die "this demo's only worker is master-worker-node, which runs system Boxes only, so box1/box2 cannot be placed.
Start a fresh demo with a regular worker (deletes the current demo state):
  SYSTEM_WORKER=0 NETWORK=1 $0 restart"
	fi
	say "network: two Boxes, box1 (foo, bar) and box2 (der, dor); each workload answers HTTP on :8080 with its name"
	show kt apply -f "$root/scripts/samples/network-box1.yaml" --wait
	show kt apply -f "$root/scripts/samples/network-box2.yaml" --wait
	show kt get instances --box box1
	show kt get instances --box box2
	network_check
)

# net_instance prints "ID IP" of a ready instance of a workload.
net_instance() {
	"$K" get instances --box "$1" --output json | jq -r --arg w "$2" \
		'first(.[] | select(.workload == $w and .ready and (.stopping != true) and (.ip // "") != "")) | "\(.id) \(.ip)"'
}

# net_get runs wget inside instance $1 against http://$2:8080/ with kt exec.
# busybox wget has no connect timeout, so the container's own timeout bounds
# it: a dropped connection reports "timed out" instead of hanging.
net_get() {
	local out rc=0
	out=$("$K" exec --timeout 15s "$1" -- timeout 5 wget -q -O - "http://$2:8080/" 2>&1) || rc=$?
	case $rc in
	0) printf '%s' "$out" ;;
	124 | 143) printf 'timed out after 5s%s' "${out:+: $out}"; return 1 ;;
	*) printf 'exit %s%s' "$rc" "${out:+: $out}"; return 1 ;;
	esac
}

network_check() {
	local w id addr
	local -A ids=() ips=()
	for w in box1/foo box1/bar box2/der box2/dor; do
		id= addr=
		read -r id addr < <(net_instance "${w%/*}" "${w#*/}") || true
		[[ -n $id && -n $addr ]] || die "no ready instance of ${w#*/} in ${w%/*}"
		ids[${w#*/}]=$id ips[${w#*/}]=$addr
	done

	local failed=0 passed=0
	# allowed FROM TARGET WANT: same Box, must answer WANT (DNS may lag a moment).
	allowed() {
		local out= i
		printf '\033[1;36m$ kt exec %s -- wget -qO- http://%s:8080/\033[0m   # [%s] same Box: allowed\n' "${ids[$1]}" "$2" "$1"
		for i in 1 2 3; do
			out=$(net_get "${ids[$1]}" "$2") && [[ $out == "$3" ]] && break
			sleep 1
		done
		if [[ $out == "$3" ]]; then
			echo "  ok: answered \"$out\""
			passed=$((passed + 1))
		else
			echo "  FAIL: expected \"$3\", got: ${out:-no output}"
			failed=$((failed + 1))
		fi
	}
	# blocked FROM TARGET: another Box, must not answer.
	blocked() {
		local out
		printf '\033[1;36m$ kt exec %s -- wget -qO- http://%s:8080/\033[0m   # [%s] other Box: must be blocked\n' "${ids[$1]}" "$2" "$1"
		if out=$(net_get "${ids[$1]}" "$2"); then
			echo "  FAIL: reached it, answered \"$out\""
			failed=$((failed + 1))
		else
			echo "  ok: blocked (${out:-no answer})"
			passed=$((passed + 1))
		fi
	}

	say "inside box1: foo and bar reach each other"
	allowed foo bar bar
	allowed foo bar.box1 bar
	allowed bar "${ips[foo]}" foo
	say "inside box2: der and dor reach each other"
	allowed der dor dor
	allowed dor "${ips[der]}" der
	say "across Boxes: names do not resolve and internal IPs do not answer"
	blocked foo der
	blocked foo der.box2
	blocked foo "${ips[der]}"
	blocked bar "${ips[dor]}"
	blocked der bar
	blocked der "${ips[foo]}"
	blocked dor "${ips[bar]}"

	echo
	if ((failed > 0)); then
		die "network isolation: $failed of $((passed + failed)) checks failed (see 'sudo nft list ruleset')"
	fi
	say "network isolation: all $passed checks passed"
	cat <<EOF

Clean up:  kt delete bx box1 --wait ; kt delete bx box2 --wait
Rerun the checks:  $0 network
EOF
}

# tour deploys the Redis sample Box and walks through the everyday
# commands: apply, operations, get, describe, and logs.
tour() {
	local sample=scripts/samples/redis.yaml id
	cd "$root"
	say "tour: deploy the Redis sample Box ($sample)"
	show kt get nodes
	show kt apply -f "$sample" --dry-run
	show kt apply -f "$sample" --wait
	show kt get operations
	show kt get boxes
	show kt get workloads
	show kt get volumes
	show kt get instances
	show kt get services
	show kt describe box redis
	id=$("$K" get instances | awk '$2 == "redis" && $3 == "redis" {print $1; exit}')
	network_tour
	sleep 1 # give Redis a moment to write its startup lines
	# A log failure (say, a worker that is not reporting) is shown, not fatal.
	show kt logs redis --limit 10 || true
	show kt logs wk redis --limit 5 || true
	[[ -z $id ]] || show kt logs ins "$id" --limit 5 || true
	cat <<EOF

Try next (with KONTINER_CONFIG=$KONTINER_CONFIG):
  redis-cli -h 127.0.0.1 -p 30379 ping   Redis through its NodePort
  kt get instances --output json
  kt rollback box redis --wait     re-apply the last successful revision
  kt delete box redis --wait       remove the Box; volume redis-data is kept
EOF
}

# redis_ping sends PING to host:port and prints the reply: with redis-cli
# when installed, else over bash's /dev/tcp.
redis_ping() {
	if command -v redis-cli >/dev/null; then
		timeout 3 redis-cli -h "$1" -p "$2" ping
	else
		timeout 3 bash -c 'exec 3<>/dev/tcp/$1/$2 && printf "PING\r\n" >&3 && head -c 7 <&3 | tr -d "\r+"' _ "$1" "$2"
	fi
}

# network_tour shows the Redis instance's network from the host: its
# internal IP, the NodePort that exposes it, and the firewall that keeps the
# host (and other Boxes) off the internal IP.
network_tour() {
	local ipaddr port
	ipaddr=$("$K" get instances | awk '$2 == "redis" && $3 == "redis" && $6 ~ /^10\./ {print $6; exit}')
	port=$("$K" get services | awk '$1 == "redis" && $2 == "redis" {for (i = 3; i <= NF; i++) if ($i ~ /^3[0-2][0-9][0-9][0-9]$/) {print $i; exit}}')
	say "network: Redis has internal IP ${ipaddr:-?}, exposed on NodePort ${port:-?}"
	echo "Only instances in Box redis reach ${ipaddr:-the internal IP} (or the name \`redis\`); other Boxes and this host do not."
	if [[ -n $port ]]; then
		printf '\n\033[1;36m$ redis-cli -h 127.0.0.1 -p %s ping\033[0m   # NodePort: open from the host\n' "$port"
		# The worker opens the port on its next poll of the master: retry briefly.
		local i
		for i in 1 2 3 4 5 6; do
			redis_ping 127.0.0.1 "$port" 2>/dev/null && break
			[[ $i == 6 ]] && echo "(no answer: is the worker's NodePort proxy running? see $DEMO_DIR/worker.log)"
			sleep 1
		done
	fi
	if [[ -n $ipaddr ]]; then
		printf '\n\033[1;36m$ redis-cli -h %s -p 6379 ping\033[0m   # internal IP: blocked from the host\n' "$ipaddr"
		if redis_ping "$ipaddr" 6379 2>/dev/null; then
			echo "UNEXPECTED: the host reached the internal IP; check 'sudo nft list table inet kontiner'"
		else
			echo "blocked (timed out), as intended"
		fi
	fi
}

check
if [[ $# == 0 && ${POSTGRES:-0} == 1 ]]; then
	set -- up
fi
case ${1:-} in
up | restart)
	configure_worker_mode "$1"
	build # before stopping anything: a failed build leaves the demo running
	[[ $1 == restart ]] && purge
	start_master
	start_worker
	echo
	status
	cat <<EOF

Kontiner demo is up. Use it from this shell with:
  export KONTINER_CONFIG=$KONTINER_CONFIG
  $K get nodes
  $K apply -f hello.yaml --wait
Logs: $DEMO_DIR/master.log, $DEMO_DIR/worker.log
Stop: $0 down    (state kept; "up" resumes)   Delete everything: $0 purge
EOF
	[[ ${MONITORING:-0} != 1 ]] || monitoring
	[[ ${VAULT_DEMO:-0} != 1 ]] || vault_demo
	[[ ${POSTGRES:-0} != 1 ]] || postgres_demo
	[[ ${NETWORK:-0} != 1 ]] || network_demo
	[[ ${REDIS:-0} != 1 ]] || tour
	;;
tour) tour ;;
monitoring) monitoring ;;
vault) vault_demo ;;
postgres) postgres_demo ;;
postgres-check) postgres_check ;;
network) network_demo ;;
status) status ;;
down) stop_all ;;
purge) purge ;;
*)
	sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
	;;
esac
