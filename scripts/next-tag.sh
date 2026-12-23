#!/bin/sh
# Decide the release tag for a commit merged to main.
#
#   scripts/next-tag.sh COMMIT [BUMP]
#
# BUMP is patch (default), minor, or skip. Prints the next vMAJOR.MINOR.PATCH
# tag, or nothing when no release is due: the commit is already tagged, or
# nothing but documentation changed since the last release. Run inside a
# clone with full history and tags.
set -eu

commit=${1:?usage: next-tag.sh COMMIT [patch|minor|skip]}
bump=${2:-patch}

case $bump in
patch | minor) ;;
skip) exit 0 ;;
*)
	echo "next-tag: unknown bump '$bump' (patch, minor, skip)" >&2
	exit 2
	;;
esac

# Already released (a re-run, or a tag pushed by hand).
if git tag --points-at "$commit" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
	exit 0
fi

last=$(git describe --tags --abbrev=0 --match 'v[0-9]*.[0-9]*.[0-9]*' --exclude '*-*' "$commit" 2>/dev/null || true)
if [ -z "$last" ]; then
	# The history of main was rewritten after v0.1.44, so the tags up to there
	# are not ancestors of its commits: take the highest release.
	last=$(git tag --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n 1 || true)
fi
if [ -z "$last" ]; then
	echo v0.1.0
	exit 0
fi

# Only documentation since the last release: no new binaries.
code=$(git diff --name-only "$last" "$commit" | grep -Ev '(^docs/|\.md$)' || true)
if [ -z "$code" ]; then
	exit 0
fi

ver=${last#v}
major=${ver%%.*}
rest=${ver#*.}
minor=${rest%%.*}
patch=${rest#*.}
case $bump in
minor) echo "v$major.$((minor + 1)).0" ;;
patch) echo "v$major.$minor.$((patch + 1))" ;;
esac
