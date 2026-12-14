#!/usr/bin/env bash
# One-machine Kontiner demo: a master and a worker on this host.
#
#   scripts/setup-demo.sh up        start (or resume) master and worker, then tour
#   scripts/setup-demo.sh tour      deploy the Redis sample Box, showing each kt command
#   scripts/setup-demo.sh monitoring  install Loki, Prometheus, and Grafana (kt setup-monitoring)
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
#   ADVERTISE=localhost,127.0.0.1,<first IP>   names/IPs in the API certificate
#   WORKER_CPU=2 WORKER_MEMORY=4Gi    what the worker offers to workloads
#   ALLOW_NON_BTRFS=1                 lab only: worker data not on Btrfs
#   INSTALL_PATH=/usr/local/bin/kt    where up/restart install the CLI
#                                     (empty: do not install)
#   TOUR=0                            up/restart: skip the Redis tour
#   MONITORING=1                      up/restart: kt setup-monitoring before the tour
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

start_worker() {
	sudo -v # ask for the password once, before anything runs in the background
	sudo mkdir -p "$WORKER_DIR"
	if alive_root "$DEMO_DIR/worker.pid"; then
		say "worker already running (pid $(cat "$DEMO_DIR/worker.pid"))"
		return
	fi
	local extra=()
	[[ ${ALLOW_NON_BTRFS:-} == 1 ]] && extra=(--allow-non-btrfs)
	if ! sudo test -f "$WORKER_DIR/cluster.json"; then
		say "worker preflight"
		if ! sudo "$K" worker preflight --data-dir "$WORKER_DIR"; then
			[[ ${ALLOW_NON_BTRFS:-} == 1 ]] || die "preflight failed; fix the findings above (or ALLOW_NON_BTRFS=1 for a lab without Btrfs)"
		fi
		say "joining worker $NODE"
		local out token fp
		out=$("$K" node token create --ttl 10m --data-dir "$M")
		token=$(awk '/^enrollment token/ {print $NF}' <<<"$out")
		fp=$(awk '/^cluster CA:/ {print $3}' <<<"$out")
		[[ -n $token && -n $fp ]] || die "could not read the enrollment token"
		sudo "$K" node join --server "$server" --token "$token" --ca-sha256 "$fp" \
			--name "$NODE" --data-dir "$WORKER_DIR" --cpu "$WORKER_CPU" --memory "$WORKER_MEMORY" >/dev/null
	fi
	say "starting worker agent ($WORKER_DIR)"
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
	fi
	rm -f "$DEMO_DIR/worker.pid"
	# The agent keeps containers on exit by design; the demo removes them.
	local r id
	for r in "$WORKER_DIR/runc" "$WORKER_DIR/bootstrap/runc"; do
		sudo test -d "$r" || continue
		for id in $(sudo runc --root "$r" list -q 2>/dev/null); do
			say "removing container $id"
			sudo runc --root "$r" delete --force "$id" || true
		done
	done
	if alive "$DEMO_DIR/master.pid"; then
		say "stopping master"
		kill "$(cat "$DEMO_DIR/master.pid")" || true
	fi
	rm -f "$DEMO_DIR/master.pid"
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
		sudo rm -rf "$WORKER_DIR"
	fi
	say "deleting $DEMO_DIR"
	rm -rf "$DEMO_DIR"
}

status() {
	alive "$DEMO_DIR/master.pid" && echo "master: running (pid $(cat "$DEMO_DIR/master.pid"), $server)" || echo "master: stopped"
	alive_root "$DEMO_DIR/worker.pid" && echo "worker: running (pid $(cat "$DEMO_DIR/worker.pid"), $WORKER_DIR)" || echo "worker: stopped"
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
		show kt setup-monitoring --master-url "https://$ip:$PORT"
	else
		show kt setup-monitoring
	fi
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
case ${1:-} in
up | restart)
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
	[[ ${TOUR:-1} == 0 ]] || tour
	;;
tour) tour ;;
monitoring) monitoring ;;
status) status ;;
down) stop_all ;;
purge) purge ;;
*)
	sed -n '2,11p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
	;;
esac
