#!/usr/bin/env bash
# A simulated Kontiner lab for end-to-end tests of apply, the CLI, and the
# GitHub Action, on any Linux machine or GitHub runner, without root or runc.
#
# The control plane is real (`kontiner master serve` with its CA, mTLS API,
# operations, and rollout controller). Two worker agents and the ingress
# agent are simulated with curl against the real worker API: they enroll with
# a token and CSR, report status, and report every assigned instance as Ready
# (or Failed for images tagged :bad), and acknowledge each ingress generation.
#
#   scripts/lab-sim.sh start DIR KONTINER_BINARY [PORT]   # writes DIR/lab.env
#   scripts/lab-sim.sh stop DIR
#
# DIR/lab.env sets KONTINER_LAB_SERVER, and DIR/ci (deployer, scoped to Box
# hello as a production CI identity should be) and DIR/ops
# (operator) hold ca.crt, client.crt, client.key.
set -euo pipefail

cmd=${1:?usage: lab-sim.sh start|stop DIR [KONTINER] [PORT]}
dir=${2:?usage: lab-sim.sh start|stop DIR [KONTINER] [PORT]}

stop() {
	[[ -f $dir/pids ]] || return 0
	while read -r pid; do kill "$pid" 2>/dev/null || true; done < "$dir/pids"
	rm -f "$dir/pids"
}

if [[ $cmd == stop ]]; then
	stop
	exit 0
fi
[[ $cmd == start ]] || { echo "lab-sim: unknown command $cmd" >&2; exit 2; }

k=$(realpath "${3:?usage: lab-sim.sh start DIR KONTINER [PORT]}")
port=${4:-18443}
url=https://127.0.0.1:$port
mkdir -p "$dir"
dir=$(realpath "$dir")
cd "$dir"
export KONTINER_CONFIG=$dir/config.json

"$k" master init --data-dir data >/dev/null
"$k" master user create lab-operator --role operator --out ops --data-dir data >/dev/null
"$k" master user create github-ci --role deployer --valid-for 24h --box hello --out ci --data-dir data >/dev/null
"$k" master serve --data-dir data --listen "127.0.0.1:$port" --advertise 127.0.0.1 --reconcile-interval 300ms > serve.log 2>&1 &
echo $! > pids
for _ in $(seq 1 100); do grep -q listening serve.log && break; sleep 0.1; done
grep -q listening serve.log || { cat serve.log >&2; stop; exit 1; }

ver=$("$k" version)
enroll() {
	local n=$1 token
	token=$("$k" node token create --ttl 5m --data-dir data | awk '/^enrollment token/ {print $NF}')
	openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$n" \
		-keyout "$n.key" -out "$n.csr" 2>/dev/null
	python3 -c 'import json,sys; print(json.dumps({"token":sys.argv[1],"name":sys.argv[2],"csr":open(sys.argv[2]+".csr").read(),"agentVersion":sys.argv[3],"arch":"amd64","allocatable":{"cpuMillis":2000,"memBytes":4<<30}}))' "$token" "$n" "$ver" |
		curl -fsS --cacert ops/ca.crt -X POST "$url/api/v1/enroll" -d @- |
		python3 -c 'import json,sys; print(json.load(sys.stdin)["certificate"])' > "$n.crt"
}
worker() {
	local n=$1 ip=$2 tls=(--cacert ops/ca.crt --cert "$1.crt" --key "$1.key")
	while true; do
		curl -sS "${tls[@]}" -X POST "$url/api/v1/nodes/$n/status" \
			-d "{\"agentVersion\":\"$ver\",\"address\":\"$ip\",\"freeDiskBytes\":50000000000}" >/dev/null || true
		curl -sS "${tls[@]}" "$url/api/v1/nodes/$n/assignments" | python3 -c '
import json, sys
d = json.load(sys.stdin); out = []
for a in d["items"]:
    bad = a["image"].endswith(":bad")
    ph = "Stopped" if a.get("stop") else ("Failed" if bad else "Ready")
    out.append({"instanceID": a["instanceID"], "placementGeneration": a["placementGeneration"],
                "phase": ph, "ready": ph == "Ready", "reason": "exit code 1" if bad else "",
                "volumesUnmounted": ph == "Stopped"})
print(json.dumps({"fenceEpoch": d["fenceEpoch"], "instances": out}))' 2>/dev/null |
			curl -sS "${tls[@]}" -X POST "$url/api/v1/nodes/$n/instances" -d @- >/dev/null || true
		sleep 0.3
	done
}
ingress() {
	local tls=(--cacert ops/ca.crt --cert w1.crt --key w1.key) g
	while true; do
		g=$(curl -sS "${tls[@]}" "$url/api/v1/ingress/config" | python3 -c 'import json,sys; print(json.load(sys.stdin)["generation"])' 2>/dev/null) &&
			curl -sS "${tls[@]}" -X POST "$url/api/v1/ingress/ack" -d "{\"generation\":$g}" >/dev/null || true
		sleep 0.5
	done
}
enroll w1
enroll w2
worker w1 10.0.0.1 > /dev/null 2>&1 &
echo $! >> pids
worker w2 10.0.0.2 > /dev/null 2>&1 &
echo $! >> pids
ingress > /dev/null 2>&1 &
echo $! >> pids
"$k" context add lab --server "$url" --credentials ops >/dev/null

echo "KONTINER_LAB_SERVER=$url" > lab.env
echo "lab-sim: master $url, workers w1 w2, deployer credentials in $dir/ci"
