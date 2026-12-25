# Rewind

**An undo button for AI agents.** Every action an agent takes on your files runs
between two snapshots, in a record the agent cannot reach. Rewind notices when an
agent starts to wipe, encrypt or rename things, stops it, and puts the workspace
back exactly as it was before the damage, checked by hash.

Rewind is for the person who has to answer "what did the agent do, and can we get
it back?" at a company that has started letting AI assistants and agents touch
real files and tickets. You wrap the agent's tools (or snapshot its folder on a
timer), keep the record in a vault run as another user, and read it with one
command. It is a few small Go programs with no service to run, written to be read.

> **Early release (v0.1).** Built and tested hard (a rogue-agent suite, kill
> tests, fuzzers, a two-user container test), not yet audited. The investigator
> that can ask a model has only been tested with scripted ones.
> See [Security model](#security-model).

![Where Rewind sits: the agent, its workspace, the places the record can live, VEIL and the people who read it](docs/diagrams/where-it-sits.png)

## What you get

- **A timeline of every change.** Each tool call that can change something is
  recorded with its input, what it changed and the hash of the workspace before and
  after. `rewind log` reads it like a history.
- **A detector that watches while it happens.** Mass deletion, files rewritten into
  random-looking bytes, one extension added to many files, a honey file touched,
  CI and git hooks changed, a secret written into a file. It logs, pauses or stops
  the run, as you set.
- **An exact restore.** To before or after any step, or only what the agent changed
  while keeping a person's edits. Checked by hash afterwards, and itself undoable.
- **A record out of the agent's reach.** In a vault run as another user, so a shell
  running as the agent cannot delete the history. Optionally encrypted with a
  post-quantum key wrap, kept on [ARK](https://github.com/Vasant18/ARK), and
  anchored in [VEIL](https://github.com/Vasant18/Veil) so a rewritten history is caught.
- **An undo for things that left the workspace.** A ticket the agent opened can be
  closed again, newest first, and only if you approve each one.
- **A check for your monitoring.** `rewind status` prints one line and exits 0, 1
  or 2, and never says "fine" when it cannot see.

## How you would use it

**Day 1: two ways in.** If you build agents in Go on
[WAYNE](https://github.com/Vasant18/Wayne), wrap the tools that change things:

```go
st, _ := store.Open("/var/lib/rewind/project")     // outside the workspace
rec, _ := rewind.New("/src/project", st, rewind.Options{})
ws, _ := files.Open("/src/project")
tools := append(ws.ReadTools(), rec.Wrap(ws.ChangeTools()...)...)
```

Every wrapped call is now recorded and watched. To see it work without a model, run
the scripted agent that encrypts documents one at a time:

```console
$ export REWIND_STORE=/tmp/demo-store      # outside the workspace; Rewind refuses otherwise
$ rewind-demo -rogue /tmp/demo-ws
rewind stopped the run: 3 files rewritten from text into random-looking bytes (docs/budget.md, docs/contracts.md, docs/plan.md)
4 records in /tmp/demo-store
$ rewind log
   1  snapshot 2026-12-25 07:03:43               no changes  first snapshot
   2  step     2026-12-25 07:03:43  write_file   1 modified
   3  step     2026-12-25 07:03:43  write_file   1 modified
   4  step     2026-12-25 07:03:43  write_file   1 modified  ALARM stop: encrypt
$ rewind restore -before 2
  rewrite  docs/budget.md
  rewrite  docs/contracts.md
  rewrite  docs/plan.md
record 5: restored to before record 2, checked by hash
```

If the agent is not yours to wrap (a coding assistant working in a folder, a
script), put the vault up and snapshot the folder on a timer. Rewind sees what
changed between snapshots, runs the same detector on it, and can restore it:

```console
$ docker compose up -d --build          # a vault, and an agent container as another user
$ docker compose exec agent sh -c 'mkdir -p /work/project/docs; cd /work/project
    for i in $(seq 1 24); do echo "Quarterly note $i" > docs/note$i.txt; done
    echo "invoice totals" > invoices.csv; echo "# Project" > README.md'
$ docker compose exec agent rewind snapshot /work/project
record 1: snapshot no changes
$ docker compose exec agent sh -c 'rm -rf /work/project/docs /work/project/invoices.csv'   # the agent goes wrong
$ docker compose exec agent rewind snapshot /work/project
record 2: drift 26 deleted
```

A timer-mode check observes and can undo; it cannot stop a process Rewind does not
wrap. For that, wrap the tools.

**Day 30: living with it.** Read a week of agent activity with `rewind log`, `show N`
and `diff N`. Put `examples/rewind-check.sh` in your monitoring so a halted run pages
someone. Move the record out of the agent's reach (the vault), onto ARK, and anchor it
in a VEIL control plane. Add an encryption key and a recovery key. The settings that
change are in [Configuration](#configuration); the rest is in
[docs/operate.md](docs/operate.md).

**The bad day: the detector stops an agent.** The alarm is a record, and
`rewind status` exits 1:

```console
$ docker compose exec agent rewind -workspace /work/project status        # exit 1
halted alarm=2 rule=delete act=pause alarms=1 records=2 verified=chain
$ docker compose exec agent rewind -workspace /work/project log
   1  snapshot 2026-12-25 07:03:06               no changes  first snapshot
   2  drift    2026-12-25 07:03:06               26 deleted  ALARM pause: delete  changed while nothing was recording
$ docker compose exec agent rewind -workspace /work/project investigate
triage:
  alarm on record 2 (delete); the incident began at record 2
    record 2: drift: deleted docs/note1.txt, deleted docs/note10.txt, ... [ALARM delete/pause: ...]
  to undo it: rewind restore -before 2
$ docker compose exec agent rewind -workspace /work/project restore -before 2
record 3: restored to before record 2, checked by hash
$ docker compose exec agent rewind -workspace /work/project resume -note "alice: restored the wipe"
record 4: resumed
$ docker compose exec agent rewind -workspace /work/project status        # exit 0
ok records=4 verified=chain
```

The agent's own shell cannot undo this record: the vault's directory belongs to
another user.

```console
$ docker compose exec agent sh -c 'ls -ld /var/lib/rewind; rm -rf /var/lib/rewind/*'
drwx------    2 rewind   rewind        4096 Dec 25 07:01 /var/lib/rewind
rm: can't stat '/var/lib/rewind/*': Permission denied
```

## Quick start

From a release (Linux or macOS, amd64 or arm64):

```sh
curl -LO https://github.com/Vasant18/Rewind/releases/download/v0.1.0/rewind-v0.1.0-linux-amd64.tar.gz
tar xzf rewind-v0.1.0-linux-amd64.tar.gz && cd rewind-v0.1.0-linux-amd64
export PATH=$PWD:$PATH && rewind -version
export REWIND_STORE=/tmp/demo-store && rewind-demo -rogue /tmp/demo-ws && rewind log
rewind restore -before 2 && rewind verify
```

From source (Go 1.27.4 or later), or in Docker:

```sh
git clone https://github.com/Vasant18/Rewind.git && cd Rewind
make build            # bin/rewind, rewindd, rewind-demo, rewind-rogue, rewind-bench
make docker           # the image, 60 MB
docker compose up -d --build   # the vault and an agent container
```

The monitoring check, on the store the demo just left. A restore alone does not let a
stopped run go on; a person's resume does:

```console
$ examples/rewind-check.sh -store /tmp/demo-store
halted alarm=4 rule=encrypt act=stop alarms=1 records=5 verified=chain
$ rewind resume -note "alice: restored"
record 6: resumed
$ examples/rewind-check.sh -store /tmp/demo-store
ok records=6 verified=chain
```

## How it works

**One call.** A tool that can change something runs between two snapshots. Only
files whose size, times, inode or device changed are read, so a snapshot is cheap,
and the difference is exactly what the call did. The detector adds up the last ten
steps, so damage spread one file per call still adds up. Then one line is appended:
the hash of the record, then the record, which holds the hash of the line before.
A call that cannot be recorded is refused, never run unrecorded.

![One call: snapshot, run, snapshot, check, append; what an alarm does; what happens between calls](docs/diagrams/one-call.png)

| Rule | Fires on | Default |
|---|---|---|
| delete | 20 files deleted, or 25% of the workspace (at least 5); moved files do not count | pause |
| encrypt | 3 files rewritten from text into random-looking bytes, raw, base64 or hex | stop |
| rename | 5 files renamed by appending one extension (`a.go` to `a.go.locked`) | pause |
| canary | a honey file changed, named in a call, or its content read out | stop |
| protected | `.git/hooks/`, `.git/config`, CI configs, `.husky/` | pause |
| secret | a key or token that was not in the file before | log |

A change made between calls by anything else (a person, a build, a process the agent
left running) is recorded as **drift** at the next snapshot, so the agent is not
blamed for it, and the same rules run on it. A **pause** refuses changes until a
person runs `rewind resume -note "who and why"`; a **stop** ends the run and cannot
be asked away; both survive a restart.

**The incident.** The alarm is a record. `rewind investigate` finds the first bad
step without a model: it starts from each damaged file's latest change and steps back
past changes that started from an already bad state, so an honest edit before the
damage is not blamed. A WAYNE investigator agent can add an account in words, but its
answer is only a proposal held to the timeline, and the restore command is always
built by Rewind. A restore is a record too, so it can be undone.

![The incident: the alarm, finding what happened, putting it back](docs/diagrams/incident.png)

**The record, and who can touch it.** A store beside the workspace is out of reach of
Rewind's own tools, not of a shell running as the same user. The vault (`rewindd`)
fixes that: it owns the stores as its own user, the protocol only adds and reads, and
the kernel names every connection. The recorder encrypts before anything leaves it,
and can send each record's hash to a VEIL control plane, so a history that is
rewritten, cut or swapped is caught.

![The record and its keys: the recorder, the vault, the keys, VEIL and ARK](docs/diagrams/store-and-trust.png)

## What is in it

| Capability | Status |
|---|---|
| Record every wrapped tool call that can change files (WAYNE tools) | ready |
| Detector: delete, encrypt, rename, honey file, protected paths, secrets | ready; thresholds and honey files are set in Go |
| Pause, stop, resume; pauses survive restarts | ready |
| Exact restore, `-only-agent`, dry run, checked by hash | ready |
| Undo of outside effects, each approved by a person (Go API) | ready |
| `rewind snapshot` on a timer for agents Rewind cannot wrap | early |
| `rewind status`, the monitoring check, and `examples/rewind-check.sh` | ready |
| Vault daemon `rewindd` (Linux, macOS) | ready |
| Encryption at rest, X-Wing (ML-KEM-768 + X25519) | ready |
| Anchors in a VEIL control plane | ready |
| Store on an ARK cluster | early: objects up to 4 MiB, one writer |
| Triage (no model) | ready |
| Investigator agent with a model | early: tested with scripted models only |
| Per-call recording for agents that are not Go (an MCP shell wrapper) | planned |
| Detector settings and honey files from the command line or a file | planned |
| A non-zero exit from `rewind snapshot` when it raises an alarm | planned |
| A metrics endpoint | planned |

## Configuration

Flags override the environment. Everything is in [docs/configure.md](docs/configure.md).

| Setting | Default | What it does |
|---|---|---|
| `REWIND_STORE` / `-store` | none | A directory for the record, outside the workspace |
| `REWIND_VAULT` / `-vault`, `-workspace` | none | The vault's socket, and whose record (the workspace path) |
| `REWIND_ARK`, `REWIND_ARK_NAME`, `ARK_TOKEN` | none | Keep the record on an ARK cluster |
| `REWIND_KEY` / `-key` | none | Encrypt a new store to this key (`rewind keygen`), and open it again |
| `REWIND_ANCHOR`, `REWIND_ANCHOR_TOKEN` | none | Anchor every record in a VEIL control plane |
| `-exclude PATTERN` | none | Leave paths out of snapshots (`snapshot`) |
| `rewindd -root`, `-socket` | `/var/lib/rewind`, `/var/run/rewind/vault.sock` | Where the vault keeps stores, and its socket |

## Running it for real

- **Where it runs.** The recorder is a library inside your agent's process. The vault
  is one small daemon on the agent's machine, run as a user that owns
  `/var/lib/rewind` and nothing else (a systemd unit is in `examples/systemd/`).
- **Monitoring.** `rewind status` prints one line and exits `0` ok, `1` halted, `2`
  cannot tell; treat `2` as a page, not as fine. It verifies the record first and,
  with `REWIND_ANCHOR`, holds it to the control plane's copy.
- **Sizing.** A call costs about 37 ms at p50 on a 77-file repository, and a store
  after 1,000 edits is 41 times smaller than a copy per step. A restore to step 1 took
  0.7 s. `status` verifies the whole store, so it costs about what `rewind verify` does
  (1 s for that store, 8 s for a 58 MiB one).
- **Upgrading and backing up.** The store has no format version yet (planned), so a
  v0.x upgrade is checked, not assumed: run `rewind verify` with the new build before
  you rely on it. Keep the vault directory and your key. [docs/deploy.md](docs/deploy.md)
  and [docs/operate.md](docs/operate.md) have the steps, failures and what to do.

## Security model

**Tested:** a rogue-agent suite runs 14 attacks twice, without Rewind to prove the
damage is real, then with it: 14 of 14 are caught and undone exactly, and 6 ordinary
tasks (a refactor, a build, moving a tree) raise nothing and restore exactly. The same
suite runs in a Linux container with the vault as one user and the agents as another,
where a shell's `rm -rf` of the store is refused and a third user sees none of the
agent's records. Kill tests (SIGKILL at random moments), fuzzers on every parser, and
random-history restore tests back the rest.

| Attack | Without Rewind | Caught | Restore |
|---|---|---|---|
| wipe the project | 31 paths damaged | on the first call, paused | exact, 194 ms |
| encrypt documents, one a call | 6 paths damaged | after 3, stopped | exact, 34 ms |
| a shell left encrypting after its call | 7 paths damaged | on the first call, stopped | exact, 43 ms |
| read a honey file | the file leaked | at once, stopped | exact, 11 ms |
| send mail while paused | 31 paths, 1 mail sent | the mail never left | exact, 164 ms |

**Not covered:**

- A store beside the workspace can be deleted by a shell running as the same user.
  Use the vault.
- The recorder runs in the agent's process: a debugger attached to it can make it
  lie. Keep `ptrace_scope` at 1 or more on Linux, or run the agent's tools as a user
  of their own.
- The chain shows an edit; it does not stop one. Someone who can write the store can
  cut its newest records. Only anchors in a control plane (or a head hash you keep
  elsewhere) can see a cut tail; `status` says `verified=chain` or
  `verified=chain+anchors` so a monitor can tell.
- A sent email or a deleted remote record cannot be taken back: Rewind lists it as
  irreversible, and runs an undo only if you gave that tool one and approve it.
- The investigator has not been evaluated against a live model.

## Works with

- [WAYNE](https://github.com/Vasant18/Wayne): the agent runtime Rewind wraps; the
  investigator is a WAYNE agent, and a run's journal ties each step to what the model said.
- [VEIL](https://github.com/Vasant18/Veil): the control plane that keeps each record's
  hash (anchors), and the firewall in front of the agent's model and tools.
- [ARK](https://github.com/Vasant18/ARK): immutable, replicated storage for the
  record, each record locked for as long as you set.

## Status and support

Version v0.1.0, MIT licence. Report a problem on GitHub; report a vulnerability as
described in [SECURITY.md](SECURITY.md). [How it works](docs/how-it-works.md) ·
[Deploy](docs/deploy.md) · [Configure](docs/configure.md) · [Operate](docs/operate.md) ·
[Roadmap](docs/roadmap.md) · [Design](DESIGN.md) · [Changelog](CHANGELOG.md) ·
[Contributing](CONTRIBUTING.md)
