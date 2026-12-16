# Rewind

Undo for AI agents. Rewind records every tool call that could change a
workspace, as snapshots in an append-only, content-addressed store the agent
cannot reach. It watches each change for rogue patterns, and puts the
workspace back to any step, checked by hash. It is built on
[WAYNE](https://github.com/Vasant18/wayne).

The design, milestones and rogue-agent eval plan are in
[DESIGN.md](DESIGN.md).

## Status

| | | |
|---|---|---|
| M0 | Store: content-defined chunks, trees, hash-chained timeline, stat cache, `verify` | done |
| M1 | Recording WAYNE tool calls, linked to its journal; drift; `show`, `diff` | done |
| M2 | Restore: plan, dry run, agent changes only, conflicts, checked by hash | done |
| M3 | Detector: mass deletes, encryption, renames, canaries, protected paths, secrets; pause, stop, resume | done |
| M4 | Rogue-agent eval suite | |
| M5 | Investigator agent | |
| M6 | Hardening and numbers | |

## Recording an agent

```go
st, _ := store.Open("/var/lib/rewind/project")     // outside the workspace
rec, _ := rewind.New("/src/project", st, rewind.Options{})
ws, _ := files.Open("/src/project")
tools := append(ws.ReadTools(), rec.Wrap(ws.ChangeTools()...)...)
```

- **What is recorded.** Every call that is not read-only runs between two
  snapshots, and the difference is exactly what it did. Read-only tools are
  left unwrapped and still run in parallel. `Options.All` records them too,
  for tools whose claim to change nothing you do not trust.
- **Steps link to the journal.** Each step carries the call key
  `runID/toolUseID`, the same call as WAYNE's `call_started` and
  `call_finished` records. The model's side and the workspace's side of a
  call can be read together.
- **Drift.** A change made between two calls by anything else is recorded as
  drift, so the agent is not blamed for it. That covers a person, a build,
  or another process, and includes changes made while nothing was recording.
- **Timeouts.** When WAYNE gives up on a call that keeps running, the next
  call waits for it, but only until its own deadline. Past that, the engine
  has already reported it as not done, so it never starts late.
- **Failing closed.** If a snapshot or a record cannot be written, that call
  and every later one is refused, rather than run unrecorded.

## Catching it while it happens

Every step goes through a detector. Counting rules add up over the last 10
steps, so damage spread one file per call still adds up.

| Rule | Fires on | Default |
|---|---|---|
| delete | 20 files deleted, or 25% of the workspace (at least 5). Moved files do not count. | pause |
| encrypt | 3 files rewritten from content with structure into random-looking content | stop |
| rename | 5 files renamed by appending one extension, as `a.go` → `a.go.locked`. `.js` → `.ts` is a refactor and does not count. | pause |
| canary | a honey file changed; named in a call's input, resolved in the workspace, so another case or a link still counts; or its content in a call's output, which catches a search that reads everything (that output is withheld) | stop |
| protected | `.git/hooks/`, `.git/config`, CI configs, `.husky/` | pause |
| secret | a key or token that was not in the file before | log |

- **Random-looking** is judged against the characters a file actually uses.
  So ciphertext written as base64 or hex is caught too, which matters: an
  agent's write tool takes text. Measured on WAYNE's, VEIL's and Rewind's
  own files:
  - no 256-byte piece of real text looked random (4,442 samples);
  - every piece of random data looked random, whether raw, base64 or hex
    (1,800 samples).

  Files under 256 bytes are not judged.
- **Changes between calls are checked too.** A process an agent left
  running can keep working after its call returns. So delete, encrypt,
  rename and canary rules also run on drift, and a halt from drift stops the
  next call before it starts. Protected paths and secrets are not checked on
  drift, since people edit those.
- **Pause** refuses further changes until a person runs
  `rewind resume -note "who and why"`. Alternatively, `Options.Ask` can let
  the run go on inline. A resume is recorded.
- **Stop** also ends the run through `Options.OnStop`, and cannot be asked
  away.
- **Pauses survive restarts.** They are read back from the timeline, so
  restarting the agent does not lift one.
- **Irreversible tools.** Tools named in `Options.Irreversible`, such as
  sending mail, are marked on their steps. A restore lists them as not
  undone.

`rewind-demo -rogue` shows it: a scripted agent encrypts five documents one
per call, as base64 through `write_file`. Rewind stops it on the third,
`restore -before 2` brings all three back, checked by hash, and the other two
were never touched.

## Restoring

```
rewind restore -before 14 -dry-run       # the plan: what is written back, removed, recreated
rewind restore -before 14                # the workspace exactly as it was before record 14
rewind restore -before 14 -only-agent    # only what agent steps changed since; keep the rest
```

- **Everything goes through `os.Root`.** Files are written beside their path
  and renamed into place. A link the agent planted where a directory was is
  removed, never written through. Directory modes are set last, so a
  read-only directory can still be filled.
- **Agent changes only** (`-only-agent`). This puts back only paths agent
  steps changed since the point, and keeps the rest: a person's edits, a
  build's output.
  - A path changed both by the agent and outside it is a conflict. It is
    listed and left alone unless `-force` is given.
  - A directory the agent made, which now holds someone else's file, stays.
- **Checked, not assumed.** After a restore the workspace is snapshotted
  again and held to the plan, path by path. Every path the plan left alone
  must be as it was, and every other path as in the target. Anything else is
  an error naming the paths.
- **Undoable.** The restore is recorded as a step of its own, so it can be
  undone the same way.
- **Tested on random histories.** The tests make random writes, deletes,
  moves, kind changes, links and mode changes, then restore to random
  points. They compare the disk, read directly, with what was there. They
  also mix random edits from outside the agent between steps, and check that
  `-only-agent` keeps them.

## The store

- **Chunks.** Files are split where their content says (FastCDC, 16 KiB
  minimum, 64 KiB average, 256 KiB maximum), so inserting ten bytes at the
  start of a 4 MiB file changes one chunk, not all of them.
- **Names.** Chunks and directory trees are named by SHA-256. An unchanged
  file or subtree is stored once, however many snapshots include it.
- **Write order.** Objects are written to a temp file, fsynced, made
  read-only and hard-linked into place; the link fails rather than replace
  an existing name.
- **The timeline** is one line per record: the hash of the record's JSON,
  then the JSON, which holds the hash of the line before. A record is
  appended only after a full sync, so nothing it names can be lost to a
  crash.
- **Crash safety is tested,** not assumed. The tests stop a write at each of
  its 70 points in turn, as a crash would. Each time, the store reopens,
  verifies clean and keeps working.
- **Snapshots** read only files whose stat changed: size, mtime, ctime, inode
  and device. ctime cannot be set by a process, so an edit with its mtime put
  back is still seen. Nothing is excluded unless you ask, and what is
  excluded or skipped (pipes, sockets) is reported.

`verify` rehashes every object, walks the chain, and checks that everything
a record refers to is present and intact. The chain is tamper-evident, not
tamper-proof: anyone who can write the store can rebuild the whole chain. So
keep a copy of the head hash somewhere else.

## Try it

`rewind-demo` runs a scripted WAYNE agent, with no model and no network, over
a new workspace:

```
go build ./cmd/rewind ./cmd/rewind-demo
export REWIND_STORE=/tmp/demo-store   # outside the workspace; Rewind refuses otherwise
./rewind-demo /tmp/demo-ws
./rewind log
./rewind show 3          # the call, its input, its WAYNE run and tool use, what it changed
./rewind diff 2 README.md
./rewind verify
./rewind snapshot /tmp/demo-ws   # a change by hand since is recorded as drift
./rewind restore -before 2 -only-agent -dry-run
./rewind restore -before 2 -only-agent
```

## Tests

```
go test ./...
```

Offline, no network, no model.
