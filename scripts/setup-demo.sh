#!/usr/bin/env bash
# One-machine Kontiner demo: a master and a worker on this host.
#
#   scripts/setup-demo.sh up        start (or resume) master and worker
#   scripts/setup-demo.sh status    show processes and nodes
#   scripts/setup-demo.sh down      stop worker, its containers, and master
#   scripts/setup-demo.sh purge     down, then delete all demo state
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
#
# The demo uses its own CLI config ($DEMO_DIR/config.json); to use it from
# your shell:  export KONTINER_CONFIG=$DEMO_DIR/config.json
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
K=$root/bin/kontiner
PORT=${PORT:-9443}
DEMO_DIR=${DEMO_DIR:-$HOME/kontiner-demo}
WORKER_DIR=${WORKER_DIR:-/mnt/btrfs/kontiner-demo}
NODE=${NODE:-local}
WORKER_CPU=${WORKER_CPU:-2}
WORKER_MEMORY=${WORKER_MEMORY:-4Gi}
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

build() {
	if [[ ! -x $K ]]; then
		say "building kontiner"
		make -C "$root" build >/dev/null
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

purge() {
	stop_all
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

check
case ${1:-} in
up)
	build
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
	;;
status) status ;;
down) stop_all ;;
purge) purge ;;
*)
	sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
	;;
esac
