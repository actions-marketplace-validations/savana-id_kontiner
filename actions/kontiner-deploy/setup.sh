#!/usr/bin/env bash
# Download kontiner and kontiner-deploy for this runner from an explicit
# Kontiner release, verify both against the release's SHA256SUMS, check that
# they run and report that version, and expose their paths as step outputs.
# Nothing is executed before its checksum matches.
set -euo pipefail

die() { printf '::error::%s\n' "$*"; exit 1; }

version=${KONTINER_VERSION:-}
[[ $version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]] ||
	die "input kontiner-version must be an explicit release such as v0.2.0 (got '${version}')"

[[ ${RUNNER_OS:-Linux} == Linux ]] || die "kontiner-deploy runs on Linux runners only (this is ${RUNNER_OS})"
case ${RUNNER_ARCH:-$(uname -m)} in
X64 | x86_64 | amd64) arch=amd64 ;;
ARM64 | aarch64 | arm64) arch=arm64 ;;
*) die "unsupported runner architecture ${RUNNER_ARCH:-$(uname -m)}" ;;
esac

base=${KONTINER_DOWNLOAD_URL:-https://github.com/savana-id/kontiner/releases/download/$version}
base=${base%/}
# HTTPS only. A file:// mirror is for tests and trusted self-hosted runners,
# and must be allowed explicitly by the workflow (job env).
proto='=https'
case $base in
https://*) ;;
file://*)
	[[ ${KONTINER_TRUSTED_FILE_MIRROR:-} == true ]] ||
		die "download-url $base is a file:// mirror; set env KONTINER_TRUSTED_FILE_MIRROR=true on a trusted runner to allow it"
	proto='=file'
	;;
*) die "download-url must be an https:// URL (got $base)" ;;
esac

# A fresh private directory per run: a self-hosted runner never reuses
# binaries from an earlier job. The action's last step removes it.
dir=$(mktemp -d "${RUNNER_TEMP:?RUNNER_TEMP is not set}/kontiner-deploy.XXXXXXXX")
chmod 0700 "$dir"
echo "dir=$dir" >> "${GITHUB_OUTPUT:?GITHUB_OUTPUT is not set}"

fetch() { curl -fsSL --retry 3 --proto "$proto" --proto-redir '=https' --tlsv1.2 -o "$2" "$1" || die "cannot download $1"; }

fetch "$base/SHA256SUMS" "$dir/SHA256SUMS"
for cmd in kontiner kontiner-deploy; do
	asset=$cmd-linux-$arch
	fetch "$base/$asset" "$dir/$asset.download"
	want=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1 }' "$dir/SHA256SUMS")
	[[ -n $want ]] || die "SHA256SUMS of $version has no entry for $asset"
	got=$(sha256sum "$dir/$asset.download" | cut -d' ' -f1)
	if [[ $got != "$want" ]]; then
		rm -f "$dir/$asset.download"
		die "checksum mismatch for $asset ($version): expected $want, got $got; refusing to run it"
	fi
	chmod 0755 "$dir/$asset.download"
	mv -f "$dir/$asset.download" "$dir/$cmd"
done

got=$("$dir/kontiner" version) || die "the kontiner binary does not run on this runner"
[[ v$got == "$version" ]] || die "the kontiner binary reports $got, expected ${version#v}"

echo "kontiner $got ($arch) verified against SHA256SUMS of $version"
{
	echo "kontiner=$dir/kontiner"
	echo "kontiner-deploy=$dir/kontiner-deploy"
} >> "$GITHUB_OUTPUT"
