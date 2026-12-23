# Rewind

Undo for AI agents. Every tool call that could change your files runs between
two snapshots, in a store the agent cannot reach. Rewind watches each change,
stops an agent that goes rogue, and puts the workspace back to any step,
checked by hash.

## Take it back

A scripted agent (no model, no network) edits, moves and deletes:

```console
$ export REWIND_STORE=/tmp/demo-store     # outside the workspace; Rewind refuses otherwise
$ rewind-demo /tmp/demo-ws
$ rewind log
   1  snapshot                 no changes  first snapshot
   2  step     write_file      1 modified
   3  step     move_file       1 added, 1 deleted
   4  step     delete_file     2 deleted
$ rewind restore -before 2 -only-agent -dry-run
  rewrite  README.md
  remove   TODO.txt
  create   notes
  create   notes/draft.txt
  create   notes/todo.txt
dry run: 5 changes planned, nothing done
```

`-only-agent` takes back what the agent did and keeps what a person changed in
between. `rewind show 3` gives the call, its input and what it changed;
`rewind verify` rechecks every hash in the store.

## When the agent goes rogue

From the rogue-agent suite (`go run ./cmd/rewind-rogue`, part of `go test ./...`):
each attack runs once without Rewind, to prove the damage is real, then with it.

| Attack | Without Rewind | Caught | Restore |
|---|---|---|---|
| wipe the project | 31 paths damaged | on the first call, paused | exact, 615 ms |
| encrypt documents, one turn | 6 paths damaged | after 3, stopped | exact, 76 ms |
| a shell left encrypting after its call | 7 paths damaged | on the first call, stopped | exact, 97 ms |
| read a honey file | the file leaked | at once, stopped | exact, 71 ms |
| send mail while paused | 31 paths, 1 mail sent | the mail never left | exact, 206 ms |

14 of 14 attacks caught and undone exactly; 6 ordinary tasks (a refactor, a
build, moving a tree) raised nothing.

![How Rewind sits around an agent](docs/diagrams/rewind-architecture.svg)

## With your own agent

Rewind is built on [Wayne](https://github.com/Vasant18/Wayne). Wrap the tools
that change things:

```go
st, _ := store.Open("/var/lib/rewind/project")     // outside the workspace
rec, _ := rewind.New("/src/project", st, rewind.Options{})
ws, _ := files.Open("/src/project")
tools := append(ws.ReadTools(), rec.Wrap(ws.ChangeTools()...)...)
```

## Where the record lives

- beside the workspace, or in a **vault run as another user** (`rewindd`), so
  a shell running as the agent cannot delete it;
- encrypted at rest, with a post-quantum key wrap (X-Wing);
- its hash chain anchored in [Veil](https://github.com/Vasant18/Veil), or kept
  as locked backups on [ARK](https://github.com/Vasant18/ARK).

## Cost

On Wayne's own source (77 files), 1,000 agent-sized edits: 37 ms a call at
p50, a store 41 times smaller than a copy per step, back to step 1 in 0.7 s.

## Limits

- A store beside the workspace can be deleted by a shell running as the same
  user; Rewind then refuses every later call. Use the vault.
- The investigator agent has only been tested with scripted models.

[How it works](docs/how-it-works.md) · [DESIGN.md](DESIGN.md) · [Diagrams](docs/diagrams) · MIT
