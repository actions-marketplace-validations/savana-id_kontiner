#!/bin/sh
# Install or upgrade the Kontiner CLI on Linux (amd64, arm64) from GitHub
# Releases. No Go toolchain and no GitHub login are needed.
#
#   curl -fsSL https://raw.githubusercontent.com/savana-id/kontiner/vX.Y.Z/install.sh | sh -s -- --version vX.Y.Z
#
# Options (or environment variables):
#   --version vX.Y.Z   KONTINER_VERSION       release to install (default: latest)
#   --bin-dir DIR      KONTINER_INSTALL_DIR   install directory (default: ~/.local/bin)
#   KONTINER_RELEASES_URL  a mirror laid out like GitHub Releases
#                          (default https://github.com/savana-id/kontiner/releases)
#
# "latest" is resolved to one tag first; the binary and SHA256SUMS then both
# come from that tag. Downloads use HTTPS only (TLS 1.2+, no redirect to
# plain HTTP) with curl or wget alike. The binary is replaced only after its
# SHA-256 matches SHA256SUMS, it runs here, and it reports the tag's version;
# on any failure the installed binary is left as it was.
set -eu

version=${KONTINER_VERSION:-latest}
bin_dir=${KONTINER_INSTALL_DIR:-${HOME:?HOME is not set}/.local/bin}
releases=${KONTINER_RELEASES_URL:-https://github.com/savana-id/kontiner/releases}
releases=${releases%/}

die() { echo "kontiner install: $*" >&2; exit 1; }
usage() {
	cat <<'USAGE'
Usage: install.sh [--version vX.Y.Z] [--bin-dir DIR]
  --version  release to install (default: latest; env KONTINER_VERSION)
  --bin-dir  install directory (default: ~/.local/bin; env KONTINER_INSTALL_DIR)
USAGE
}

while [ $# -gt 0 ]; do
	case $1 in
	--version) [ $# -ge 2 ] || die "--version needs a value"; version=$2; shift 2 ;;
	--version=*) version=${1#*=}; shift ;;
	--bin-dir) [ $# -ge 2 ] || die "--bin-dir needs a value"; bin_dir=$2; shift 2 ;;
	--bin-dir=*) bin_dir=${1#*=}; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown option $1" ;;
	esac
done

# The same rule as scripts/dist.sh: vMAJOR.MINOR.PATCH[-prerelease].
is_tag() { printf '%s\n' "$1" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$'; }
if [ "$version" != latest ]; then
	case $version in v*) ;; *) version=v$version ;; esac
	is_tag "$version" || die "version $version is not vMAJOR.MINOR.PATCH[-prerelease] or latest"
fi
case $releases in https://*) ;; *) die "KONTINER_RELEASES_URL must be an https:// URL" ;; esac

[ "$(uname -s)" = Linux ] || die "only Linux is supported (this is $(uname -s))"
case $(uname -m) in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m) (supported: x86_64/amd64, aarch64/arm64)" ;;
esac

target=$bin_dir/kontiner
if [ -d "$target" ]; then
	die "$target is a directory; remove it or choose another --bin-dir"
fi

# Clean up from the first temporary file on.
tmp=
work=
trap 'rm -f "$tmp"; [ -z "$work" ] || rm -rf "$work"' EXIT
trap 'exit 130' INT TERM
work=$(mktemp -d "${TMPDIR:-/tmp}/kontiner-install.XXXXXX") || die "cannot create a temporary directory"

# Transport policy, identical for both tools: HTTPS only (redirects too),
# TLS 1.2 or later, 3 retries. fetch URL FILE; final_url URL prints the URL
# after redirects.
if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 -o "$2" "$1"; }
	final_url() { curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
	# wget has no redirect protocol filter: refuse the result when any hop
	# (as logged with -S) left HTTPS. Nothing fetched that way is used.
	wget_https() { # LOG URL [wget args...]
		log=$1 url=$2
		shift 2
		wget -S --https-only --secure-protocol=TLSv1_2 --tries=3 "$@" "$url" 2> "$log" || { cat "$log" >&2; return 1; }
		if grep -Ei '^ *location: *http://' "$log" >/dev/null; then
			echo "kontiner install: $url redirected to plain HTTP" >&2
			return 1
		fi
	}
	fetch() { wget_https "$work/wget.log" "$1" -q -O "$2"; }
	final_url() {
		wget_https "$work/wget.log" "$1" -q -O /dev/null || return 1
		awk -v u="$1" 'tolower($1) == "location:" { u = $2 } END { print u }' "$work/wget.log" | tr -d '\r'
	}
else
	die "curl or wget is required"
fi
if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | cut -d' ' -f1; }
else
	die "sha256sum or shasum is required"
fi

# Resolve "latest" once, so every file comes from the same tag.
if [ "$version" = latest ]; then
	url=$(final_url "$releases/latest") || die "cannot resolve the latest release at $releases/latest"
	version=${url##*/}
	is_tag "$version" || die "the latest release resolved to '$version', not a release tag"
	echo "kontiner install: latest release is $version"
fi
base=$releases/download/$version

asset=kontiner-linux-$arch
mkdir -p "$bin_dir" || die "cannot create $bin_dir"
# Download next to the target so the final rename is atomic.
tmp=$(mktemp "$bin_dir/.kontiner.XXXXXX") || die "cannot write to $bin_dir"

echo "kontiner install: downloading $asset ($version) from $base"
fetch "$base/SHA256SUMS" "$work/SHA256SUMS" || die "cannot download $base/SHA256SUMS"
fetch "$base/$asset" "$tmp" || die "cannot download $base/$asset"

want=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1 }' "$work/SHA256SUMS")
[ -n "$want" ] || die "SHA256SUMS has no entry for $asset"
got=$(sha256 "$tmp")
[ "$got" = "$want" ] || die "checksum mismatch for $asset: expected $want, got $got; nothing was installed"

chmod 0755 "$tmp"
new=$("$tmp" version 2>/dev/null) || die "the downloaded binary does not run on this host; nothing was installed"
[ "v$new" = "$version" ] || die "the downloaded binary reports version $new, expected ${version#v}; nothing was installed"

old=
if [ -d "$target" ]; then
	die "$target is a directory; nothing was installed"
elif [ -x "$target" ]; then
	old=$("$target" version 2>/dev/null || echo unknown)
fi
mv -f "$tmp" "$target"
tmp=

if [ -n "$old" ]; then
	echo "kontiner install: upgraded $target from $old to $new"
else
	echo "kontiner install: installed kontiner $new to $target"
fi
case ":$PATH:" in
*":$bin_dir:"*) ;;
*) echo "kontiner install: add $bin_dir to PATH, e.g. echo 'export PATH=\"$bin_dir:\$PATH\"' >> ~/.profile" ;;
esac
