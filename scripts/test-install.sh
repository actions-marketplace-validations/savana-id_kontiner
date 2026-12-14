#!/bin/sh
# Offline acceptance test for install.sh. Release artifacts built by
# scripts/dist.sh are served over HTTPS by scripts/fake-releases.py, laid out
# like GitHub Releases (latest redirect, asset redirect). No GitHub login.
# Every case runs once with curl and once with wget, each from a PATH that
# holds only the tools install.sh may use.
#
# Usage: scripts/test-install.sh [SHELL] [PORT]   (default: sh 18471; e.g. dash, bash)
set -eu

sh_bin=${1:-sh}
port=${2:-18471}
http_port=$((port + 1))
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
srv=
trap '[ -z "$srv" ] || kill "$srv" 2>/dev/null; chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok   $*"; }

case $(uname -m) in
x86_64 | amd64) host=amd64 other=arm64 other_m=aarch64 ;;
aarch64 | arm64) host=arm64 other=amd64 other_m=x86_64 ;;
*) fail "unsupported test host $(uname -m)" ;;
esac

# Releases: two good ones and three broken ones.
cd "$root"
rel=$work/releases
scripts/dist.sh v0.4.0 "$rel/v0.4.0" >/dev/null
scripts/dist.sh v0.5.0 "$rel/v0.5.0" >/dev/null
cp -r "$rel/v0.5.0" "$rel/v0.5.1-tampered"
printf 'tampered' >> "$rel/v0.5.1-tampered/kontiner-linux-$host"
cp -r "$rel/v0.5.0" "$rel/v0.5.2-nosum"
grep -v "kontiner-linux-$host\$" "$rel/v0.5.0/SHA256SUMS" > "$rel/v0.5.2-nosum/SHA256SUMS"
cp -r "$rel/v0.4.0" "$rel/v0.5.3-mislabeled"

# A throwaway CA and server certificate for 127.0.0.1.
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=test-ca \
	-keyout "$work/ca.key" -out "$work/ca.pem" 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj /CN=127.0.0.1 \
	-keyout "$work/srv.key" -out "$work/srv.csr" 2>/dev/null
printf 'subjectAltName=IP:127.0.0.1\n' > "$work/ext"
openssl x509 -req -in "$work/srv.csr" -CA "$work/ca.pem" -CAkey "$work/ca.key" -CAcreateserial -days 1 \
	-extfile "$work/ext" -out "$work/srv.pem" 2>/dev/null
echo v0.5.0 > "$rel/latest"
python3 -I scripts/fake-releases.py "$rel" "$port" "$http_port" "$work/srv.pem" "$work/srv.key" > "$work/srv.log" 2>&1 &
srv=$!
for _ in $(seq 1 50); do grep -q ready "$work/srv.log" && break; sleep 0.1; done
grep -q ready "$work/srv.log" || fail "fake releases server: $(cat "$work/srv.log")"

# Minimal PATHs: what install.sh needs, plus curl or wget.
mkbin() { # dir tool...
	d=$1
	shift
	mkdir -p "$d"
	for t in sh dash bash uname mktemp mkdir rm grep awk cut tr cat chmod mv sha256sum "$@"; do
		p=$(command -v "$t") && ln -sf "$p" "$d/$t"
	done
}
mkbin "$work/bin-curl" curl
mkbin "$work/bin-wget" wget
printf 'ca_certificate = %s\n' "$work/ca.pem" > "$work/wgetrc"

# Never use GitHub credentials, even if the runner has them.
unset GH_TOKEN GITHUB_TOKEN 2>/dev/null || true
releases=https://127.0.0.1:$port/r/releases

