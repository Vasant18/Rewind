package rewind

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/Vasant18/rewind/restore"
	"github.com/Vasant18/rewind/store"
)

// Point names a recorded state: the workspace just before record Seq, or
// with After, just after it.
type Point struct {
	Seq   int64
	After bool
}

// Before is the workspace just before record seq.
func Before(seq int64) Point { return Point{Seq: seq} }

// After is the workspace just after record seq.
func After(seq int64) Point { return Point{Seq: seq, After: true} }

func (p Point) String() string {
	if p.After {
		return fmt.Sprintf("after record %d", p.Seq)
	}
	return fmt.Sprintf("before record %d", p.Seq)
}

// RestoreOptions change what a restore does.
type RestoreOptions struct {
	// OnlyAgent puts back only paths agent steps changed since the point,
	// keeping changes made outside the agent: a person's edits, a build.
	OnlyAgent bool
	// Force restores paths both changed, which OnlyAgent leaves alone.
	Force bool
	// DryRun plans and changes nothing.
	DryRun bool
}

// Restored is what a restore planned and did.
type Restored struct {
	Plan   restore.Plan
	Record store.Record // the restore's own record; zero on a dry run
	// Irreversible are the steps since the point that did something no
	// restore can take back.
	Irreversible []store.Record
}

// Restore puts the workspace back to a recorded point and checks the
// result against the plan by hash. The restore is recorded too, so it can
// itself be undone.
func (r *Recorder) Restore(to Point, opt RestoreOptions) (Restored, error) {
	r.turn <- struct{}{}
	defer func() { <-r.turn }()
	var out Restored
	if err := r.Err(); err != nil {
		return out, err
	}
	target, err := r.point(to)
	if err != nil {
		return out, err
	}
	// Changes since the last record were made outside the agent. A restore
	// records them as drift first; a dry run, which records nothing, only
	// counts them.
	now, err := r.sn.Snapshot()
	if err != nil {
		return out, err
	}
	pending := now.Root != r.last
	if !opt.DryRun {
		if err := r.drift(now, "changed outside the agent", true); err != nil {
			return out, err
		}
		pending = false
	}
	var scope *restore.Scope
	if opt.OnlyAgent {
		if scope, err = r.scope(to); err != nil {
			return out, err
		}
		if pending {
			cs, err := r.st.Diff(r.last, now.Root)
			if err != nil {
				return out, err
			}
			for _, c := range cs {
				scope.Outside[c.Path] = true
			}
		}
		scope.Force = opt.Force
	}
	if out.Plan, err = restore.Make(r.st, now.Root, target, scope); err != nil {
		return out, err
	}
	for _, rec := range r.since(to) {
		if rec.Irreversible {
			out.Irreversible = append(out.Irreversible, rec)
		}
	}
	if opt.DryRun {
		return out, nil
	}

	applyErr := restore.Apply(r.ws, r.st, out.Plan)
	after, err := r.sn.Snapshot()
	if err != nil {
		return out, r.stop(fmt.Errorf("the restore ran but the result could not be recorded: %w", errors.Join(applyErr, err)))
	}
	checkErr := applyErr
	if checkErr == nil {
		checkErr = r.check(out.Plan, after.Root)
	}
	rec := store.Record{Kind: store.Restore, Before: now.Root, After: after.Root, Note: note(to, opt, out.Plan)}
	if checkErr != nil {
		rec.Error = checkErr.Error()
	}
	if rec, err = r.changed(r.record(rec, after)); err == nil {
		rec, _, err = r.st.Append(rec)
	}
	if err != nil {
		return out, r.stop(fmt.Errorf("the restore ran but was not recorded: %w", err))
	}
	r.last = after.Root
	out.Record = rec
	return out, checkErr
}

func (r *Recorder) point(to Point) (store.Hash, error) {
	rs := r.st.Records()
	if to.Seq < 1 || to.Seq > int64(len(rs)) {
		return store.Hash{}, fmt.Errorf("no record %d: the timeline has records 1 to %d", to.Seq, len(rs))
	}
	rec := rs[to.Seq-1]
	if to.After {
		return rec.After, nil
	}
	if rec.Before.IsZero() {
		return store.Hash{}, fmt.Errorf("record %d is the first snapshot, with nothing before it: restore after it instead", to.Seq)
	}
	return rec.Before, nil
}

// since is the records after the point.
func (r *Recorder) since(to Point) []store.Record {
	from := to.Seq
	if to.After {
		from++
	}
	return r.st.Records()[from-1:]
}

// scope sorts every path changed since the point by who changed it.
func (r *Recorder) scope(to Point) (*restore.Scope, error) {
	s := &restore.Scope{Agent: map[string]bool{}, Outside: map[string]bool{}}
	for _, rec := range r.since(to) {
		if rec.Before.IsZero() {
			continue
		}
		cs, err := r.st.Diff(rec.Before, rec.After)
		if err != nil {
			return nil, err
		}
		into := s.Outside
		if rec.Kind == store.Step { // resumes and refused calls change nothing
			into = s.Agent
		}
		for _, c := range cs {
			into[c.Path] = true
		}
	}
	return s, nil
}

// check holds the workspace to the plan: every path the plan left alone is
// as it was, every other path as in the target. The plan names each path it
// leaves alone, so they are matched exactly; only a removed directory
// accounts for what was in it.
func (r *Recorder) check(pl restore.Plan, got store.Hash) error {
	touched, removed, left := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, a := range pl.Actions {
		touched[a.Path] = true
		if a.Kind == restore.Remove {
			removed[a.Path] = true
		}
	}
	for _, s := range append(pl.Conflicts, pl.Kept...) {
		left[s.Path] = true
	}
	var bad []string
	vsTarget, err := r.st.Diff(got, pl.Target)
	if err != nil {
		return err
	}
	for _, c := range vsTarget {
		if !left[c.Path] {
			bad = append(bad, c.Path+" is not as in the target")
		}
	}
	vsBefore, err := r.st.Diff(pl.Current, got)
	if err != nil {
		return err
	}
	for _, c := range vsBefore {
		if !touched[c.Path] && !under(removed, c.Path) {
			bad = append(bad, c.Path+" changed though the plan did not touch it")
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the restored workspace does not match the plan: %s", strings.Join(bad, "; "))
	}
	return nil
}

// under reports whether p or a directory above it is in set.
func under(set map[string]bool, p string) bool {
	for q := p; q != "." && q != "/"; q = path.Dir(q) {
		if set[q] {
			return true
		}
	}
	return false
}

func note(to Point, opt RestoreOptions, pl restore.Plan) string {
	n := "restored to " + to.String()
	if opt.OnlyAgent {
		n += ", agent changes only"
	}
	if k := len(pl.Conflicts); k > 0 {
		n += fmt.Sprintf(", %d conflicts left", k)
	}
	return n
}
