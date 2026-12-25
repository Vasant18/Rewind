# Deploying Rewind

How to run Rewind in front of real agents: what you need, how to install it, which
shape fits your setup, and how a small company would do it. The settings are in
[configure.md](configure.md); running it day to day is in [operate.md](operate.md).

## What Rewind is made of

| Part | What it is | Runs where |
|---|---|---|
| The recorder | A Go library (`rewind.New`, `rec.Wrap`) | Inside your agent's process |
| `rewind` | The command: snapshot, log, show, diff, restore, resume, investigate, verify, status, keygen | Wherever you look at a record |
| `rewindd` | The vault daemon: keeps stores as its own user, over a unix socket | On the agent's machine |
| `rewind-demo`, `rewind-rogue`, `rewind-bench` | A scripted demo agent, the rogue-agent suite, a benchmark | Anywhere, to try or measure it |

There is no network service and no database. The only listeners are the vault's
unix socket and, if you use them, ARK and VEIL, which are separate products.

## Requirements

- Linux or macOS, amd64 or arm64. The vault needs the kernel to name each connection
  (`SO_PEERCRED` on Linux, `LOCAL_PEERCRED` on macOS); other systems are refused.
- To build from source: Go 1.27.4 or later. The release tarballs and the Docker image
  need nothing.
- Disk for the record: a store grows with what agents change. Measured, 1,000
  agent-sized edits of a 77-file, 451 KiB repository took 10.8 MiB of data (17.1 MiB on
  disk, since every object takes at least one 4 KiB block). Records are not pruned yet.
- A user for the vault, and a different user for the agent, when you use the vault.

## Install

