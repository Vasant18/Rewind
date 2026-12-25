# Roadmap and known gaps

What Rewind does not do yet. Each item is something to plan around today.

| Gap | What it means today | Status |
|---|---|---|
| **Detector settings are in Go** | The command line uses the default thresholds and plants no honey files. Tuning, honey files and per-rule actions need `rewind.Options.Detect` in a Go agent. | planned: a config file and flags |
| **`rewind snapshot` exits 0 on an alarm** | The alarm is a record. Use `rewind status` (or `examples/rewind-check.sh`) for a monitor. | planned: a non-zero exit from `snapshot` |
| **Timer mode cannot stop a process** | Snapshots on a timer see what changed since the last one, and can restore it. A stop or a pause only holds a wrapped agent. | planned: a recording wrapper for agents that are not Go (an MCP shell wrapper) |
| **No store format version** | Upgrades are checked with `rewind verify` on a copy, and a newer record is cut off by an older build that opens the store to record. | planned: an explicit format version |
| **Records are never pruned** | A store grows with what agents change; there is no retention rule. Every new object takes at least one 4 KiB block. | planned: retention, and packing small objects |
| **Recipients are fixed at creation** | A new key or a new recovery key means a new store. | planned: add a recipient, re-wrap the data key |
| **A directory store is locked while a recorder runs** | `rewind status` cannot read it during a run and says `unknown`. | planned: a read-only reader; use the vault today |
| **A cut tail is invisible without anchors** | The chain is whole after the newest records are removed. | known: anchors, or a head hash kept elsewhere |
| **The recorder is in the agent's process** | A debugger attached to it can make it lie. | known: `ptrace_scope`, or run the tools as another user |
| **One vault, one machine** | The vault is one daemon; a same-user process that connects first can hold a workspace's writer lease. | planned: tools run as a user of their own |
| **ARK limits** | An object over 4 MiB (an ARK chunk) is refused; one writer at a time; a store with very many records reads every record's manifest on open. | planned |
| **The investigator has never met a live model** | It is tested with scripted models that agree, disagree, name a step outside the incident, or give no verdict. | planned: an evaluation against a live model |
| **No metrics endpoint** | Health is read from `rewind status` and the vault's journal. | planned: Prometheus metrics |
| **Unsigned releases** | Tarballs carry SHA-256 sums; they are not signed. | planned |
| **Linux and macOS only** | The vault names each connection through the kernel (`SO_PEERCRED`, `LOCAL_PEERCRED`). | out of scope |
