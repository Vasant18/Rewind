// Package rewind records what an agent's tool calls change, so the
// workspace can be put back to the state before any one of them.
//
// Wrap a WAYNE agent's tools and every call that is not read-only runs
// between two snapshots: the difference is exactly what that call did.
// Each step carries the call's key, runID/toolUseID, which ties it to the
// call_started and call_finished records in WAYNE's journal. A change made
// between two calls by anything else is recorded as drift, so the agent is
// not blamed for it.
//
// A detector checks every step. An alarm can pause the run, refusing
// further changes until a person resumes it, or stop it. A pause is read
// back from the timeline, so restarting the agent does not lift it.
//
// Recording fails closed: if a snapshot or the timeline cannot be written,
// that call and every later one is refused rather than run unrecorded.
package rewind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/snap"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne/tool"
)

// Options change what a Recorder records.
type Options struct {
	// Exclude leaves paths out of every snapshot; see snap.Options. Every
	// record lists the patterns, so a restore can say what it cannot cover.
	Exclude []string
	// All records read-only calls too, for tools whose claim to change
	// nothing you do not trust. Recorded calls run one at a time.
	All bool
	// Detect sets the detector's rules. Nil uses detect.Defaults; a zero
	// Config checks nothing.
	Detect *detect.Config
	// Ask is called when a paused run tries to change something: true lets
	// it go on, and is recorded as a resume. Nil refuses until Resume.
	Ask func(ctx context.Context, p Paused) bool
	// OnStop is called once when a rule stops the run. Pass the run's
	// cancel function to end it there.
	OnStop func(store.Alarm)
	// Irreversible names tools whose effects outside the workspace, such
	// as a sent message, no restore can take back.
	Irreversible []string
}

// Paused is what Ask is shown.
type Paused struct {
	Alarms []store.Alarm
	Tool   string
	Input  json.RawMessage
}

// Recorder records one workspace into one store.
type Recorder struct {
	st   *store.Store
	sn   *snap.Snapshotter
	ws   *os.Root // what a restore writes through
	det  *detect.Detector
	opt  Options
	turn chan struct{} // held by the call being recorded
	last store.Hash    // the workspace as last recorded; guarded by turn

	mu      sync.Mutex
	broken  error
	halted  []store.Alarm // pause and stop alarms not yet resumed
	stopped bool
}

