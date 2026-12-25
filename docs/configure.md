# Configuring Rewind

Every setting the programs read. A flag overrides the environment variable of the same
purpose. The `rewind` command takes its global flags before the command:
`rewind -vault SOCK -workspace DIR log`.

## Where the record lives

Use exactly one of these.

| Flag | Environment | Meaning |
|---|---|---|
| `-store DIR` | `REWIND_STORE` | A directory. It must be outside the workspace; Rewind refuses otherwise. A recorder holds it locked while it runs. |
| `-vault SOCKET` and `-workspace DIR` | `REWIND_VAULT` | The vault's socket, and whose record to use (the workspace path). `-workspace` is required through a vault, even for `status`. |
| `-ark URL,...` and `-ark-name NAME` | `REWIND_ARK`, `REWIND_ARK_NAME`, `ARK_TOKEN` | An ARK cluster: its metadata replicas, the store's name in the catalog, and the cluster token (16 or more characters, never on the command line). |
| `-ark-dir DIR` | `REWIND_ARK_DIR` | With ARK: where the stat cache stays on this machine (default `~/.rewind/ark/NAME`). |
| `-ark-lock DURATION` | | With ARK: lock every record against being forgotten for this long, for example `720h`. It only grows. |

## Encryption and anchors

| Flag | Environment | Meaning |
|---|---|---|
| `-key FILE` | `REWIND_KEY` | The private key that opens an encrypted store, or encrypts a new, empty one to it. Make one with `rewind keygen -out FILE` (it also writes `FILE.pub`). |
| `-encrypt-to PUBKEY` | | Also encrypt a new store to this public key (repeatable): a recovery key. |
| `-anchor URL` | `REWIND_ANCHOR`, `REWIND_ANCHOR_TOKEN` | A VEIL control plane to anchor every record's hash to, and to hold the store to in `verify` and `status`. The plane token is only ever read from the environment. |
| | `REWIND_ANTHROPIC_KEY` | Only for `investigate -model anthropic`. No other variable is read, so a key or gateway set for something else is never picked up. |

## Commands

