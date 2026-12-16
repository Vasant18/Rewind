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
// Recording fails closed: if a snapshot or the timeline cannot be written,
// that call and every later one is refused rather than run unrecorded.
package rewind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"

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
}

// Recorder records one workspace into one store.
type Recorder struct {
	st   *store.Store
	sn   *snap.Snapshotter
	ws   *os.Root // what a restore writes through
	opt  Options
	turn chan struct{} // held by the call being recorded
	last store.Hash    // the workspace as last recorded; guarded by turn

	mu     sync.Mutex
	broken error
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
	res, err := sn.Snapshot()
	if err == nil {
		rs := st.Records()
		switch {
		case len(rs) == 0:
			_, _, err = st.Append(r.record(store.Record{Kind: store.Snapshot, After: res.Root, Note: "first snapshot"}, res))
			r.last = res.Root
		default:
			r.last = rs[len(rs)-1].After
			err = r.drift(res, "changed while nothing was recording")
		}
	}
	if err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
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

// Wrap returns the tools with recording around every call that is not
// read-only (every call, with Options.All). Read-only tools come back as
// they are.
func (r *Recorder) Wrap(tools ...tool.Tool) []tool.Tool {
	out := make([]tool.Tool, len(tools))
	for i, t := range tools {
		if t.Info().ReadOnly && !r.opt.All {
			out[i] = t
			continue
		}
		out[i] = recorded{Tool: t, r: r}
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

	before, err := r.sn.Snapshot()
	if err == nil {
		err = r.drift(before, "changed outside the agent")
	}
	var in store.Hash
	if err == nil {
		in, err = r.st.Put(input)
	}
	if err != nil {
		return "", fmt.Errorf("not run: %w", r.stop(err))
	}

	out, runErr := t.Run(ctx, input)

	rec := store.Record{Kind: store.Step, CallKey: tool.CallKey(ctx), Tool: t.Info().Name, Input: in, Before: before.Root}
	if runErr != nil {
		rec.Error = runErr.Error()
	}
	if ctx.Err() != nil {
		rec.Note = "the engine stopped waiting before the call ended"
	}
	// The call has happened; a failure from here on stops later calls but
	// cannot take this one back.
	after, err := r.sn.Snapshot()
	if err == nil {
		rec.After = after.Root
		rec, err = r.changed(r.record(rec, after))
	}
	if err == nil {
		_, _, err = r.st.Append(rec)
	}
	if err != nil {
		r.stop(fmt.Errorf("%s ran but was not recorded: %w", rec.Tool, err))
		return out, runErr
	}
	r.last = rec.After
	return out, runErr
}

// drift records a change made since the last record, if there was one.
func (r *Recorder) drift(now snap.Result, note string) error {
	if now.Root == r.last {
		return nil
	}
	rec, err := r.changed(r.record(store.Record{Kind: store.Drift, Before: r.last, After: now.Root, Note: note}, now))
	if err != nil {
		return err
	}
	if _, _, err := r.st.Append(rec); err != nil {
		return err
	}
	r.last = now.Root
	return nil
}

func (r *Recorder) record(rec store.Record, res snap.Result) store.Record {
	rec.Exclude = r.opt.Exclude
	rec.Skipped = res.Skipped
	return rec
}

func (r *Recorder) changed(rec store.Record) (store.Record, error) {
	cs, err := r.st.Diff(rec.Before, rec.After)
	if err != nil {
		return rec, err
	}
	if c := store.Count(cs); c != (store.Counts{}) {
		rec.Changed = &c
	}
	return rec, nil
}
