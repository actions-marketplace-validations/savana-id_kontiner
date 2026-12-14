#!/usr/bin/env bash
# End-to-end test of the kontiner-deploy composite action without GitHub:
# release artifacts from scripts/dist.sh served from a local mirror, a
# simulated lab cluster (scripts/lab-sim.sh: real master, simulated agents),
# and the composite steps run by scripts/run-composite.py.
#
# Usage: scripts/test-action.sh [PORT]
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
port=${1:-18461}
work=$(mktemp -d)
cleanup() {
	"$root/scripts/lab-sim.sh" stop "$work/lab" || true
	chmod -R u+w "$work" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; [[ -f $work/lab/serve.log ]] && tail -5 "$work/lab/serve.log" >&2; exit 1; }
pass() { echo "ok   $*"; }
field() { tail -1 "$1" | python3 -c 'import json,sys; d=json.load(sys.stdin); v=d; [v:=v[k] for k in sys.argv[1].split(".")]; print(v if v is not None else "")' "$2"; }

case $(uname -m) in x86_64 | amd64) arch=amd64 ;; aarch64 | arm64) arch=arm64 ;; *) fail "unsupported host $(uname -m)" ;; esac
cd "$root"
version=v0.0.0-ci
scripts/dist.sh "$version" "$work/mirror" >/dev/null
scripts/lab-sim.sh start "$work/lab" "$work/mirror/kontiner-linux-$arch" "$port" >/dev/null
# shellcheck disable=SC1091
source "$work/lab/lab.env"
cp examples/github-actions/box.yaml "$work/box.yaml"
grep -q 'image: registry.lab.example/hello:1.0$' "$work/box.yaml" ||
	fail "examples/github-actions/box.yaml was modified (expected image hello:1.0): restore it before running this suite"
unset GH_TOKEN GITHUB_TOKEN KONTINER_CONFIG 2>/dev/null || true
export KONTINER_TRUSTED_FILE_MIRROR=true
# No run may leave binaries behind in RUNNER_TEMP.
clean_temp() { [[ -z $(find "$work/$1/runner-temp" -maxdepth 1 -name 'kontiner-deploy.*') ]] || fail "$1: binaries left in RUNNER_TEMP"; }

run() { # name [input=value ...]
	local name=$1
	shift
	mkdir -p "$work/$name"
	cp "$work/box.yaml" "$work/$name/box.yaml"
	python3 -I scripts/run-composite.py actions/kontiner-deploy "$work/$name" \
		kontiner-version="$version" download-url="file://$work/mirror" manifest=box.yaml \
		server="$KONTINER_LAB_SERVER" ca-cert=@"$work/lab/ci/ca.crt" \
		client-cert=@"$work/lab/ci/client.crt" client-key=@"$work/lab/ci/client.key" \
		timeout=60s "$@" > "$work/$name.log" 2>&1 || true
}

# 1. Deploy the example Box as the CI deployer.
run deploy
log=$work/deploy.log
[[ $(field "$log" exit) == 0 ]] || { cat "$log"; fail "deploy exit"; }
[[ $(field "$log" outputs.status) == Succeeded ]] || fail "status $(field "$log" outputs.status)"
[[ $(field "$log" outputs.box) == hello ]] || fail "box output"
[[ $(field "$log" outputs.timed-out) == false ]] || fail "timed-out output"
op=$(field "$log" outputs.operation-id)
[[ -n $op ]] || fail "no operation id"
grep -q "verified against SHA256SUMS of $version" "$log" || fail "setup did not report verification"
grep -q "| Workload | hello | Succeeded" "$work/deploy/summary.md" || fail "summary: $(cat "$work/deploy/summary.md")"
! grep -q "PRIVATE KEY" "$log" || fail "private key printed in the log"
[[ -z $(find "$work/deploy/runner-temp" -name client.key) ]] || fail "credentials left in RUNNER_TEMP"
clean_temp deploy
pass "deploy succeeded: operation $op, outputs and job summary set, no key, credentials, or binaries left"

