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
# Exit 2 is NOT "fine": it means the check could not see the alarms (no store at
# that path, no records yet, an encrypted store without its key, a vault with no
# workspace named, a store in use by a recorder). Page someone for it.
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
