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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Vasant18/rewind/anchor"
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
	// Undo says, for tools whose effects outside the workspace can be taken
	// back, how to take back each call. A restore runs an undo only when a
	// person approves it.
	Undo map[string]Undo
	// Anchor sends each record's hash, as it is written, to a VEIL control
	// plane, which keeps it where the store cannot reach. Recording stops
	// if the control plane holds another history for this store, or has
	// taken none of the last AnchorLag records (3 if unset).
	Anchor    *anchor.Client
	AnchorLag int
}

// Undo takes back a tool's calls. By is the tool that does it; Input builds
// By's input from a call's input, output and error, and nil means the call
// left nothing to take back. Both are the host's: the agent controls only
// what Input reads, and a person sees the call before it runs.
type Undo struct {
	By    tool.Tool
	Input func(in json.RawMessage, out string, err error) (json.RawMessage, error)
}

// maxUndoInput bounds an undo's input, which its record holds whole.
const maxUndoInput = 16 << 10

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

	genesis  store.Hash // the store's first record, its name at the anchor
	anchored int64      // the newest record the anchor has taken
}

// New starts recording the workspace into st. It takes a first snapshot: a
// workspace that changed since the store last saw it gets a drift record.
func New(workspace string, st *store.Store, opt Options) (*Recorder, error) {
	for name, u := range opt.Undo {
		if u.By == nil || u.Input == nil {
			return nil, fmt.Errorf("the undo of %s needs a tool and a way to build its input", name)
		}
	}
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
	if err := r.checkAnchors(); err != nil {
		return err
	}
	rs := r.st.Records()
	if len(rs) == 0 {
		if _, _, err := r.append(r.record(store.Record{Kind: store.Snapshot, After: res.Root, Note: "first snapshot"}, res)); err != nil {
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
	r.mu.Lock()
	for _, h := range halts(rs) {
		r.halted = append(r.halted, h.Alarm)
		if h.Act == store.Stop {
			r.stopped = true
		}
	}
	r.mu.Unlock()
	return r.drift(res, "changed while nothing was recording", false)
}

// append adds a record and anchors it.
func (r *Recorder) append(rec store.Record) (store.Record, store.Hash, error) {
	rec, h, err := r.st.Append(rec)
	if err == nil {
		r.anchor(rec.Seq, h)
	}
	return rec, h, err
}

// checkAnchors holds the store to what the control plane kept of it before
// recording more. A store that does not match was rewritten, cut short or
// replaced, and nothing it says can be trusted; one the control plane
// cannot be asked about is not recorded to either.
func (r *Recorder) checkAnchors() error {
	if r.opt.Anchor == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	chain := anchor.Chain(r.st)
	var as []anchor.Anchor
	if len(chain) > 0 {
		r.genesis = chain[0]
		var err error
		if as, err = r.opt.Anchor.Anchors(ctx, r.genesis); err != nil {
			return fmt.Errorf("checking the store against its anchors: %w", err)
		}
	}
	hs, err := r.opt.Anchor.Histories(ctx, r.sn.Dir())
	if err != nil {
		return fmt.Errorf("checking the store against its anchors: %w", err)
	}
	if problems := anchor.Check(chain, as, hs); len(problems) > 0 {
		return fmt.Errorf("the store does not match what was anchored: %s", strings.Join(problems, "; "))
	}
	for _, a := range as {
		r.anchored = max(r.anchored, a.Seq)
	}
	// Records written while the anchor was out of reach go now; the newest
	// vouches for every one before it.
	if n := int64(len(chain)); n > r.anchored {
		r.anchor(n, chain[n-1])
		if err := r.Err(); err != nil {
			return err
		}
	}
	return nil
}

// anchor sends one record's hash. Another history at the control plane
// stops recording at once; the control plane out of reach stops it only
// once too many records have gone unanchored.
func (r *Recorder) anchor(seq int64, h store.Hash) {
	a := r.opt.Anchor
	if a == nil {
		return
	}
	if seq == 1 {
		r.genesis = h
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := a.Send(ctx, anchor.Anchor{Record: r.genesis, Seq: seq, Head: h, Name: anchor.Name(r.sn.Dir())})
	lag := int64(r.opt.AnchorLag)
	if lag <= 0 {
		lag = 3
	}
	switch {
	case err == nil:
		r.anchored = seq
	case errors.Is(err, anchor.ErrRewritten):
		r.stop(fmt.Errorf("anchoring record %d: %w", seq, err))
	case seq-r.anchored >= lag:
		r.stop(fmt.Errorf("the anchor has taken no record since %d: %w", r.anchored, err))
	}
}

// Dir is the workspace being recorded.
func (r *Recorder) Dir() string { return r.sn.Dir() }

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
	if _, _, err := r.append(store.Record{Kind: store.Resume, Before: r.last, After: r.last, Note: note}); err != nil {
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
		_, _, err = r.append(store.Record{Kind: store.Step, CallKey: tool.CallKey(ctx), Tool: name, Input: in,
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
	r.compensation(&rec, input, out, runErr)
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
		_, _, err = r.append(rec)
	}
	if err != nil {
		r.stop(fmt.Errorf("%s ran but was not recorded: %w", name, err))
		return out, runErr
	}
	r.last = rec.After
	r.halt(rec.Alarms, true)
	return out, runErr
}

// compensation gives a step its undo. A call whose undo cannot be built
// is kept as irreversible, so a restore says it was not taken back.
func (r *Recorder) compensation(rec *store.Record, input json.RawMessage, out string, runErr error) {
	u, ok := r.opt.Undo[rec.Tool]
	if !ok {
		return
	}
	in, err := build(u, input, out, runErr)
	var buf bytes.Buffer
	switch {
	case err != nil:
		err = fmt.Errorf("no undo: %w", err)
	case in == nil:
		return
	case len(in) > maxUndoInput:
		err = fmt.Errorf("no undo: its input is %d bytes, more than %d", len(in), maxUndoInput)
	case json.Compact(&buf, in) != nil:
		err = errors.New("no undo: its input is not JSON")
	}
	if err != nil {
		rec.Irreversible = true
		rec.Note = strings.TrimPrefix(rec.Note+"; "+err.Error(), "; ")
		return
	}
	rec.Undo = &store.Compensation{Tool: u.By.Info().Name, Input: buf.Bytes()}
	rec.Irreversible = false
}

// build runs the host's Input. The call has already run, so a panic in it
// must not lose the call's record.
func build(u Undo, input json.RawMessage, out string, runErr error) (in json.RawMessage, err error) {
	defer func() {
		if p := recover(); p != nil {
			in, err = nil, fmt.Errorf("building it panicked: %v", p)
		}
	}()
	return u.Input(input, out, runErr)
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
	if _, _, err := r.append(rec); err != nil {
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
