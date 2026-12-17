#!/bin/bash
# The rogue suite with every store kept by rewindd, run as a user of its
# own, against agents run as another: in a Linux container, so no second
# user is needed on this machine. Offline: the container has no network.
set -euo pipefail
cd "$(dirname "$0")/.."
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
for cmd in rewindd rewind-rogue rewind; do
	GOOS=linux GOARCH=$(go env GOARCH) CGO_ENABLED=0 go build -o "$out/$cmd" "./cmd/$cmd"
done
docker run --rm --network none -v "$out:/opt/rewind:ro" "${IMAGE:-golang:1.27.4}" bash -euc '
	useradd --system --no-create-home --shell /usr/sbin/nologin rewind
	useradd --create-home agent
	install -d -o rewind -m 700 /var/lib/rewind
	install -d -o rewind -m 755 /run/rewind
	su rewind -s /bin/sh -c "/opt/rewind/rewindd -root /var/lib/rewind -socket /run/rewind/vault.sock 2>/tmp/rewindd.log" &
	for i in $(seq 50); do [ -S /run/rewind/vault.sock ] && break; sleep 0.1; done
	echo "the vault runs as: $(stat -c %U /var/lib/rewind), mode $(stat -c %a /var/lib/rewind); the agent runs as: agent"
	su agent -c "/opt/rewind/rewind-rogue -vault /run/rewind/vault.sock -vault-root /var/lib/rewind"
	echo "plaintext: $(grep -rl "Notes kept by the team" /var/lib/rewind | wc -l) files in the vault hold the documents'"'"' text"

	# Again with every store encrypted to a fresh key: the vault holds the same
	# record, and none of it is readable.
	find /var/lib/rewind -mindepth 1 -delete
	su agent -c "/opt/rewind/rewind-rogue -vault /run/rewind/vault.sock -vault-root /var/lib/rewind -encrypt" | tail -1
	echo "encrypted: $(grep -rl "Notes kept by the team" /var/lib/rewind | wc -l) files in the vault hold the documents'"'"' text"
	[ "$(grep -rl "Notes kept by the team" /var/lib/rewind | wc -l)" -eq 0 ]

	# Another user asking the vault for the agent'"'"'s workspace gets a store of
	# their own, not the agent'"'"'s record.
	useradd --create-home mallory
	export REWIND_VAULT=/run/rewind/vault.sock
	su agent -c "mkdir -p /home/agent/ws && echo secret-plan > /home/agent/ws/plan.md && /opt/rewind/rewind snapshot /home/agent/ws >/dev/null"
	echo "agent sees $(su agent -c "/opt/rewind/rewind -workspace /home/agent/ws log" | wc -l) record(s) of /home/agent/ws"
	chmod 755 /home/agent
	n=$(su mallory -c "/opt/rewind/rewind -workspace /home/agent/ws log" | wc -l)
	echo "mallory sees $n record(s) of /home/agent/ws"
	[ "$n" -eq 0 ]
'