for tool in curl wget; do
	export HOME="$work/home-$tool"
	mkdir -p "$HOME"
	bin=$HOME/.local/bin/kontiner
	path=$work/bin-$tool
	install() { # [env assignments] -- args
		env PATH="$path" HOME="$HOME" CURL_CA_BUNDLE="$work/ca.pem" WGETRC="$work/wgetrc" \
			KONTINER_RELEASES_URL="${RELEASES:-$releases}" "$sh_bin" "$root/install.sh" "$@"
	}

	# 1. Clean install of "latest" into the default ~/.local/bin. The server
	#    moves "latest" after the first request: one resolution must serve
	#    both the binary and SHA256SUMS.
	printf 'v0.5.0\nv0.4.0\n' > "$rel/latest"
	: > "$rel/requests.log"
	out=$(install 2>&1) || fail "$tool clean install: $out"
	[ -x "$bin" ] || fail "$tool clean install: $bin missing"
	[ "$("$bin" version)" = 0.5.0 ] || fail "$tool kontiner version = $("$bin" version)"
	echo "$out" | grep -q "latest release is v0.5.0" || fail "$tool latest message: $out"
	echo "$out" | grep -q "installed kontiner 0.5.0" || fail "$tool clean install message: $out"
	echo "$out" | grep -q "add $HOME/.local/bin to PATH" || fail "$tool PATH hint missing: $out"
	[ "$(grep -c '/latest$' "$rel/requests.log")" = 1 ] || fail "$tool resolved latest more than once: $(cat "$rel/requests.log")"
	! grep -q '/download/v0.4.0/' "$rel/requests.log" || fail "$tool mixed tags: $(cat "$rel/requests.log")"
	[ -z "$(find "$HOME/.local/bin" -name '.kontiner.*')" ] || fail "$tool temp file left behind"
	pass "$tool: clean install of latest (resolved once to v0.5.0), kontiner version = 0.5.0"

	# 2. Downgrade/upgrade between pinned versions.
	out=$(install --version v0.4.0 2>&1) || fail "$tool pinned install: $out"
	out=$(install --version 0.5.0 2>&1) || fail "$tool upgrade: $out"
	[ "$("$bin" version)" = 0.5.0 ] || fail "$tool after upgrade version = $("$bin" version)"
	echo "$out" | grep -q "upgraded .* from 0.4.0 to 0.5.0" || fail "$tool upgrade message: $out"
	pass "$tool: upgrade 0.4.0 -> 0.5.0"

	before=$(sha256sum "$bin")
	refused() { # case message args...
		name=$1 msg=$2
		shift 2
		if out=$(install "$@" 2>&1); then fail "$tool $name: installed: $out"; fi
		echo "$out" | grep -q "$msg" || fail "$tool $name: message: $out"
		[ "$(sha256sum "$bin")" = "$before" ] || fail "$tool $name: installed binary changed"
		[ -z "$(find "$HOME/.local/bin" -name '.kontiner.*')" ] || fail "$tool $name: temp file left"
	}
	# 3-5. Wrong checksum, missing entry, mislabeled release.
	refused "wrong checksum" "checksum mismatch" --version v0.5.1-tampered
	refused "missing entry" "no entry" --version v0.5.2-nosum
	refused "mislabeled" "reports version 0.4.0, expected 0.5.3-mislabeled" --version v0.5.3-mislabeled
	pass "$tool: wrong checksum, missing checksum entry, mislabeled release refused; binary untouched"

	# 6. Strict version syntax and HTTPS-only transport.
	for v in 1.2 v01.2.3 v1.2.3+meta "v1.2.3;rm" latest-ish; do
		refused "version $v" "is not vMAJOR.MINOR.PATCH" --version "$v"
	done
	RELEASES=http://127.0.0.1:$http_port/r/releases refused "http mirror" "must be an https:// URL" --version v0.5.0
	RELEASES=https://127.0.0.1:$port/downgrade/releases refused "redirect to http" "cannot download" --version v0.5.0
	RELEASES=https://127.0.0.1:$port/downgrade/releases refused "latest via http" "cannot resolve the latest"
	pass "$tool: bad versions, http mirror, and redirects to plain HTTP refused"

	# 7. A directory where the binary goes is refused before downloading.
	mkdir -p "$work/dirtarget/kontiner"
	if out=$(install --bin-dir "$work/dirtarget" 2>&1); then fail "$tool installed over a directory"; fi
	echo "$out" | grep -q "is a directory" || fail "$tool directory message: $out"
	[ -d "$work/dirtarget/kontiner" ] && [ -z "$(ls -A "$work/dirtarget/kontiner")" ] || fail "$tool directory target changed"
	rm -rf "$work/dirtarget"
	pass "$tool: directory at the target path refused"
done

# 8. Architecture selection (curl): a fake uname for the other architecture
#    picks the other asset, which cannot run here, so nothing is installed.
export HOME="$work/home-curl"
bin=$HOME/.local/bin/kontiner
path=$work/bin-curl
cat > "$work/fakeuname" <<FAKE
#!/bin/sh
case "\$1" in -m) echo $other_m ;; -s) echo Linux ;; esac
FAKE
chmod +x "$work/fakeuname"
ln -sf "$work/fakeuname" "$path/uname"
if out=$(install --version v0.5.0 2>&1); then
	# Hosts with binfmt/qemu can run the other architecture.
	echo "$out" | grep -q "kontiner-linux-$other" || fail "wrong asset chosen: $out"
else
	echo "$out" | grep -q "downloading kontiner-linux-$other" || fail "did not choose $other: $out"
	echo "$out" | grep -q "does not run on this host" || fail "foreign binary message: $out"
fi
printf '#!/bin/sh\ncase "$1" in -m) echo riscv64 ;; -s) echo Linux ;; esac\n' > "$work/fakeuname"
if out=$(install 2>&1); then fail "installed on riscv64"; fi
echo "$out" | grep -q "unsupported architecture riscv64" || fail "unsupported arch message: $out"
ln -sf "$(command -v uname)" "$path/uname"
[ "$("$bin" version)" = 0.5.0 ] || fail "installed binary changed after architecture failures"
pass "architecture selection ($host here, $other chosen for $other_m, riscv64 refused)"

# 9. Custom install directory and help.
out=$(install --version v0.5.0 --bin-dir "$work/opt/bin" 2>&1) || fail "--bin-dir: $out"
[ "$("$work/opt/bin/kontiner" version)" = 0.5.0 ] || fail "--bin-dir version"
"$sh_bin" "$root/install.sh" --help | grep -q "Usage: install.sh" || fail "--help"
pass "--bin-dir and --help"

echo "install.sh: all checks passed with $sh_bin"
