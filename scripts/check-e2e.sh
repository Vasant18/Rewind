#!/bin/bash
# The monitoring check, with the real binaries: rewind status and the
# rewind-check.sh wrapper around it. It must say ok only when it can see that
# nothing is wrong, halted when an alarm has not been resumed, and unknown, never
# ok, whenever it cannot see: a missing store, an empty one, an encrypted one
# without its key. And looking must not make a store. No ports.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
(cd "$root" && go build -o "$work/rewind" ./cmd/rewind)
cd "$work"
check="$root/examples/rewind-check.sh"
export REWIND="$work/rewind"
unset REWIND_STORE REWIND_VAULT REWIND_KEY REWIND_ARK

fails=0
expect() { # what, want exit, want output prefix, then the command
	local what=$1 want=$2 prefix=$3; shift 3
	local out code=0
	out=$("$@" 2>&1) || code=$?
	if [ "$code" = "$want" ] && [[ "$out" == "$prefix"* ]]; then
		echo "  ok: $what ($out)"
	else
		echo "  FAIL: $what: exit $code, '$out'; want exit $want, '$prefix...'"; fails=$((fails + 1))
	fi
}

mkdir ws && for i in $(seq 1 30); do echo "notes for day $i, nothing unusual" > ws/f$i.txt; done
export REWIND_STORE="$work/store"

expect "no store yet is unknown" 2 "unknown: there is no store" "$check"
[ ! -e "$work/store" ] || { echo "  FAIL: looking made the store"; fails=$((fails + 1)); }

"$work/rewind" snapshot ws >/dev/null
expect "one quiet snapshot is ok" 0 "ok records=1 verified=chain" "$check"

for i in $(seq 1 25); do rm ws/f$i.txt; done
"$work/rewind" snapshot ws >/dev/null
expect "mass deletion is halted" 1 "halted alarm=2 rule=delete act=pause" "$check"

# The same history with its alarm edited to something harmless: the chain breaks.
cp -R store store.edited
python3 - store.edited/timeline <<'PY'
import sys
p = sys.argv[1]
lines = open(p).read().split("\n")
lines[1] = lines[1].replace('"rule":"delete"', '"rule":"noted"', 1)
open(p, "w").write("\n".join(lines))
PY
REWIND_STORE="$work/store.edited" expect "an edited alarm is unknown, not ok" 2 "unknown: " "$check"

"$work/rewind" restore -before 2 >/dev/null
expect "a restore alone does not clear it" 1 "halted" "$check"
"$work/rewind" resume -note "alice: restored" >/dev/null
expect "a resume clears it" 0 "ok records=" "$check"

# An empty store is not a quiet one, and an encrypted store needs its key.
export REWIND_STORE="$work/empty"; mkdir "$work/empty"
expect "an empty directory is unknown" 2 "unknown: there is no store" "$check"
export REWIND_STORE="$work/enc"
"$work/rewind" keygen -out "$work/key" >/dev/null
mkdir ws2 && for i in $(seq 1 30); do echo "plans for day $i" > ws2/g$i.txt; done
REWIND_KEY="$work/key" "$work/rewind" snapshot ws2 >/dev/null
for i in $(seq 1 25); do rm ws2/g$i.txt; done
REWIND_KEY="$work/key" "$work/rewind" snapshot ws2 >/dev/null
expect "an encrypted store without its key is unknown" 2 "unknown: the store is encrypted" "$check"
REWIND_KEY="$work/key" expect "and with the key, halted" 1 "halted alarm=2 rule=delete" "$check"

# A vault with no workspace named is unknown.
export REWIND_VAULT="$work/none.sock"; unset REWIND_STORE
expect "a vault with no workspace is unknown" 2 "unknown: with -vault, say which workspace" "$check"

# The wrapper without rewind installed is unknown too.
REWIND=/nonexistent/rewind expect "rewind not installed is unknown" 2 "unknown: " "$check"

if [ "$fails" -ne 0 ]; then echo "$fails checks failed"; exit 1; fi
echo "all checks passed"
