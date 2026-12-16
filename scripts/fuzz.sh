#!/bin/bash
# Runs every fuzzer for a while each: scripts/fuzz.sh [DURATION], default 45s.
set -euo pipefail
cd "$(dirname "$0")/.."
time=${1:-45s}
for t in "FuzzDecodeTree ./store" "FuzzReadTimeline ./store" "FuzzTamperedTimeline ./store" \
	"FuzzPlans ./restore" "FuzzInputAndOutput ./detect" "FuzzVerdict ./investigate"; do
	set -- $t
	echo "== $1"
	go test -run=XXX -fuzz="^$1\$" -fuzztime="$time" "$2" | tail -3
done
