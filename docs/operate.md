# Operating Rewind

What to watch, what to do when it speaks, and how to look after the record. Install and
topologies are in [deploy.md](deploy.md); every setting is in [configure.md](configure.md).

## Monitoring

Run `examples/rewind-check.sh` (a thin wrapper over `rewind status`) from cron or your
monitoring agent, as the user the agent runs as, with the workspace named explicitly and,
for an encrypted store, the key:

```sh
REWIND_VAULT=/run/rewind/vault.sock REWIND_KEY=/etc/rewind/key \
    examples/rewind-check.sh -workspace /srv/agent/workspace
```

It prints one line and exits:

| Exit | Line | Means | Do |
|---|---|---|---|
| 0 | `ok records=N verified=chain` | No unresumed alarm, and the record verified | Nothing |
| 1 | `halted alarm=N rule=R act=pause\|stop ...` | A rule paused or stopped the run and nobody resumed it | [A halted run](#a-halted-run) |
| 2 | `unknown: WHY` | It could not see the alarms, or could not trust them | [When it says unknown](#when-it-says-unknown). **Not fine.** Page someone. |

What it verifies: the hash chain and every object (as `rewind verify` does), and, if
`REWIND_ANCHOR` is set, the history against the control plane's copy; the line says
`verified=chain` or `verified=chain+anchors`. An edited or rewritten history is exit 2. A
**cut tail** (the newest records removed) leaves the chain whole, so only anchors catch it;
if you expect anchors, alert on `verified=chain`. A newest record that does not check is
refused and left untouched, because the store's own crash recovery would cut it off, and
that is the record an attacker edits to hide an alarm.

Cost: `status` verifies the whole store, about what `rewind verify` does (about 1 s for a
store of a 77-file repository, 8 s for a 58 MiB one). Every minute is fine for a small
store; for a large one, check every few minutes.

Also watch, with your usual tools:

- **`rewindd` is running** (`systemctl is-active rewindd`) and its journal. It logs to stderr:
  `serving ROOT on SOCKET`, `writer for WORKSPACE: uid N, pid P` and when the writer leaves.
- **Disk space** under `/var/lib/rewind` (the vault) or the cluster (ARK). Records are not
  pruned yet.
- **The agent's own refusals**: a recorder that cannot record refuses every later call
  (`rewind stopped recording: ...`). A run that suddenly refuses everything is a signal.

## A halted run

`rewind status` exits 1. Nothing has been lost yet; the run is paused or stopped.

1. **Read it.** `rewind -workspace W log` shows the alarm on its record; `show N` gives the
   call, its input and what it changed; `diff N [PATH]` shows the content.
2. **Find the first bad step.** `rewind -workspace W investigate` names it without a model
   and prints the restore command. With `-model anthropic` (key in `REWIND_ANTHROPIC_KEY`) a
   model adds an account; it is only a proposal, held to the timeline.
3. **Plan the restore.** `rewind -workspace W restore -before N -dry-run` lists every write,
   removal and creation. `-only-agent` keeps what a person changed in the meantime; a path
   changed by both is a conflict, listed and left unless you add `-force`.
4. **Restore.** `rewind -workspace W restore -before N`. It is checked by hash afterwards and
   recorded, so it can be undone the same way. Undos for outside effects (a ticket the agent
   opened) are listed by the command and run where the agent's tools are, each only if you
   approve it. A sent email or a deleted remote record cannot be taken back: the restore
   lists it as irreversible.
5. **Let the run go on, or close it.** A restore alone does not clear the alarm. `rewind
   -workspace W resume -note "who looked, and why"` does, and is recorded. A stop cannot be
   asked away in the agent; only a person's resume lifts it.
6. **Check.** `rewind -workspace W status` should say `ok`.

## When it says unknown

Exit 2 means Rewind could not tell. Read the reason after `unknown:`.

| Reason | Cause | What to do |
|---|---|---|
| `there is no store at ...` | Wrong path, or nothing was ever recorded there | Check `REWIND_STORE`; check the agent is recording |
| `the vault has no record of WORKSPACE` | Nothing was recorded for that workspace, by this user | Check `-workspace` (it is the exact path), and run as the agent's user |
| `with -vault, say which workspace` | No `-workspace` | Add it |
| `the store has no records` | A store that was opened and never recorded | The agent never started recording; find out why |
| `the store is encrypted and no key was given` | `REWIND_KEY` unset | Give the key; if it is lost, see [Keys](#keys) |
| `... is in use by another process` | A directory store held by a running recorder | Use the vault, or check between runs |
| `the record does not verify` or `the timeline cannot be read` | An object is damaged or missing, or the chain was edited | Treat the record as untrusted: `rewind verify` for details, then your incident process. Restore from your backup of the store directory or ARK. |
| `the newest record is incomplete or damaged` | A crash mid-write, or an edit that hides an alarm | Do not open the store to record yet; copy it aside for evidence, then `rewind verify`. A crash is the usual cause: the store's recovery drops that line on the next open. |
| `the record disagrees with its anchors` | History rewritten, cut or replaced | Treat as tampering: the control plane's copy is the reference |
| `the anchors could not be checked` | The control plane is unreachable, or the plane token is wrong | Fix the connection; until then the record is unverified |
| `rewind is not installed` | The wrapper cannot find the binary | Set `REWIND` or the `PATH` |

## Backing up Rewind's own state

- **The vault directory** (`/var/lib/rewind`, mode 700): back it up as the `rewind` user, or
  keep the record on ARK so the cluster is the backup. It holds every store, so a restore of
  the vault directory returns every agent's history. The vault locks it and keeps one
  writer per workspace, so copy it while no agent is recording or take a filesystem snapshot.
- **The keys.** The private key opens the stores; the recovery key opens them too. Without
  every key, an encrypted record is lost. Keep a copy of each where the agent's machine
  cannot reach it.
- **A head hash** of each store, kept elsewhere, is the cheap defence against a cut tail if
  you do not run anchors: `rewind verify` prints it (`head 492e0b5f...`).

## Restore drill

Do this once a quarter, on a real workspace copy, so the first time is not the bad day.

```sh
# 1. a scratch copy of a workspace, and a record of it
cp -R /srv/agent/workspace /tmp/drill-ws && rewind -store /tmp/drill-store snapshot /tmp/drill-ws
# 2. something goes wrong
rm -rf /tmp/drill-ws/docs
rewind -store /tmp/drill-store snapshot /tmp/drill-ws          # records the drift and the alarm
rewind -store /tmp/drill-store status                          # exit 1, halted
# 3. put it back
rewind -store /tmp/drill-store investigate
rewind -store /tmp/drill-store restore -before 2
rewind -store /tmp/drill-store resume -note "drill"
rewind -store /tmp/drill-store status                          # exit 0, ok
diff -r /srv/agent/workspace /tmp/drill-ws && echo "restored exactly"
```

And once a quarter run the rogue-agent suite on the build you deploy: `rewind-rogue` must
print `14 of 14 attacks caught and undone exactly; 6 of 6 ordinary tasks raised nothing`.

## Upgrading

The store has no format version yet. The timeline is read strictly, and a newest record a
build cannot parse looks like the line a crash leaves: a build that opens the store to
record **cuts it off**. So never run an older build over a store a newer one has written, and
never roll back by pointing the old binary at the new vault directory.

1. Read the [changelog](../CHANGELOG.md) for format changes.
2. Install the new binaries beside the old ones. Run `rewind verify` and `rewind status`
   with the new build on a **copy** of the vault directory first.
3. Stop the agents, replace `rewind` and `rewindd`, restart `rewindd` (it keeps no state
   but its stores), start the agents.
4. Keep the previous binaries, and a copy of the vault directory from before the upgrade,
   until a drill has passed.

## Keys

- **Rotation:** recipients are fixed when a store is created (`-key`, `-encrypt-to`).
  Adding a recipient to an existing store, or re-wrapping its data key, is planned. Until
  then, the way to change keys is to start a new store with the new keys and keep the old
  one, with its key, for as long as you need its history.
- **Lost key:** a store encrypted to a lost key and no other is unreadable. That is the point
  of encrypting it.
- **A stolen private key** opens the stores it was a recipient of. Start new stores under a
  new key and treat what the old ones held as exposed.

## Common failures

| You see | Cause | What to do |
|---|---|---|
| `rewind stopped recording: ...` in the agent | A snapshot or a record could not be written (disk full, store deleted, anchor refused) | Fix the cause; the run is refused until a recorder starts again. Rewind fails closed on purpose. |
| `process N is recording WORKSPACE; restart rewindd to clear a lease it should not hold` | A process holds the writer lease, perhaps a crashed one, or one that connected first | Restart `rewindd`. Preventing it needs the agent's tools to run as a user of their own. |
| `the store ... is inside the workspace ..., where the agent could reach it` | `REWIND_STORE` points into the folder being recorded | Move the store outside the workspace |
| `store ... is in use by another process` | A directory store is locked by a recorder | Use the vault for monitoring; or wait |
| `PROBLEM: ...` from `verify` | A damaged object, a missing object, a broken chain | The record cannot be trusted past that point; restore the store from backup or ARK |
| `note: N temp files left by interrupted writes` | A recorder was killed mid-write | Harmless; the next recording cleans them |
| `skipped: ...` after `snapshot` | A pipe, socket or unreadable file in the workspace | Fine; they are not recorded and are listed in the record |
| A killed restore left `*.rewind-*.tmp` files | The restore was interrupted | A full restore removes them; `-only-agent` keeps them as a change made outside the agent |

## What the check does not cover

It sees what was recorded. A recorder that was never started, a process Rewind does not
wrap (without the timer), and damage between two snapshots are invisible until the next one.
It is a smoke alarm for the record, not for the agent: for traffic to the model and the
tools, put [VEIL](https://github.com/Vasant18/Veil) in front.
