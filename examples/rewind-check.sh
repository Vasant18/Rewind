#!/bin/sh
# Tells monitoring whether a Rewind record needs a person.
#
#   rewind-check.sh            uses REWIND_STORE / REWIND_VAULT as `rewind` does
#
# Exit 0: nothing needs attention.
# Exit 1: an alarm that pauses or stops the agent has not been followed by a resume.
# Exit 2: the record cannot be read, or does not verify.
# Run it from cron or your monitoring agent; `rewind snapshot` itself exits 0 even
# when it raises an alarm.
set -u
REWIND=${REWIND:-rewind}

log=$($REWIND log 2>&1) || { echo "rewind-check: cannot read the record: $log"; exit 2; }
$REWIND verify >/dev/null 2>&1 || { echo "rewind-check: the record does not verify"; exit 2; }

printf '%s\n' "$log" | awk '
  / ALARM (pause|stop):/ { alarm = NR; line = $0 }
  $2 == "resume"         { resumed = NR }
  END {
    if (alarm > resumed) { print "rewind-check: unhandled alarm:" line; exit 1 }
  }'
status=$?
[ "$status" -eq 0 ] && echo "rewind-check: ok"
exit "$status"
