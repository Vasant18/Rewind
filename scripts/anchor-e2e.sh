#!/bin/bash
# Anchoring end to end, with the real binaries: VEIL's veilcp keeping each
# record's hash, rewind sending them and checking against them. Then the
# store is attacked by someone who can write it: a rewrite with every hash
# recomputed, records cut from the end, the store swapped for a fresh one.
# Each verifies clean on its own; each is caught against the anchors.
# VEIL's control plane is built from the tagged module. Port 18797.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null; rm -rf "$work"' EXIT
cd "$work"
(cd "$root" && go build -o "$work/veilcp" github.com/Vasant18/veil/controlplane/cmd/veilcp)
(cd "$root" && go build -o "$work/rewind" ./cmd/rewind)

export REWIND_ANCHOR_TOKEN=rewind-plane-token-0123456789
printf 'laptop %s\n' "$REWIND_ANCHOR_TOKEN" > planes.txt && chmod 600 planes.txt
VEILCP_ADMIN_TOKEN=admin-token-0123456789abcdef ./veilcp -db cp.db -listen 127.0.0.1:18797 -planes planes.txt 2> cp.log &
for _ in $(seq 50); do curl -fs http://127.0.0.1:18797/healthz >/dev/null && break; sleep 0.1; done
export REWIND_ANCHOR=http://127.0.0.1:18797 REWIND_STORE=$work/store
unset REWIND_KEY REWIND_VAULT

fails=0
check() { # what, got, want
	if [ "$2" = "$3" ]; then echo "  ok: $1"; else echo "  FAIL: $1: got '$2', want '$3'"; fails=$((fails + 1)); fi
}

mkdir ws && echo "first" > ws/a.txt
./rewind snapshot ws >/dev/null
for i in 2 3 4 5; do echo "version $i" > ws/a.txt; ./rewind snapshot ws >/dev/null; done
check "five records, all anchored, verify clean" "$(./rewind verify 2>&1 | tail -1)" "ok"

# Someone rewrites record 3 and recomputes every hash after it.
cp -r store store.orig
python3 - "$work/store/timeline" <<'PY'
import hashlib, json, sys
p = sys.argv[1]
lines = open(p).read().splitlines()
out, prev = [], None
for i, line in enumerate(lines):
    h, body = line.split(" ", 1)
    if i < 2:
        out.append(line); prev = h; continue
    rec = json.loads(body)
    if i == 2:
        rec["note"] = "nothing happened here"
    rec["prev"] = prev
    body = json.dumps(rec, separators=(",", ":"))
    prev = hashlib.sha256(body.encode()).hexdigest()
    out.append(prev + " " + body)
open(p, "w").write("\n".join(out) + "\n")
PY
check "the rewrite verifies on its own" "$(REWIND_ANCHOR= ./rewind verify 2>&1 | tail -1)" "ok"
check "the rewrite is caught against the anchors" "$(./rewind verify 2>&1 | grep -c 'record 3 is not the record that was anchored')" "1"
check "nothing records over it" "$(echo x >> ws/a.txt; ./rewind snapshot ws 2>&1 | grep -c 'does not match what was anchored')" "1"

# Records cut from the end.
rm -rf store && cp -r store.orig store
head -n 3 store/timeline > t && mv t store/timeline
check "the cut verifies on its own" "$(REWIND_ANCHOR= ./rewind verify 2>&1 | tail -1)" "ok"
check "the cut is caught" "$(./rewind verify 2>&1 | grep -c 'records were removed from the end')" "1"

# The store thrown away and started again.
rm -rf store
check "a replaced store is caught" "$(./rewind snapshot ws 2>&1 | grep -c 'another history of this workspace')" "1"

echo
if [ "$fails" -gt 0 ]; then echo "$fails checks failed"; exit 1; fi
echo "all checks passed"