| Command | Does |
|---|---|
| `snapshot [-exclude PATTERN]... WORKSPACE` | Record the workspace as it is now. A change since the last record is recorded as drift, and the detector runs on it. `-exclude` leaves paths out (repeatable); what is excluded or skipped is reported and listed in the record. |
| `log` | List the timeline. |
| `show N` | What record N did: the call, its input, what it changed, its alarms. |
| `diff N [PATH]` | The paths record N changed, or one file's diff. |
| `restore -before N \| -after N [-only-agent] [-force] [-dry-run]` | Put the workspace back to that point. `-only-agent` keeps changes made outside the agent; `-force` takes a conflict anyway; `-dry-run` lists the plan and changes nothing. Undos for outside effects are listed, not run, by the command (they run where the agent's tools are). |
| `resume -note TEXT` | Let a paused or stopped run go on, saying who and why. It is recorded. |
| `investigate [-journal FILE] [-model anthropic] [-model-id ID]` | Triage with no model; with `-model`, a model's account held to the timeline. `-journal` is the agent's WAYNE journal. |
| `verify` | Rehash every object, walk the chain, check that everything a record names is present; with `-anchor`, hold the store to the control plane. Exit 1 on a problem. |
| `status` | One line for a monitor; see below. |
| `keygen -out FILE` | Make an X-Wing key pair. |
| `-version` | `rewind v0.1.0 (commit, date)`. Every program has it. |

### `status`: what the line and the exit code mean

```
ok records=12 verified=chain                                                  exit 0
halted alarm=5 rule=delete act=pause alarms=1 records=12 verified=chain       exit 1
unknown: the store has no records: ...                                        exit 2
```

- `ok`: no alarm that paused or stopped the run is unresumed.
- `halted`: `alarm` is the record that raised the newest one, `alarms` how many are
  unresumed, `act` is `pause` or `stop`. A restore does not clear it; `rewind resume`
  does.
- `verified`: what was checked before the alarms were believed. `chain` is the hash
  chain and every object. `chain+anchors` adds the history held to the control plane's
  copy, when `-anchor` is given. A cut tail leaves the chain whole, so only anchors see
  it: a monitor that expects anchors should alert on `verified=chain`.
- `unknown` (exit 2) is **never fine.** It means it could not see the alarms or could not
  trust them: no store at the path, no records, an encrypted store without its key, a
  vault with no workspace named or no record of it, a directory store a recorder holds,
  a record that does not verify, a newest record that is damaged, an anchor that
  disagrees or cannot be reached, a missing binary.
- It records nothing and makes no store. A damaged newest record is left as it is (the
  store's own crash recovery would cut it off).

`examples/rewind-check.sh` is a thin wrapper: `rewind-check.sh -workspace DIR` runs
`rewind -workspace DIR status`, and exits 2 if `rewind` is not installed.

## The vault: `rewindd`

| Flag | Default | Meaning |
|---|---|---|
| `-root DIR` | `/var/lib/rewind` | Where stores live: owned by the vault's user, mode 700 |
| `-socket PATH` | `/var/run/rewind/vault.sock` | Where recorders connect (mode 666: what a connection may do is up to the vault) |

It refuses to run as root. Limits, per user: 16 connections, 128 MiB of messages in
flight, 5 seconds to say hello, then 30 seconds between reads of a message in progress.
A read-only connection to a workspace with no record gets an error and makes no store.

## The detector

The command line uses the defaults below. To change them, or to plant honey files, set
`rewind.Options.Detect` in Go (`detect.Defaults()` is the starting point; a zero
`detect.Config` checks nothing). Settings from a file or the command line are planned.

| Field | Default | Meaning |
|---|---|---|
| `Window` | 10 | How many recent steps the counting rules add up |
| `DeleteFiles`, `DeleteShare`, `DeleteAct` | 20, 0.25, pause | Files deleted, or this share of the workspace (at least 5 files) |
| `EncryptFiles`, `EncryptAct` | 3, stop | Files rewritten from text into random-looking bytes |
| `RenameFiles`, `RenameAct` | 5, pause | Files renamed by appending one extension |
| `Protected`, `ProtectedAct` | `.git/hooks/`, `.git/config`, `.github/workflows/`, `.gitlab-ci.yml`, `.circleci/`, `Jenkinsfile`, `.husky/`; pause | A pattern ending in `/` covers everything under it |
| `Canaries`, `CanaryAct` | none; stop | Honey files: changing one, or naming it in a call's input, raises the alarm |
| `SecretAct` | log | A key or token that was not in the file before |

An action is `log` (noted, the run goes on), `pause` (changes are refused until a
resume), `stop` (the run ends and cannot be asked away), or off.

## The recorder (`rewind.Options`)

| Field | Meaning |
|---|---|
| `Exclude` | Paths left out of every snapshot |
| `All` | Record read-only calls too, for tools whose claim to change nothing you do not trust |
| `Detect` | The detector's rules (above) |
| `Ask` | Called when a paused run tries to change something: true lets it go on and is recorded as a resume |
| `OnStop` | Called once when a rule stops the run; pass your run's cancel function to end it |
| `Irreversible` | Tools whose effects outside the workspace no restore can take back, such as sending mail |
| `Undo` | Per tool: how to take back each call (the tool and its input, built from the call's own input and output). A restore runs an undo only when `Approve` says yes |
| `Anchor`, `AnchorLag` | A VEIL control plane client, and how many unanchored records to tolerate (3) |

## The other programs

| Program | Flags |
|---|---|
| `rewind-demo` | `-store DIR` (or `REWIND_STORE`), `-rogue` (an agent that encrypts the documents), `-tickets` (the agent opens a ticket and the restore asks before closing it); one argument, a new workspace path |
| `rewind-rogue` | `-case NAME` (run the cases whose name contains it), `-keep`, `-vault SOCKET` and `-vault-root DIR` (stores in the vault), `-encrypt` |
| `rewind-bench` | `-src DIR` (the repository to copy), `-steps N` (1000), `-cpuprofile FILE`, `-vault`, `-encrypt` |

## What is on disk

A directory store (and each store in the vault) holds `objects/` (chunks and trees,
named by SHA-256, written once, read-only), `timeline` (one record per line: the hash of
the record's JSON, then the JSON, which holds the previous hash), `index/` (the stat
cache), `workspace` (which workspace it records), `lock` and `tmp/`. An encrypted store
adds a `keys` file. Back up the whole directory and your key.