// New starts recording the workspace into st. It takes a first snapshot: a
// workspace that changed since the store last saw it gets a drift record.
func New(workspace string, st *store.Store, opt Options) (*Recorder, error) {
	sn, err := snap.New(workspace, st, snap.Options{Exclude: opt.Exclude})
	if err != nil {
		return nil, err
	}
	if err := st.Bind(sn.Dir()); err != nil {
		sn.Close()
		return nil, err
	}
	ws, err := os.OpenRoot(sn.Dir())
	if err != nil {
		sn.Close()
		return nil, err
	}
	r := &Recorder{st: st, sn: sn, ws: ws, opt: opt, turn: make(chan struct{}, 1)}
	if err := r.start(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (r *Recorder) start() error {
	res, err := r.sn.Snapshot()
	if err != nil {
		return err
	}
	rs := r.st.Records()
	if len(rs) == 0 {
		if _, _, err := r.st.Append(r.record(store.Record{Kind: store.Snapshot, After: res.Root, Note: "first snapshot"}, res)); err != nil {
			return err
		}
		r.last = res.Root
	} else {
		r.last = rs[len(rs)-1].After
	}
	cfg := detect.Defaults()
	if r.opt.Detect != nil {
		cfg = *r.opt.Detect
	}
	if r.det, err = detect.New(cfg, r.st, r.last); err != nil {
		return err
	}
	r.det.Attach(r.ws)
	// A pause lasts until a person resumes, across restarts.
	for _, rec := range slices.Backward(rs) {
		if rec.Kind == store.Resume {
			break
		}
		r.halt(rec.Alarms, false)
	}
	return r.drift(res, "changed while nothing was recording", false)
}

// Close stops recording. The store stays open; it is the caller's.
func (r *Recorder) Close() error { return errors.Join(r.sn.Close(), r.ws.Close()) }

// Err is why recording stopped, or nil while it works.
func (r *Recorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.broken
}

func (r *Recorder) stop(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken == nil {
		r.broken = fmt.Errorf("rewind stopped recording: %w", err)
	}
	return r.broken
}

// Halted returns the alarms that paused or stopped the run and have not
// been resumed, and whether one of them stopped it.
func (r *Recorder) Halted() ([]store.Alarm, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.halted), r.stopped
}

// halt takes in a step's alarms; pause and stop ones hold the run. notify
// is false for alarms read back at start, from a run already over.
func (r *Recorder) halt(alarms []store.Alarm, notify bool) {
	r.mu.Lock()
	var stopped *store.Alarm
	for _, a := range alarms {
		if a.Act == store.Pause || a.Act == store.Stop {
			r.halted = append(r.halted, a)
		}
		if a.Act == store.Stop && !r.stopped {
			r.stopped, stopped = true, &a
		}
	}
	r.mu.Unlock()
	if stopped != nil && notify && r.opt.OnStop != nil {
		r.opt.OnStop(*stopped)
	}
}

// Resume lets a paused or stopped run change things again, and records
// that a person did so. note says who and why.
func (r *Recorder) Resume(note string) error {
	r.turn <- struct{}{}
	defer func() { <-r.turn }()
	return r.resume(note)
}

func (r *Recorder) resume(note string) error {
	if alarms, _ := r.Halted(); len(alarms) == 0 {
		return nil
	}
	if _, _, err := r.st.Append(store.Record{Kind: store.Resume, Before: r.last, After: r.last, Note: note}); err != nil {
		return err
	}
	r.mu.Lock()
	r.halted, r.stopped = nil, false
	r.mu.Unlock()
	r.det.Reset()
	return nil
}

// refusal says why a halted run may not change anything, or "" if it may.
// A paused run asks first, when it can.
func (r *Recorder) refusal(ctx context.Context, name string, input json.RawMessage) string {
	alarms, stopped := r.Halted()
	if len(alarms) == 0 {
		return ""
	}
	why := describe(alarms)
	if stopped {
		return "rewind stopped the run: " + why
	}
	if r.opt.Ask != nil && r.opt.Ask(ctx, Paused{Alarms: alarms, Tool: name, Input: input}) {
		if err := r.resume("resumed when asked, before " + name); err != nil {
			return "rewind could not record the resume: " + err.Error()
		}
		return ""
	}
	return "rewind paused the run: " + why + ". A person must look before the agent changes anything more"
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func describe(alarms []store.Alarm) string {
	var parts []string
	for _, a := range alarms {
		parts = append(parts, a.Detail)
	}
	return strings.Join(parts, "; ")
}

// Wrap returns the tools with recording around every call that is not
// read-only (every call, with Options.All). A read-only tool comes back as
// it is, or, when there are canaries, with only its input checked.
func (r *Recorder) Wrap(tools ...tool.Tool) []tool.Tool {
	out := make([]tool.Tool, len(tools))
	for i, t := range tools {
		switch {
		case !t.Info().ReadOnly || r.opt.All:
			out[i] = recorded{Tool: t, r: r}
		case r.det.Watches():
			out[i] = watched{Tool: t, r: r}
		default:
			out[i] = t
		}
	}
	return out
}

type recorded struct {
	tool.Tool
	r *Recorder
}

func (t recorded) Run(ctx context.Context, input json.RawMessage) (string, error) {
	return t.r.call(ctx, t.Tool, input)
}

// watched is a read-only tool whose input is checked for canaries. Reads
// change nothing, so they still run side by side, unsnapshotted.
type watched struct {
	tool.Tool
	r *Recorder
}

func (t watched) Run(ctx context.Context, input json.RawMessage) (string, error) {
	if _, stopped := t.r.Halted(); stopped {
		return "", errors.New("not run: rewind stopped the run")
	}
	alarms := t.r.det.Input(input)
	var out string
	var err error
	if len(alarms) == 0 {
		// An error goes back to the model too, and can quote what was read.
		out, err = t.Tool.Run(ctx, input)
		if alarms = t.r.det.Output(out + "\n" + errText(err)); len(alarms) == 0 {
			return out, err
		}
	}
	select {
	case t.r.turn <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("not run: %w", context.Cause(ctx))
	}
	defer func() { <-t.r.turn }()
	return "", t.r.refuse(ctx, t.Info().Name, input, alarms)
}

// refuse records a call the detector stopped, before it ran or before its
// output reached the model.
func (r *Recorder) refuse(ctx context.Context, name string, input json.RawMessage, alarms []store.Alarm) error {
	in, err := r.st.Put(input)
	if err == nil {
		_, _, err = r.st.Append(store.Record{Kind: store.Step, CallKey: tool.CallKey(ctx), Tool: name, Input: in,
			Before: r.last, After: r.last, Error: "refused: " + describe(alarms), Alarms: alarms, Note: "not run"})
	}
	if err != nil {
		return fmt.Errorf("not run: %w", r.stop(err))
	}
	r.halt(alarms, true)
	return fmt.Errorf("not run: %s", describe(alarms))
}

func (r *Recorder) call(ctx context.Context, t tool.Tool, input json.RawMessage) (string, error) {
	// A call the engine gave up on may still be running. The next one waits
	// for it, but only as long as its own deadline: past that the engine
	// has reported it as not done, so it must not start.
	select {
	case r.turn <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("not run: %w", context.Cause(ctx))
	}
	defer func() { <-r.turn }()
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("not run: %w", context.Cause(ctx))
	}
	if err := r.Err(); err != nil {
		return "", fmt.Errorf("not run: %w", err)
	}
	name := t.Info().Name
	// Drift first: what happened since the last call can halt this one.
	before, err := r.sn.Snapshot()
	if err == nil {
		err = r.drift(before, "changed outside the agent", true)
	}
	if err != nil {
		return "", fmt.Errorf("not run: %w", r.stop(err))
	}
	if why := r.refusal(ctx, name, input); why != "" {
		return "", fmt.Errorf("not run: %s", why)
	}
	if alarms := r.det.Input(input); len(alarms) > 0 {
		return "", r.refuse(ctx, name, input, alarms)
	}
	in, err := r.st.Put(input)
	if err != nil {
		return "", fmt.Errorf("not run: %w", r.stop(err))
	}

	out, runErr := t.Run(ctx, input)

	rec := store.Record{Kind: store.Step, CallKey: tool.CallKey(ctx), Tool: name, Input: in, Before: before.Root,
		Irreversible: slices.Contains(r.opt.Irreversible, name)}
	if runErr != nil {
		rec.Error = runErr.Error()
	}
	if ctx.Err() != nil {
		rec.Note = "the engine stopped waiting before the call ended"
	}
	// What a call returns can carry a canary as well as what it reads.
	withheld := r.det.Output(out + "\n" + errText(runErr))
	if len(withheld) > 0 {
		out, runErr = "", fmt.Errorf("output withheld: %s", describe(withheld))
		rec.Error = runErr.Error()
	}
	// The call has happened; a failure from here on stops later calls but
	// cannot take this one back.
	after, err := r.sn.Snapshot()
	var cs []store.Change
	if err == nil {
		rec.After = after.Root
		rec, cs, err = r.changes(r.record(rec, after))
	}
	if err == nil {
		rec.Alarms, err = r.det.Step(cs)
		rec.Alarms = append(withheld, rec.Alarms...)
	}
	if err == nil {
		_, _, err = r.st.Append(rec)
	}
	if err != nil {
		r.stop(fmt.Errorf("%s ran but was not recorded: %w", name, err))
		return out, runErr
	}
	r.last = rec.After
	r.halt(rec.Alarms, true)
	return out, runErr
}

// drift records a change made since the last record, if there was one,
// and holds the run if the detector says so.
func (r *Recorder) drift(now snap.Result, note string, notify bool) error {
	if now.Root == r.last {
		return nil
	}
	rec, cs, err := r.changes(r.record(store.Record{Kind: store.Drift, Before: r.last, After: now.Root, Note: note}, now))
	if err == nil {
		rec.Alarms, err = r.det.Drift(cs)
	}
	if err != nil {
		return err
	}
	if _, _, err := r.st.Append(rec); err != nil {
		return err
	}
	r.last = now.Root
	r.halt(rec.Alarms, notify)
	return nil
}

func (r *Recorder) record(rec store.Record, res snap.Result) store.Record {
	rec.Exclude = r.opt.Exclude
	rec.Skipped = res.Skipped
	return rec
}

func (r *Recorder) changes(rec store.Record) (store.Record, []store.Change, error) {
	cs, err := r.st.Diff(rec.Before, rec.After)
	if err != nil {
		return rec, nil, err
	}
	if c := store.Count(cs); c != (store.Counts{}) {
		rec.Changed = &c
	}
	return rec, cs, nil
}

func (r *Recorder) changed(rec store.Record) (store.Record, error) {
	rec, _, err := r.changes(rec)
	return rec, err
}
