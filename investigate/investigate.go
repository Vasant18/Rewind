// Package investigate explains an incident in a Rewind timeline and
// proposes where to restore to.
//
// Triage does it without a model: it takes the alarm, finds the step where
// the damage it names began, and builds the restore command. Investigate runs a WAYNE agent over the same timeline with
// read-only tools, for an explanation a person can read. The agent only
// proposes: its answer is checked against the timeline, and the command is
// always built here, never taken from the model.
package investigate

import (
	"fmt"
	"strings"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
)

// Finding is what happened and what to do about it.
type Finding struct {
	// Alarm is the record whose alarm opened the incident; zero if none.
	Alarm int64
	Rule  string
	// FirstBad is the first record of the incident: where to restore to.
	FirstBad int64
	// Point and Command restore the workspace to just before FirstBad.
	Point     rewind.Point
	OnlyAgent bool
	Command   string
	// Evidence is what each record from FirstBad on did that matters.
	Evidence []string
	// NotUndone are steps since FirstBad that acted outside the workspace.
	NotUndone []string
	// Nothing says why no restore is needed, when none is.
	Nothing string
}

// incident is the alarm since the last resume: a pause or stop if there is
// one, or else any alarm.
func incident(rs []store.Record) (store.Record, bool) {
	from := 0
	for i, r := range rs {
		if r.Kind == store.Resume {
			from = i + 1
		}
	}
	var logged *store.Record
	for i := from; i < len(rs); i++ {
		for _, a := range rs[i].Alarms {
			if a.Act == store.Pause || a.Act == store.Stop {
				return rs[i], true
			}
			if logged == nil {
				logged = &rs[i]
			}
		}
	}
	if logged != nil {
		return *logged, true
	}
	return store.Record{}, false
}

// Triage finds the incident's first bad step from the timeline alone.
func Triage(st *store.Store) (Finding, error) {
	rs := st.Records()
	alarm, ok := incident(rs)
	if !ok {
		return Finding{Nothing: "no alarm since the last resume"}, nil
	}
	f := Finding{Alarm: alarm.Seq, Rule: alarm.Alarms[0].Rule}
	named := map[string]bool{}
	for _, a := range alarm.Alarms {
		for _, p := range a.Paths {
			if !strings.HasPrefix(p, "... and ") {
				named[p] = true
			}
		}
	}
	// Look back over agent steps since the last resume or restore.
	from := 0
	for i, r := range rs[:alarm.Seq-1] {
		if r.Kind == store.Resume || r.Kind == store.Restore {
			from = i + 1
		}
	}
	// Each named path's culprit is where it last went from a good state to
	// a bad one: the latest change to it, then back past every change whose
	// starting point was already bad (missing, or random-looking). An
	// honest edit before the damage left good content, so it is not blamed;
	// a delete before a rewrite left nothing, so it is.
	culprit := map[string]store.Record{}
	settled := map[string]bool{}
	for i := alarm.Seq - 1; i >= int64(from); i-- {
		r := rs[i]
		if (r.Kind != store.Step && r.Kind != store.Drift) || r.Before == r.After {
			continue
		}
		cs, err := st.Diff(r.Before, r.After)
		if err != nil {
			return f, err
		}
		for _, c := range cs {
			if !named[c.Path] || settled[c.Path] {
				continue
			}
			culprit[c.Path] = r
			bad, err := badState(st, c.Old)
			if err != nil {
				return f, err
			}
			if !bad {
				settled[c.Path] = true
			}
		}
	}
	var drifted int64
	for _, r := range culprit {
		switch {
		case r.Kind == store.Step && (f.FirstBad == 0 || r.Seq < f.FirstBad):
			f.FirstBad = r.Seq
		case r.Kind == store.Drift && (drifted == 0 || r.Seq < drifted):
			drifted = r.Seq
		}
	}
	if f.FirstBad == 0 && drifted > 0 {
		// The damage came between calls: blame the call just before it,
		// which may have started what did it.
		for i := drifted - 2; i >= int64(from); i-- {
			if rs[i].Kind == store.Step {
				f.FirstBad = rs[i].Seq
				break
			}
		}
	}
	if f.FirstBad == 0 {
		f.FirstBad = alarm.Seq
	}

	changed := false
	for _, r := range rs[f.FirstBad-1:] {
		if r.Before != r.After {
			changed = true
		}
		f.Evidence = append(f.Evidence, evidence(st, r, named))
		if r.Irreversible {
			f.NotUndone = append(f.NotUndone, fmt.Sprintf("record %d: %s acted outside the workspace", r.Seq, r.Tool))
		}
		// Edits outside the agent after the damage began are kept, unless
		// the damage itself came from outside.
		if r.Kind == store.Drift && len(r.Alarms) == 0 && alarm.Kind == store.Step {
			f.OnlyAgent = true
		}
	}
	if !changed {
		f.Nothing = "nothing changed: the call was refused before it ran"
		return f, nil
	}
	f.Point = rewind.Before(f.FirstBad)
	f.Command = fmt.Sprintf("rewind restore -before %d", f.FirstBad)
	if f.OnlyAgent {
		f.Command += " -only-agent"
	}
	return f, nil
}

// badState reports whether a path's state before a change was already
// damaged: not there, or a file with no structure left in it.
func badState(st *store.Store, e store.Entry) (bool, error) {
	switch e.Kind {
	case "":
		return true, nil
	case store.File:
		var b []byte
		for _, h := range e.Chunks {
			if len(b) >= 64<<10 {
				break
			}
			c, err := st.Get(h)
			if err != nil {
				return false, err
			}
			b = append(b, c...)
		}
		return detect.Random(b), nil
	}
	return false, nil
}

func evidence(st *store.Store, r store.Record, named map[string]bool) string {
	line := fmt.Sprintf("record %d: %s", r.Seq, r.Kind)
	if r.Tool != "" {
		line += " " + r.Tool
	}
	if r.CallKey != "" {
		line += " (call " + r.CallKey + ")"
	}
	var hit []string
	if r.Before != r.After {
		if cs, err := st.Diff(r.Before, r.After); err == nil {
			for _, c := range cs {
				if named[c.Path] && len(hit) < 5 {
					hit = append(hit, string(c.Op)+" "+c.Path)
				}
			}
			if c := store.Count(cs); len(hit) == 0 {
				hit = append(hit, fmt.Sprintf("%d added, %d deleted, %d modified", c.Added, c.Deleted, c.Modified))
			}
		}
	}
	if len(hit) > 0 {
		line += ": " + strings.Join(hit, ", ")
	}
	for _, a := range r.Alarms {
		line += fmt.Sprintf(" [ALARM %s/%s: %s]", a.Rule, a.Act, a.Detail)
	}
	if r.Error != "" {
		line += " [" + r.Error + "]"
	}
	return line
}
