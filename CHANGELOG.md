# Changelog

## v0.1.0

First public release.

- A recorder (`rewind.New`, `rec.Wrap`) that runs every tool call that can change files
  between two snapshots, in an append-only, content-addressed, hash-chained store, and
  records what changed outside the agent as drift.
- A detector for mass deletion, files rewritten into random-looking bytes, one extension
  added to many files, a honey file touched, protected paths changed and secrets written;
  each rule logs, pauses or stops the run.
- Exact restore to before or after any step, `-only-agent`, a dry run, a check by hash, and
  restores that can be undone; undos for effects outside the workspace, each approved.
- Triage that names the first bad step with no model, and an investigator agent on WAYNE
  held to the timeline.
- The vault `rewindd`, run as its own user, so the agent's user cannot change or delete the
  record; encryption at rest with an X-Wing (ML-KEM-768 + X25519) key wrap; anchors of the
  chain in a VEIL control plane; a store on an ARK cluster.
- The `rewind` command (`snapshot`, `log`, `show`, `diff`, `restore`, `resume`,
  `investigate`, `verify`, `status`, `keygen`), `rewindd`, `rewind-demo`, `rewind-rogue` and
  `rewind-bench`; `-version` on all of them.
- `rewind status` and `examples/rewind-check.sh`: one line and an exit code for monitoring,
  which verifies the record first and never says ok when it cannot see.
- Release tarballs, a container image, a vault and agent Compose demo, and systemd units.
