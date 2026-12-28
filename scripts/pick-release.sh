#!/bin/sh
# Pick the newest commit on main (at REF, default origin/main) that passed CI
# and has not been released yet, and print "TAG SHA" (or nothing if no release
# is due).
#
#   GREEN_SHAS="sha1\nsha2\n..." scripts/pick-release.sh [REF]
#
# Environment:
#   GREEN_SHAS              Newline-separated SHAs whose CI push run on main succeeded.
#   PICK_RELEASE_LABELS_CMD Optional command run as "$PICK_RELEASE_LABELS_CMD <sha>"
#                           printing comma-separated PR labels for that commit.
#                           Defaults to querying GitHub via gh api.
set -eu

ref=${1:-origin/main}
script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)

is_green() {
	sha=$1
	printf '%s\n' "${GREEN_SHAS:-}" | grep -qxF "$sha"
}

labels_for() {
	sha=$1
	if [ -n "${PICK_RELEASE_LABELS_CMD:-}" ]; then
		sh -c "$PICK_RELEASE_LABELS_CMD \"\$1\"" -- "$sha"
	elif [ -n "${GITHUB_REPOSITORY:-}" ]; then
		gh api "repos/$GITHUB_REPOSITORY/commits/$sha/pulls" --jq '[.[].labels[].name] | join(",")' || true
	fi
}

last=$(git describe --tags --abbrev=0 --match 'v[0-9]*.[0-9]*.[0-9]*' --exclude '*-*' "$ref" 2>/dev/null || true)
last_is_ancestor=1
if [ -z "$last" ]; then
	# The history of main was rewritten after v0.1.44, so older tags are not
	# ancestors of its commits.
	last_is_ancestor=0
	last=$(git tag --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n 1 || true)
fi

last_sha=
if [ -n "$last" ]; then
	last_sha=$(git rev-parse "$last^{commit}")
fi

candidate=
for sha in $(git rev-list --first-parent "$ref"); do
	if [ "$last_is_ancestor" = 1 ] && [ "$sha" = "$last_sha" ]; then
		break
	fi
	if is_green "$sha"; then
		candidate=$sha
		break
	fi
done

if [ -z "$candidate" ]; then
	exit 0
fi

# Never tag behind or at an existing release when an older CI run finishes late.
if [ "$last_is_ancestor" = 1 ] && git merge-base --is-ancestor "$candidate" "$last_sha"; then
	exit 0
fi

# Collect bump intent across every commit merged since the last release so a
# queued/skipped run cannot drop release:minor or let a single release:skip
# swallow an earlier code change.
if [ "$last_is_ancestor" = 1 ] && [ -n "$last_sha" ]; then
	commits=$(git rev-list --first-parent "$last_sha..$candidate")
else
	commits=$candidate
fi

bump=patch
saw_minor=0
saw_code=0
all_code_skipped=1
for c in $commits; do
	labels=$(labels_for "$c")
	case ",$labels," in
	*,release:minor,*) saw_minor=1 ;;
	esac
	# Determine whether this commit itself changed any non-documentation file.
	changed=$(git diff-tree --no-commit-id --name-only -r -m --first-parent "$c" | grep -Ev '(^docs/|\.md$)' || true)
	if [ -n "$changed" ]; then
		saw_code=1
		case ",$labels," in
		*,release:skip,*) ;;
		*) all_code_skipped=0 ;;
		esac
	fi
done

if [ "$saw_code" = 1 ] && [ "$all_code_skipped" = 1 ]; then
	bump=skip
elif [ "$saw_minor" = 1 ]; then
	bump=minor
fi

tag=$("$script_dir/next-tag.sh" "$candidate" "$bump")
if [ -z "$tag" ]; then
	exit 0
fi
printf '%s %s\n' "$tag" "$candidate"