**A release tarball** (the four platforms are on the
[releases page](https://github.com/Vasant18/Rewind/releases)):

```sh
curl -LO https://github.com/Vasant18/Rewind/releases/download/v0.1.0/rewind-v0.1.0-linux-amd64.tar.gz
curl -LO https://github.com/Vasant18/Rewind/releases/download/v0.1.0/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
tar xzf rewind-v0.1.0-linux-amd64.tar.gz
sudo install rewind-v0.1.0-linux-amd64/{rewind,rewindd} /usr/local/bin/
rewind -version        # rewind v0.1.0 (commit, date)
```

**From source:** `git clone https://github.com/Vasant18/Rewind.git && cd Rewind && make build`
puts the binaries in `bin/`. `make dist` builds the four tarballs with `SHA256SUMS`.

**As a library** in a Go agent: `go get github.com/Vasant18/rewind@v0.1.0`.

**In Docker:** `make docker` builds the image (about 60 MB, Alpine, two users: `rewind`
and `agent`). Its entry point is `rewindd`.

## Pick a shape

### A. Try it: a directory beside the workspace

No vault, no daemon. Good for the demo and for development.

```sh
export REWIND_STORE=/var/lib/rewind-trial/project     # outside the workspace
rewind snapshot /src/project
```

A shell running as the same user can delete this store, and Rewind then refuses every
later call (it fails closed). A directory store is also locked while a recorder holds
it, so `rewind status` cannot read it during a run: it says `unknown`. Use the vault
for anything real.

### B. The vault, on the agent's machine (the default for real use)

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin rewind
sudo install -m 755 bin/rewindd /usr/local/bin/
sudo cp examples/systemd/rewindd.service /etc/systemd/system/
sudo systemctl enable --now rewindd
```

`examples/systemd/rewindd.service` runs `rewindd` as `rewind`, makes `/run/rewind`
(the socket, mode 755) and `/var/lib/rewind` (the stores, mode 700), and sandboxes it
(`ProtectSystem=strict`, `NoNewPrivileges`). `rewindd` refuses to run as root.

The agent runs as another user (here `agent`):

```sh
export REWIND_VAULT=/run/rewind/vault.sock
rewind snapshot /srv/agent/workspace
rewind -workspace /srv/agent/workspace log
```

In Go: `vault.Open("/run/rewind/vault.sock", "/srv/agent/workspace", true)` gives a
`*store.Store` that `rewind.New` takes like any other.

What the vault guarantees: the stores belong to its user, so the agent's user cannot
change or delete them; the protocol only adds and reads; stores are kept per user, so
another user asking for the same path gets none of this user's record; one writer per
workspace; bounded connections and bytes per user. A third user sees nothing of the
agent's records. Tested in a container with two real users (`scripts/vault-docker.sh`).

In Docker, `docker compose up -d --build` runs the vault in one container and the agent
in another, sharing only the socket's volume. The agent container cannot even see the
vault's disk. No host ports are opened.

### C. Snapshots on a timer, for an agent you cannot wrap

For a coding assistant, a script or any process that works in a folder:

```sh
sudo cp examples/systemd/rewind-snapshot.{service,timer} /etc/systemd/system/
sudo systemctl enable --now rewind-snapshot.timer      # every minute, as the agent's user
```

Edit the workspace path in the `.service` file. Rewind records what changed between
snapshots as drift and runs the delete, encrypt, rename and canary rules on it. It can
restore the folder. It cannot stop a process it does not wrap, and the detector sees a
change only at the next snapshot: a minute's worth of damage can happen before it
notices. To stop an agent mid-run, wrap its tools (shape B with the library).

### D. Keep the record on ARK

[ARK](https://github.com/Vasant18/ARK) keeps the record on three or more machines,
each record locked for as long as you set:

```sh
export ARK_TOKEN=...                                  # the cluster's token
rewind -ark http://10.0.0.11:7600,http://10.0.0.12:7600,http://10.0.0.13:7600 \
       -ark-name project -ark-lock 720h snapshot /srv/agent/workspace
```

One writer at a time (the cluster has no lock to give). An object over 4 MiB, one ARK
chunk, is refused. The stat cache stays on this machine (`-ark-dir`).

### E. Anchor the chain in VEIL

A chain shows an edit but cannot stop someone who can write the store from rebuilding
it, or from cutting its newest records. A VEIL control plane keeps each record's hash
where the store cannot reach:

```sh
export REWIND_ANCHOR=https://veilcp.example.com:8790 REWIND_ANCHOR_TOKEN=...   # a plane token
rewind snapshot /srv/agent/workspace      # each record's hash goes to the control plane as it is written
rewind verify                             # holds the store to what the control plane kept
```

Recording stops if the control plane holds another history for this store, or has taken
none of the last three records. Anchors are keyed per plane token and carry only hashes.

### Encrypting the record

```sh
rewind keygen -out /etc/rewind/key                    # X-Wing: ML-KEM-768 + X25519
rewind keygen -out /safe/recovery-key                 # a second key, kept offline by someone else
export REWIND_KEY=/etc/rewind/key
rewind -encrypt-to "$(cat /safe/recovery-key.pub)" snapshot /srv/agent/workspace
```

A new store is encrypted to the key and every `-encrypt-to` recipient. Only an empty
store can be encrypted; once encrypted, it stays encrypted. Without the key `rewind log`
shows the clear fields only, `verify` checks the chain and that objects are present, and
recording is refused. **Keep the recovery key somewhere the agent's machine cannot reach.**
Losing every key loses the record.

## Example: a 50-person company with one automation agent

A Linux VM runs an agent that tidies shared files and opens tickets for five teams.

1. Install the tarball; create users `rewind` and `agent`; enable `rewindd`.
2. Run the agent as `agent`, its tools wrapped in Go, with `Options.Undo` for the ticket
   tool and `Options.Irreversible: []string{"send_email"}`.
3. Generate a key and a recovery key; the recovery key goes in the safe with whoever
   holds the company's other recovery material.
4. Point `REWIND_ARK` at three ARK nodes (the server room, the second office, an
   off-site VM) with `-ark-lock 720h` (30 days), so even the vault host's admin cannot forget the
   history for a month.
5. Anchor in the company's VEIL control plane.
6. Add `examples/rewind-check.sh -workspace /srv/agent/workspace` to the monitoring agent
   (exit 1 or 2 pages the on-call person).
7. Once a quarter, run the drill in [operate.md](operate.md#restore-drill).

## systemd units

`examples/systemd/` has `rewindd.service` and `rewind-snapshot.service` with its
`.timer`. Check them with `systemd-analyze verify` after editing.
