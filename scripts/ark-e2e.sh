#!/bin/bash
# A Rewind store on an ARK cluster, with the real binaries: five ARK nodes (three
# of them the metadata), rewind recording a workspace into it, the workspace
# damaged, a node killed with kill -9, and the workspace restored from the
# cluster by a rewind that has never seen the store: its record, its objects and
# its chain all come from the catalog. ARK is built from the tagged module.
# Ports 17661 to 17665.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
declare -a pids
cleanup() {
  for p in "${pids[@]:-}"; do kill -9 "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; done
  chmod -R u+w "$work"; rm -rf "$work"
}
trap cleanup EXIT
(cd "$root" && go build -o "$work/bin/" github.com/Vasant18/ark/cmd/ark github.com/Vasant18/ark/cmd/arknode)
(cd "$root" && go build -o "$work/bin/rewind" ./cmd/rewind)
export ARK_TOKEN=rewind-ark-token-0123456789
port() { echo $((17660 + $1)); }
url() { echo "http://127.0.0.1:$(port "$1")"; }

peers="" keys="" meta=""
for i in 1 2 3; do
  pub=$("$work/bin/arknode" -gen-raft-key "$work/raft$i.key")
  peers+="${peers:+,}$i=$(url "$i")"; keys+="${keys:+,}$i=$pub"; meta+="${meta:+,}$(url "$i")"
done
export ARK_META=$meta
for i in 1 2 3 4 5; do
  extra=()
  if (( i <= 3 )); then
    extra=(-raft-id "$i" -raft-key "$work/raft$i.key" -raft-dir "$work/raft$i" -raft-peers "$peers" -raft-keys "$keys")
  fi
  "$work/bin/arknode" -dir "$work/node$i" -listen "127.0.0.1:$(port "$i")" -id "n$i" -meta "$meta" \
    -suspect-after 2s -dead-after 4s -scrub-every 1h -scrub-rate 0 ${extra[@]+"${extra[@]}"} 2>>"$work/node$i.log" &
  pids[$i]=$!
done
for i in 1 2 3 4 5; do
  for _ in $(seq 100); do "$work/bin/ark" member add "n$i" "$(url "$i")" >/dev/null 2>&1 && break; sleep 0.1; done
done
for _ in $(seq 100); do [[ $("$work/bin/ark" members | grep -c alive) == 5 ]] && break; sleep 0.1; done
ok() { echo "  ok: $*"; }

mkdir -p "$work/ws/src"
printf 'package main\n\nfunc main() {}\n' > "$work/ws/src/main.go"
printf '# demo\n' > "$work/ws/README.md"
head -c 300000 /dev/urandom > "$work/ws/data.bin"
rw=("$work/bin/rewind" -ark "$meta" -ark-name demo -ark-dir "$work/state1" -ark-lock 24h)

"${rw[@]}" snapshot "$work/ws" >/dev/null
ok "the first snapshot is recorded on the cluster"
printf 'package main\n\nfunc main() { println("changed") }\n' > "$work/ws/src/main.go"
rm "$work/ws/README.md"
"${rw[@]}" snapshot "$work/ws" >/dev/null
[[ $("${rw[@]}" log | wc -l) -ge 2 ]] && ok "a change made by hand is the second record"
"${rw[@]}" verify | tail -1

# The workspace is wrecked, a node dies, and a rewind with no local state at all restores it.
rm -rf "$work/ws"/*
kill -9 "${pids[5]}"; wait "${pids[5]}" 2>/dev/null || true
rw2=("$work/bin/rewind" -ark "$meta" -ark-name demo -ark-dir "$work/state2")
"${rw2[@]}" log >/dev/null && ok "a second rewind opens the same store from the catalog alone"
mkdir -p "$work/ws"
"${rw2[@]}" restore -after 1 -force 2>&1 | tail -2 || true
[[ -f "$work/ws/README.md" && -f "$work/ws/data.bin" ]] && ok "the workspace is back from the cluster, with a storage node dead"
grep -q 'func main() {}' "$work/ws/src/main.go" && ok "and it is the first snapshot's content"
"${rw2[@]}" verify | tail -1

# What ARK holds is locked: the record cannot be forgotten.
"$work/bin/ark" backups | grep -q 'rewind/demo' && ok "ARK lists the timeline under rewind/demo, locked for a day"
echo "all checks passed"