# 2. A failing rollout fails the step with the official phase.
sed -i 's|hello:1.0|hello:bad|' "$work/box.yaml"
run failed
log=$work/failed.log
[[ $(field "$log" exit) == 1 && $(field "$log" failedStep) == deploy ]] || fail "failed deploy exit: $(tail -1 "$log")"
[[ $(field "$log" outputs.status) == Failed ]] || fail "status $(field "$log" outputs.status)"
grep -q "::error::Box hello: operation .* Failed" "$log" || fail "no error annotation: $(cat "$log")"
clean_temp failed
pass "failed rollout: step fails, status=Failed, operation $(field "$log" outputs.operation-id)"

# 3. A timed-out wait returns the operation ID; the operation goes on.
sed -i 's|hello:bad|hello:2.0|' "$work/box.yaml"
run timeout timeout=1ms
log=$work/timeout.log
[[ $(field "$log" exit) == 1 ]] || fail "timeout exit: $(tail -1 "$log")"
[[ $(field "$log" outputs.timed-out) == true && $(field "$log" outputs.status) == Running ]] || fail "timeout outputs: $(tail -1 "$log")"
top=$(field "$log" outputs.operation-id)
[[ -n $top ]] || fail "timeout without operation id"
KONTINER_CONFIG=$work/lab/config.json "$work/mirror/kontiner-linux-$arch" operation wait "$top" --context lab --timeout 60s >/dev/null ||
	fail "operation $top did not finish after the timeout"
pass "timeout: status=Running, timed-out=true, operation $top kept running and succeeded"

# 4. A tampered binary is refused before anything runs.
cp -r "$work/mirror" "$work/tampered"
printf 'x' >> "$work/tampered/kontiner-deploy-linux-$arch"
run tamper-run download-url="file://$work/tampered"
log=$work/tamper-run.log
[[ $(field "$log" exit) == 1 && $(field "$log" failedStep) == setup ]] || fail "tampered: $(tail -1 "$log")"
grep -q "checksum mismatch for kontiner-deploy-linux-$arch" "$log" || fail "tampered message: $(cat "$log")"
clean_temp tamper-run
pass "tampered kontiner-deploy refused in setup; deploy step never ran"

# 5. kontiner-version must be an explicit release.
for bad in latest "" 1.2; do
	run "version-${bad:-empty}" kontiner-version="$bad"
	log=$work/version-${bad:-empty}.log
	[[ $(field "$log" failedStep) == setup ]] || fail "kontiner-version '$bad' accepted"
	grep -q "must be an explicit release" "$log" || fail "kontiner-version message"
done
pass "kontiner-version latest, empty, 1.2 refused"

# 6. Missing credentials are refused by the action itself.
run nocreds client-key=
log=$work/nocreds.log
[[ $(field "$log" failedStep) == deploy && $(field "$log" outputs.status) == Error ]] || fail "missing key: $(tail -1 "$log")"
grep -q "must be set together" "$log" || fail "missing key message"
pass "incomplete credentials refused"

# 7. The CI identity is scoped to Box hello: another Box is refused by the API.
cp "$work/box.yaml" "$work/box.hello"
sed -i '0,/name: hello$/s//name: other/' "$work/box.yaml"
run scoped
mv "$work/box.hello" "$work/box.yaml"
log=$work/scoped.log
[[ $(field "$log" failedStep) == deploy && $(field "$log" outputs.status) == Error ]] || fail "out-of-scope Box: $(tail -1 "$log")"
grep -q "may only use Box(es) hello, not other" "$log" || fail "scope message: $(cat "$log")"
pass "deployer scoped to Box hello cannot apply Box other"

# 8. Mirrors: file:// needs explicit trust; plain http is refused.
KONTINER_TRUSTED_FILE_MIRROR= run untrusted
grep -q "set env KONTINER_TRUSTED_FILE_MIRROR=true" "$work/untrusted.log" || fail "untrusted file mirror: $(cat "$work/untrusted.log")"
run plainhttp download-url=http://127.0.0.1:1/mirror
grep -q "download-url must be an https:// URL" "$work/plainhttp.log" || fail "http mirror: $(cat "$work/plainhttp.log")"
[[ $(field "$work/plainhttp.log" failedStep) == setup ]] || fail "http mirror not refused in setup"
pass "untrusted file:// mirror and http:// mirror refused"

echo "kontiner-deploy action: all checks passed"
