#!/bin/sh
# Build the release artifacts for a tag:
#   kt-linux-{amd64,arm64}         the CLI (install.sh)
#   kontiner-deploy-linux-{amd64,arm64}  the GitHub Action entry point
#   kontiner-*.service, kontiner-control-plane.target  systemd units
#   SHA256SUMS
# Usage: scripts/dist.sh vX.Y.Z[-pre] OUTDIR
# Binaries are static (CGO_ENABLED=0), reproducible (-trimpath, no build ID),
# and report the tag without the leading "v" from `kt version`.
set -eu

tag=${1:?usage: scripts/dist.sh vX.Y.Z OUTDIR}
out=${2:?usage: scripts/dist.sh vX.Y.Z OUTDIR}

if ! printf '%s\n' "$tag" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$'; then
	echo "dist: tag $tag is not vMAJOR.MINOR.PATCH[-prerelease]" >&2
	exit 2
fi
version=${tag#v}

rm -rf "$out"
mkdir -p "$out"
for arch in amd64 arm64; do
	for cmd in kt kontiner-deploy; do
		CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
			-ldflags "-s -w -buildid= -X github.com/savana-id/kontiner/internal/version.Version=$version" \
			-o "$out/$cmd-linux-$arch" "./cmd/$cmd"
	done
done
for unit in examples/systemd/*.service examples/systemd/*.target; do
	cp "$unit" "$out/"
done
(cd "$out" && sha256sum kt-linux-amd64 kt-linux-arm64 kontiner-deploy-linux-amd64 kontiner-deploy-linux-arm64 \
	kontiner-*.service kontiner-control-plane.target > SHA256SUMS)
cat "$out/SHA256SUMS"
