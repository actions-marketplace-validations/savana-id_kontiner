#!/bin/sh
# Build the release artifacts for a tag:
#   kontiner-linux-{amd64,arm64}         the CLI (install.sh)
#   kontiner-deploy-linux-{amd64,arm64}  the GitHub Action entry point
#   SHA256SUMS
# Usage: scripts/dist.sh vX.Y.Z[-pre] OUTDIR
# Binaries are static (CGO_ENABLED=0), reproducible (-trimpath, no build ID),
# and report the tag without the leading "v" from `kontiner version`.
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
	for cmd in kontiner kontiner-deploy; do
		CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
			-ldflags "-s -w -buildid= -X github.com/savana-id/kontiner/internal/version.Version=$version" \
			-o "$out/$cmd-linux-$arch" "./cmd/$cmd"
	done
done
(cd "$out" && sha256sum kontiner-linux-amd64 kontiner-linux-arm64 kontiner-deploy-linux-amd64 kontiner-deploy-linux-arm64 > SHA256SUMS)
cat "$out/SHA256SUMS"
