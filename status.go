package rewind

import (
	"errors"
	"slices"

	"github.com/Vasant18/rewind/store"
)

// Errors from Check: states in which a timeline cannot say whether a run is
// halted, which a caller must not take for "it is not".
var (
	ErrNoRecords = errors.New("the store has no records")
	ErrSealed    = errors.New("the store is encrypted and was not unlocked: its alarms cannot be seen without the key")
)

// HaltedAlarm is an alarm that paused or stopped the run, and the record
// that raised it.
type HaltedAlarm struct {
	Seq int64
	store.Alarm
}

// Condition is what a timeline says about whether the run may go on.
type Condition struct {
	// Records is how many records the timeline has.
	Records int
	// Halted are the alarms that paused or stopped the run and that no
	// resume has followed, newest first. None means the run may go on.
	Halted []HaltedAlarm
	// Stopped is whether one of them stopped the run.
	Stopped bool
}

// Check reads a timeline and says whether the run is halted, as a recorder
// would when it starts, but without snapshotting or recording anything. It
// refuses a timeline it cannot see into: one with no records, and one with
// sealed records, whose alarms are hidden until the store is unlocked.
func Check(st *store.Store) (Condition, error) {
	rs := st.Records()
	if len(rs) == 0 {
		return Condition{}, ErrNoRecords
	}
	for _, r := range rs {
		if r.Sealed != nil {
			return Condition{Records: len(rs)}, ErrSealed
		}
	}
	c := Condition{Records: len(rs), Halted: halts(rs)}
	for _, h := range c.Halted {
		if h.Act == store.Stop {
			c.Stopped = true
		}
	}
	return c, nil
}

// halts walks a timeline back from its newest record to the last resume and
// collects the pause and stop alarms on the way. A resume ends a pause; a
// restore does not.
func halts(rs []store.Record) []HaltedAlarm {
	var out []HaltedAlarm
	for _, rec := range slices.Backward(rs) {
		if rec.Kind == store.Resume {
			break
		}
		for _, a := range rec.Alarms {
			if a.Act == store.Pause || a.Act == store.Stop {
				out = append(out, HaltedAlarm{rec.Seq, a})
			}
		}
	}
	return out
}
