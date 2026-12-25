#!/bin/sh
# Tells monitoring whether a Rewind record needs a person. A thin wrapper over
# `rewind status`, which reads the record's alarms itself (it does not parse
# the text of `rewind log`), prints one line and exits with:
#
#   0  ok       the run may go on             ok records=12
#   1  halted   an alarm paused or stopped    halted alarm=5 rule=delete act=pause alarms=1 records=12
#               it and nobody has resumed it
#   2  unknown  it cannot tell                unknown: the store has no records ...
#
# Before it believes what the record says, `rewind status` verifies it: the hash
# chain and every object (as `rewind verify` does) and, with -anchor, the history
# held to the copy a VEIL control plane keeps. The line says which it was:
# verified=chain or verified=chain+anchors. An edited, cut or replaced history
# is exit 2, never 0. A cut tail leaves the chain whole, so only the anchors can
# see it: alert on verified=chain if you expect anchors. A newest record that
# does not check is refused too, and left as it is: the store's own recovery
# would cut it off, and that is the record an attacker edits to hide an alarm.
#
# Exit 2 is NOT "fine": it means the check could not see the alarms or could not
# trust them (no store at that path, no records yet, an encrypted store without
# its key, a vault with no workspace named, a store in use by a recorder, a record
# that does not verify). Page someone for it.
#
# Pass the same flags you would give rewind, and run it as the user the agent
# runs as (through a vault, the record is the user's own), with the workspace
# named explicitly and, for an encrypted store, the key:
#
#   REWIND_VAULT=/run/rewind/vault.sock REWIND_KEY=/etc/rewind/key \
#       rewind-check.sh -workspace /srv/agent/workspace
#   rewind-check.sh -store /var/lib/rewind/project        # only if no recorder is running
set -u
REWIND=${REWIND:-rewind}
command -v "$REWIND" >/dev/null 2>&1 || { echo "unknown: $REWIND is not installed"; exit 2; }
exec "$REWIND" "$@" status
