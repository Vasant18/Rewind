package rewind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Vasant18/rewind/restore"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne/tool"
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
	// Approve is asked before each undo runs, newest first, and only true
	// runs it. Nil runs none: they are listed, not run.
	Approve func(ctx context.Context, u UndoCall) bool
}

// UndoCall is the undo of a step since the restore point: what the restore
// found, and what it did.
type UndoCall struct {
	Step  store.Record // the call to take back
	Tool  string
	Input json.RawMessage
	// Failed is why the last try failed. Unsure means a try began and was
	// never recorded as ending: it may have run.
	Failed string
	Unsure bool
	// Ran means this restore ran it and it worked, Error that it ran and
	// failed, and Skipped why it was not run.
	Ran     bool
	Error   string
	Skipped string
}

// Restored is what a restore planned and did.
type Restored struct {
	Plan   restore.Plan
	Record store.Record // the restore's own record; zero on a dry run
	// Irreversible are the steps since the point that did something no
	// restore can take back.
	Irreversible []store.Record
	// Undos are the steps since the point that have an undo not yet run,
	// newest first.
	Undos []UndoCall
}

// Restore puts the workspace back to a recorded point and checks the
// result against the plan by hash. The restore is recorded too, so it can
// itself be undone.
//
// Steps since the point that acted outside the workspace and have an undo
// are taken back first, newest first, each as Approve allows.
func (r *Recorder) Restore(to Point, opt RestoreOptions) (Restored, error) {
	return r.RestoreContext(context.Background(), to, opt)
}

// RestoreContext is Restore, with the context its undos run in.
func (r *Recorder) RestoreContext(ctx context.Context, to Point, opt RestoreOptions) (Restored, error) {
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
	out.Undos = r.undos(to)
	var undoErr error
	if opt.DryRun {
		for i := range out.Undos {
			out.Undos[i].Skipped = "dry run"
		}
	} else if len(out.Undos) > 0 {
		undoErr = r.runUndos(ctx, out.Undos, opt.Approve)
		if err := r.Err(); err != nil {
			return out, err
		}
		if now, err = r.sn.Snapshot(); err != nil {
			return out, err
		}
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
	rec := store.Record{Kind: store.Restore, Before: now.Root, After: after.Root, Note: note(to, opt, out)}
	if checkErr != nil {
		rec.Error = checkErr.Error()
	}
	if rec, err = r.changed(r.record(rec, after)); err == nil {
		rec, _, err = r.append(rec)
	}
	if err != nil {
		return out, r.stop(fmt.Errorf("the restore ran but was not recorded: %w", err))
	}
	r.last = after.Root
	out.Record = rec
	return out, errors.Join(undoErr, checkErr)
}

// undos are the undos of the steps since the point that have not been
// taken back, newest first.
func (r *Recorder) undos(to Point) []UndoCall {
	rs := r.st.Records()
	var out []UndoCall
	for _, step := range slices.Backward(r.since(to)) {
		if step.Kind != store.Step || step.Undo == nil {
			continue
		}
		u := UndoCall{Step: step, Tool: step.Undo.Tool, Input: step.Undo.Input}
		done := false
		for _, rec := range rs[step.Seq:] {
			switch {
			case rec.Undoes != step.Seq:
			case rec.Kind == store.Undoing:
				u.Unsure = true
			case rec.Kind == store.Undo:
				u.Unsure, u.Failed, done = false, rec.Error, rec.Error == ""
			}
		}
		if !done {
			out = append(out, u)
		}
	}
	return out
}

// runUndos runs the undos a person approves, newest first, and stops at the
// first that fails: an older call's undo may need the newer one done.
func (r *Recorder) runUndos(ctx context.Context, us []UndoCall, approve func(context.Context, UndoCall) bool) error {
	var failed error
	for i := range us {
		u := &us[i]
		want, ok := r.opt.Undo[u.Step.Tool]
		switch {
		case failed != nil:
			u.Skipped = "not run: a newer call's undo failed first"
		case !ok:
			u.Skipped = fmt.Sprintf("not run: nothing here takes back %s", u.Step.Tool)
		case want.By.Info().Name != u.Tool:
			// The tool comes from the host, never from the record: a record
			// naming another was altered, or the host changed since.
			u.Skipped = fmt.Sprintf("not run: the record names %s, but %s takes back %s here", u.Tool, want.By.Info().Name, u.Step.Tool)
		case approve == nil:
			u.Skipped = "not run: nobody was asked to approve it"
		case !approve(ctx, *u):
			u.Skipped = "not approved"
		default:
			runErr, err := r.undo(ctx, u, want.By)
			if err != nil {
				return err
			}
			if runErr != nil {
				u.Error = runErr.Error()
				failed = fmt.Errorf("the undo of record %d failed: %w", u.Step.Seq, runErr)
			} else {
				u.Ran = true
			}
		}
	}
	return failed
}

// undo runs one undo between two records. The first is written before the
// call, so a crash during it leaves the undo marked as one that may have
// run, not as one never tried.
func (r *Recorder) undo(ctx context.Context, u *UndoCall, by tool.Tool) (runErr, err error) {
	key := "undo/" + u.Step.CallKey
	if u.Step.CallKey == "" {
		key = fmt.Sprintf("undo/record-%d", u.Step.Seq)
	}
	now, err := r.sn.Snapshot()
	if err == nil {
		err = r.drift(now, "changed outside the agent", true)
	}
	var in store.Hash
	if err == nil {
		in, err = r.st.Put(u.Input)
	}
	rec := store.Record{Kind: store.Undoing, CallKey: key, Tool: u.Tool, Input: in, Undoes: u.Step.Seq, Before: r.last, After: r.last}
	if err == nil {
		_, _, err = r.append(rec)
	}
	if err != nil {
		return nil, r.stop(fmt.Errorf("the undo of record %d could not be recorded: %w", u.Step.Seq, err))
	}

	out, runErr := by.Run(tool.WithCallKey(ctx, key), u.Input)

	rec.Kind, rec.Note = store.Undo, firstLine(out, 200)
	if runErr != nil {
		rec.Error = runErr.Error()
	}
	after, err := r.sn.Snapshot()
	if err == nil {
		rec.After = after.Root
		rec, err = r.changed(r.record(rec, after))
	}
	if err == nil {
		_, _, err = r.append(rec)
	}
	if err != nil {
		return runErr, r.stop(fmt.Errorf("the undo of record %d ran but was not recorded: %w", u.Step.Seq, err))
	}
	r.last = after.Root
	return runErr, nil
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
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
		if rec.Kind == store.Step || rec.Kind == store.Undo { // resumes and refused calls change nothing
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

func note(to Point, opt RestoreOptions, out Restored) string {
	n := "restored to " + to.String()
	if opt.OnlyAgent {
		n += ", agent changes only"
	}
	if k := len(out.Plan.Conflicts); k > 0 {
		n += fmt.Sprintf(", %d conflicts left", k)
	}
	ran := 0
	for _, u := range out.Undos {
		if u.Ran {
			ran++
		}
	}
	if ran > 0 {
		n += fmt.Sprintf(", %d undone", ran)
	}
	switch k := len(out.Undos) - ran; {
	case k == 1:
		n += ", 1 undo not run"
	case k > 1:
		n += fmt.Sprintf(", %d undos not run", k)
	}
	return n
}
