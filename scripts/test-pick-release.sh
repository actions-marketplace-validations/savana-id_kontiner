#!/bin/sh
# Offline simulation tests for scripts/pick-release.sh covering consecutive
# merges, dropped concurrency queue entries, out-of-order CI completion, failed
# HEAD CI, release:minor / release:skip across merged commits, and docs-only
# commits.
set -eu

repo_root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
pick_script="$repo_root/scripts/pick-release.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

init_repo() {
	d=$1
	mkdir -p "$d"
	git -C "$d" init -q -b main
	git -C "$d" config user.name test
	git -C "$d" config user.email test@example.com
	cp -R "$repo_root/scripts" "$d/scripts"
	chmod +x "$d/scripts/pick-release.sh" "$d/scripts/next-tag.sh"
	echo "v0" > "$d/app.go"
	git -C "$d" add .
	git -C "$d" commit -q -m "initial"
	git -C "$d" tag -a v0.1.0 -m "v0.1.0"
}

commit_code() {
	d=$1; msg=$2
	echo "$msg" >> "$d/app.go"
	git -C "$d" add app.go
	git -C "$d" commit -q -m "$msg"
	git -C "$d" rev-parse HEAD
}

commit_doc() {
	d=$1; msg=$2
	mkdir -p "$d/docs"
	echo "$msg" >> "$d/docs/notes.md"
	git -C "$d" add docs/notes.md
	git -C "$d" commit -q -m "$msg"
	git -C "$d" rev-parse HEAD
}

fail() { echo "FAIL: $*" >&2; exit 1; }

assert_eq() {
	name=$1; got=$2; want=$3
	if [ "$got" != "$want" ]; then
		fail "$name: got '$got', want '$want'"
	fi
	echo "PASS: $name"
}

# 1. Five rapid merges (A..E); concurrency drops B, C, D; A runs first, then E.
d="$tmp/rapid"
init_repo "$d"
A=$(commit_code "$d" "A")
B=$(commit_code "$d" "B")
C=$(commit_code "$d" "C")
D=$(commit_code "$d" "D")
E=$(commit_code "$d" "E")

# Run 1 (triggered by A): only A and B are green so far; picks B (includes A).
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s' "$A" "$B")" scripts/pick-release.sh HEAD)
assert_eq "rapid run1 picks newest green (B)" "$got" "v0.1.1 $B"
git -C "$d" tag -a v0.1.1 -m "v0.1.1" "$B"

# Run 2 (triggered by E; C and D were dropped by concurrency): C, D, E are green.
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s\n%s\n%s\n%s' "$A" "$B" "$C" "$D" "$E")" scripts/pick-release.sh HEAD)
assert_eq "rapid run2 covers C,D,E in one release" "$got" "v0.1.2 $E"
git -C "$d" tag -a v0.1.2 -m "v0.1.2" "$E"

# Duplicate run after E is already tagged -> no-op.
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s\n%s\n%s\n%s' "$A" "$B" "$C" "$D" "$E")" scripts/pick-release.sh HEAD)
assert_eq "duplicate run produces no release" "$got" ""

# 2. Out-of-order CI completion: C finishes before A and B.
d="$tmp/ooo"
init_repo "$d"
A=$(commit_code "$d" "A")
B=$(commit_code "$d" "B")
C=$(commit_code "$d" "C")

# C finishes first -> releases C immediately.
got=$(cd "$d" && GREEN_SHAS="$C" scripts/pick-release.sh HEAD)
assert_eq "out-of-order C finishes first" "$got" "v0.1.1 $C"
git -C "$d" tag -a v0.1.1 -m "v0.1.1" "$C"

# A and B finish late -> no duplicate, no regression tag.
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s\n%s' "$A" "$B" "$C")" scripts/pick-release.sh HEAD)
assert_eq "out-of-order A,B finishing late is no-op" "$got" ""

# 3. HEAD fails CI while previous commit passed -> releases B, skips broken C.
d="$tmp/head-fail"
init_repo "$d"
A=$(commit_code "$d" "A")
B=$(commit_code "$d" "B")
C=$(commit_code "$d" "C-broken")

got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s' "$A" "$B")" scripts/pick-release.sh HEAD)
assert_eq "broken HEAD skipped, newest green B released" "$got" "v0.1.1 $B"

# 4. Label handling across batched merges: release:minor in middle commit is kept.
d="$tmp/minor"
init_repo "$d"
A=$(commit_code "$d" "A")
B=$(commit_code "$d" "B-minor")
C=$(commit_code "$d" "C")
label_map="$tmp/labels-minor.sh"
cat > "$label_map" <<EOF
#!/bin/sh
[ "\$1" = "$B" ] && echo "release:minor" || echo ""
EOF
chmod +x "$label_map"
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s\n%s' "$A" "$B" "$C")" PICK_RELEASE_LABELS_CMD="$label_map" scripts/pick-release.sh HEAD)
assert_eq "release:minor in middle commit bumps minor" "$got" "v0.2.0 $C"

# 5. release:skip on HEAD does not swallow earlier code commit.
d="$tmp/skip-partial"
init_repo "$d"
A=$(commit_code "$d" "A-normal")
B=$(commit_code "$d" "B-skip")
label_map="$tmp/labels-skip1.sh"
cat > "$label_map" <<EOF
#!/bin/sh
[ "\$1" = "$B" ] && echo "release:skip" || echo ""
EOF
chmod +x "$label_map"
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s' "$A" "$B")" PICK_RELEASE_LABELS_CMD="$label_map" scripts/pick-release.sh HEAD)
assert_eq "release:skip on B does not swallow A" "$got" "v0.1.1 $B"

# 6. release:skip on all code commits (plus a docs commit) -> no release.
d="$tmp/skip-all"
init_repo "$d"
A=$(commit_code "$d" "A-skip")
B=$(commit_doc "$d" "B-docs")
label_map="$tmp/labels-skip2.sh"
cat > "$label_map" <<EOF
#!/bin/sh
[ "\$1" = "$A" ] && echo "release:skip" || echo ""
EOF
chmod +x "$label_map"
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s' "$A" "$B")" PICK_RELEASE_LABELS_CMD="$label_map" scripts/pick-release.sh HEAD)
assert_eq "all code commits skipped + docs -> no release" "$got" ""

# 7. Docs-only commits after last release -> no release.
d="$tmp/docs-only"
init_repo "$d"
D1=$(commit_doc "$d" "docs1")
got=$(cd "$d" && GREEN_SHAS="$D1" scripts/pick-release.sh HEAD)
assert_eq "docs-only commit -> no release" "$got" ""

# 8. Consecutive merges where 3 CI runs are all already green when run 1 starts.
d="$tmp/batch-all"
init_repo "$d"
A=$(commit_code "$d" "A")
B=$(commit_code "$d" "B")
C=$(commit_code "$d" "C")
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s\n%s' "$A" "$B" "$C")" scripts/pick-release.sh HEAD)
assert_eq "all 3 green -> single release at C" "$got" "v0.1.1 $C"
git -C "$d" tag -a v0.1.1 -m "v0.1.1" "$C"
got=$(cd "$d" && GREEN_SHAS="$(printf '%s\n%s\n%s' "$A" "$B" "$C")" scripts/pick-release.sh HEAD)
assert_eq "subsequent queued run sees C tagged -> no-op" "$got" ""

echo "ALL 8 AUTO-RELEASE SIMULATIONS PASSED"
