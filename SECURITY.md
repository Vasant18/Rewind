# Security

Rewind is an early release (v0.1). It has been tested hard (a rogue-agent suite, kill
tests, fuzzers, a two-user container test) and has not had an independent security audit.

## Reporting a problem

Please report a vulnerability privately through GitHub's "Report a vulnerability"
button on this repository's Security tab (a private advisory), not in a public issue.
Say what you found, the version, and how to reproduce it. You will get an answer within a
week.

## What Rewind is built to withstand

An AI agent, or a process it runs, that damages or wipes the files it works on, and then
tries to hide it: by deleting the record, editing it, or making a clean-looking history.
The design is in [DESIGN.md](DESIGN.md); the vault, encryption and anchoring are in
[docs/how-it-works.md](docs/how-it-works.md).

## What it does not cover

- **A store beside the workspace** can be deleted by a shell running as the same user;
  Rewind then refuses every later call. Use the vault (`rewindd`), run as another user.
- **The recorder runs in the agent's process.** A debugger attached to it can make it lie.
  Keep `ptrace_scope` at 1 or more on Linux, or run the agent's tools as a user of their own.
- **A hash chain shows an edit; it does not stop one.** Whoever can write the store can
  cut its newest records. Only anchors in a VEIL control plane, or a head hash you keep
  elsewhere, see a cut tail. `rewind status` says `verified=chain` or `verified=chain+anchors`.
- **A newest record that does not check is cut off when a build opens the store to record**
  (it is what a crash leaves). `rewind status` refuses it and leaves it as it is.
- **One vault is one daemon on one machine.** A process of the agent's user that connects
  first can hold the writer lease; recording then fails closed and the vault's log names it.
- **Effects outside the workspace** (a sent email, a deleted remote record) cannot be taken
  back unless you gave that tool an undo and approve it.
- **Keys.** Lose every key and an encrypted record is lost; a stolen private key opens the
  stores it was a recipient of.
- The investigator that can ask a model has only been tested with scripted models.
