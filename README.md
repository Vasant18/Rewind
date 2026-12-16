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
| M2 | Restore | |
| M3 | Detector | |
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
```

## Tests

```
go test ./...
```

Offline, no network, no model.
