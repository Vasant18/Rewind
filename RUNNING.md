# Running Rewind's tests and scripts

Everything runs offline on one machine with Go 1.27; nothing needs a network beyond loopback.
Rewind opens no TCP port of its own: the vault listens on a unix socket.

## Ports and sockets

| What | Uses | Lives |
|---|---|---|
| `go test ./...` | random free loopback ports (`httptest`) and temporary unix sockets under `/tmp` | inside the test process, for each test only |
| `scripts/anchor-e2e.sh` | `127.0.0.1:18797`, a VEIL control plane built from its tagged module | until the script ends |
| `scripts/ark-e2e.sh` | `127.0.0.1:17661` to `17665`, five ARK nodes built from the tagged module | until the script ends |
| `scripts/vault-docker.sh` | none: a container with `--network none` | until the script ends |
| `scripts/check-e2e.sh` | none | until the script ends |
| `scripts/fuzz.sh` | none | until the script ends |
| `docker compose up` (the demo) | none: the vault and the agent share a unix socket in a volume | until `docker compose down -v` |
| `rewindd` by hand | `/var/run/rewind/vault.sock` unless `-socket` says otherwise | until stopped |

Before a script that uses ports, check they are free:

```
for p in 18797 17661 17662 17663 17664 17665; do lsof -nP -iTCP:$p -sTCP:LISTEN; done
```

Every script kills what it started when it ends. Afterwards, confirm nothing is left
listening and that `docker ps` shows no `rewind` containers.

## The scripts

| Script | What it checks |
|---|---|
| `anchor-e2e.sh` | Anchoring with the real binaries: a rewritten history, a cut tail and a replaced store each verify on their own and are caught against the anchors |
| `ark-e2e.sh` | A store on an ARK cluster: record, damage the workspace, kill a node with `kill -9`, restore with a rewind that has no local state |
| `vault-docker.sh` | The rogue suite with the vault as one user and the agents as another, in a Linux container; plaintext against encrypted; a third user sees none of the agent's records |
| `check-e2e.sh` | `rewind status` and `examples/rewind-check.sh`: ok, halted and unknown, for a missing, empty, encrypted, edited and resumed store |
| `fuzz.sh` | Go's fuzzers on trees, the timeline, the investigator's verdict, the detector and restore planning |

## The tests

```sh
make test                          # vet and the short suite
go test ./...                      # adds the longer cases
go test -race -short . ./vault ./cmd/rewind
go run ./cmd/rewind-rogue          # the rogue-agent suite: 14 of 14 attacks caught and undone, 6 of 6 ordinary tasks quiet
go run ./cmd/rewind-bench -src DIR -steps 1000
```

Timing tests (the vault's stuck-connection cases) can fail on a heavily loaded machine; run
the suites one at a time if they do.
