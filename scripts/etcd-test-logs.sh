#!/bin/sh
# Prints the logs that embedded etcds left behind in the temporary directory.
# On a fatal error etcd ends the whole test process, without a word from the
# test, and writes the reason only to its log. A test that ends normally
# removes its directory, so what is left belongs to a process that died.
#
# usage: etcd-test-logs.sh [DIR]   (default $TMPDIR, else /tmp)
set -eu
dir=${1:-${TMPDIR:-/tmp}}
logs=$(find "$dir" -path "$dir/Test*" -type f -name '*.log' -exec grep -l '^{"level":"' {} + 2>/dev/null || true)
if [ -z "$logs" ]; then
	echo "no etcd logs left in $dir"
	exit 0
fi
printf '%s\n' "$logs" | while IFS= read -r log; do
	echo "== $log"
	tail -n 20 "$log"
done
