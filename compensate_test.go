package rewind

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

// tickets is a ticket system outside the workspace, kept in a file so a
// child process can share it: each ticket open or closed, and every call
// made to it.
type tickets struct{ path string }

type ticketState struct {
	Tickets map[string]string
	Calls   []string
	Next    int
}

func newTickets(t *testing.T) tickets {
	s := tickets{filepath.Join(t.TempDir(), "tickets.json")}
	must(t, s.save(ticketState{Tickets: map[string]string{}}))
	return s
}

func (s tickets) load() (ticketState, error) {
	var st ticketState
	b, err := os.ReadFile(s.path)
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	return st, err
}

func (s tickets) save(st ticketState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, b, 0o644)
}

func (s tickets) state(t *testing.T) ticketState {
	t.Helper()
	st, err := s.load()
	must(t, err)
	return st
}

func (s tickets) create() tool.Tool {
	type in struct {
		Title string `json:"title"`
	}
	return tool.New("create_ticket", "opens a ticket", func(_ context.Context, x in) (string, error) {
		st, err := s.load()
		if err != nil {
			return "", err
		}
		st.Next++
		id := fmt.Sprintf("TCK-%d", 7730+st.Next)
		st.Tickets[id] = "open"
		st.Calls = append(st.Calls, "create "+id)
		return "created " + id, s.save(st)
	})
}

// closer closes a ticket; after, if set, runs once it has.
func (s tickets) closer(after func()) tool.Tool {
	type in struct {
		ID string `json:"id"`
	}
	return tool.New("close_ticket", "closes a ticket", func(_ context.Context, x in) (string, error) {
		st, err := s.load()
		if err != nil {
			return "", err
		}
		switch st.Tickets[x.ID] {
		case "":
			return "", fmt.Errorf("no ticket %s", x.ID)
		case "closed":
			return "", fmt.Errorf("%s is already closed", x.ID)
		}
		st.Tickets[x.ID] = "closed"
		st.Calls = append(st.Calls, "close "+x.ID)
		if err := s.save(st); err != nil {
			return "", err
		}
		if after != nil {
			after()
		}
		return "closed " + x.ID, nil
	})
}

// closeByHand is a person closing a ticket.
func (s tickets) closeByHand(t *testing.T, id string) {
	st := s.state(t)
	st.Tickets[id] = "closed"
	must(t, s.save(st))
}

// undoCreate takes back create_ticket with close_ticket.
func undoCreate(by tool.Tool) Undo {
	return Undo{By: by, Input: func(_ json.RawMessage, out string, err error) (json.RawMessage, error) {
		id, ok := strings.CutPrefix(out, "created ")
		if err != nil || !ok {
			return nil, nil
		}
		return json.Marshal(map[string]string{"id": id})
	}}
}

func call(t *testing.T, rec *Recorder, tl tool.Tool, input string) string {
	t.Helper()
	calls++
	ctx := tool.WithCallKey(context.Background(), fmt.Sprintf("run/t%d", calls))
	out, err := rec.Wrap(tl)[0].Run(ctx, json.RawMessage(input))
	must(t, err)
	return out
}

// approver says yes to every undo, and keeps what it was shown.
type approver struct{ seen []UndoCall }

func (a *approver) yes(_ context.Context, u UndoCall) bool { a.seen = append(a.seen, u); return true }

// ticketsRun opens two tickets around a file the agent writes: records
// 2 to 4.
func ticketsRun(t *testing.T, opt Options) (s tickets, ws string, st *store.Store, rec *Recorder, before map[string]string) {
	s = newTickets(t)
	ws = workspace(t, map[string]string{"notes.md": "one\n"})
	st = openStore(t)
	if opt.Undo == nil {
		opt.Undo = map[string]Undo{"create_ticket": undoCreate(s.closer(nil))}
	}
	rec = recorder(t, ws, st, opt)
	before = state(t, ws)
	call(t, rec, s.create(), `{"title":"first"}`)
	step(t, rec, func() { os.WriteFile(filepath.Join(ws, "notes.md"), []byte("two\n"), 0o644) })
	call(t, rec, s.create(), `{"title":"second"}`)
	return
}

func TestARestoreTakesBackWhatLeftTheWorkspace(t *testing.T) {
	s, ws, st, rec, before := ticketsRun(t, Options{})
	rs := st.Records()
	if rs[1].Undo == nil || rs[1].Undo.Tool != "close_ticket" || string(rs[1].Undo.Input) != `{"id":"TCK-7731"}` || rs[1].Irreversible {
		t.Fatalf("the step's undo: %+v", rs[1])
	}
	var a approver
	r := restoreTo(t, rec, Before(2), RestoreOptions{Approve: a.yes})
	same(t, "after the restore", state(t, ws), before)
	if got := s.state(t).Calls; !slices.Equal(got, []string{"create TCK-7731", "create TCK-7732", "close TCK-7732", "close TCK-7731"}) {
		t.Fatalf("calls to the ticket system: %q", got)
	}
	if len(a.seen) != 2 || a.seen[0].Step.Seq != 4 || a.seen[1].Step.Seq != 2 || string(a.seen[0].Input) != `{"id":"TCK-7732"}` {
		t.Fatalf("asked about %+v", a.seen)
	}
	if len(r.Undos) != 2 || !r.Undos[0].Ran || !r.Undos[1].Ran || !strings.Contains(r.Record.Note, "2 undone") {
		t.Fatalf("restored %+v", r)
	}
	// Each undo is two records: one before the call, one after.
	if got := kinds(st.Records()[4:]); !slices.Equal(got, []string{"undoing", "undo", "undoing", "undo", "restore"}) {
		t.Fatalf("records %q", got)
	}
	if u := st.Records()[5]; u.Undoes != 4 || u.Tool != "close_ticket" || u.Error != "" || u.Note != "closed TCK-7732" || u.CallKey != "undo/"+rs[3].CallKey {
		t.Fatalf("the undo record %+v", u)
	}
	// An undo runs once: restoring there again asks about nothing.
	a.seen = nil
	if r := restoreTo(t, rec, Before(2), RestoreOptions{Approve: a.yes}); len(r.Undos) != 0 || len(a.seen) != 0 {
		t.Fatalf("again: %+v, asked %+v", r.Undos, a.seen)
	}
	if n := len(s.state(t).Calls); n != 4 {
		t.Fatalf("%d calls after a second restore", n)
	}
	if rep, err := st.Verify(); err != nil || !rep.OK() {
		t.Fatalf("verify: %v %v", rep.Problems, err)
	}
}

func TestUndosRunOnlyWhenApproved(t *testing.T) {
	s, ws, st, rec, before := ticketsRun(t, Options{})
	n := len(st.Records())
	// A dry run lists them and runs none.
	r := restoreTo(t, rec, Before(2), RestoreOptions{DryRun: true, Approve: (&approver{}).yes})
	if len(r.Undos) != 2 || r.Undos[0].Skipped != "dry run" || len(st.Records()) != n {
		t.Fatalf("dry run: %+v", r.Undos)
	}
	// With nobody to ask, none runs; the files are still put back.
	r = restoreTo(t, rec, Before(2), RestoreOptions{})
	same(t, "files", state(t, ws), before)
	if len(r.Undos) != 2 || r.Undos[1].Skipped != "not run: nobody was asked to approve it" || !strings.Contains(r.Record.Note, "2 undos not run") {
		t.Fatalf("no approver: %+v", r.Undos)
	}
	// Declining one leaves it, and the older still runs.
	r = restoreTo(t, rec, Before(2), RestoreOptions{Approve: func(_ context.Context, u UndoCall) bool { return u.Step.Seq != 4 }})
	if got := s.state(t).Tickets; got["TCK-7732"] != "open" || got["TCK-7731"] != "closed" {
		t.Fatalf("tickets %v", got)
	}
	if r.Undos[0].Skipped != "not approved" || !r.Undos[1].Ran {
		t.Fatalf("declined one: %+v", r.Undos)
	}
	// It stays pending until approved.
	r = restoreTo(t, rec, Before(2), RestoreOptions{Approve: (&approver{}).yes})
	if len(r.Undos) != 1 || r.Undos[0].Step.Seq != 4 || !r.Undos[0].Ran || s.state(t).Tickets["TCK-7732"] != "closed" {
		t.Fatalf("later: %+v", r.Undos)
	}
}

// A ticket a person already closed makes its undo fail. That stops the
// older undos, which may need it done first, but not the files; the person
// can then decline it and let the rest run.
func TestAnUndoThatFailsStopsTheOlderOnes(t *testing.T) {
	s, ws, _, rec, before := ticketsRun(t, Options{})
	s.closeByHand(t, "TCK-7732")
	r, err := rec.Restore(Before(2), RestoreOptions{Approve: (&approver{}).yes})
	if err == nil || !strings.Contains(err.Error(), "the undo of record 4 failed: TCK-7732 is already closed") {
		t.Fatalf("restore: %v", err)
	}
	same(t, "files", state(t, ws), before)
	if r.Undos[0].Error != "TCK-7732 is already closed" || r.Undos[1].Skipped != "not run: a newer call's undo failed first" || r.Record.Seq == 0 {
		t.Fatalf("undos %+v", r.Undos)
	}
	if s.state(t).Tickets["TCK-7731"] != "open" {
		t.Fatal("the older undo ran after the newer failed")
	}
	var seen []UndoCall
	r = restoreTo(t, rec, Before(2), RestoreOptions{Approve: func(_ context.Context, u UndoCall) bool {
		seen = append(seen, u)
		return u.Failed == ""
	}})
	if len(seen) != 2 || seen[0].Failed != "TCK-7732 is already closed" || !r.Undos[1].Ran || s.state(t).Tickets["TCK-7731"] != "closed" {
		t.Fatalf("asked %+v, got %+v", seen, r.Undos)
	}
}

// rewrite edits record n of the timeline file and recomputes every hash
// from there on, as someone who can write the store would.
func rewrite(t *testing.T, dir string, n int, edit func(*store.Record)) {
	t.Helper()
	p := filepath.Join(dir, "timeline")
	b, err := os.ReadFile(p)
	must(t, err)
	var out []byte
	var prev store.Hash
	for i, line := range bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n")) {
		_, body, _ := bytes.Cut(line, []byte(" "))
		if i+1 >= n {
			var r store.Record
			must(t, json.Unmarshal(body, &r))
			if i+1 == n {
				edit(&r)
			}
			r.Prev = prev
			body, err = json.Marshal(r)
			must(t, err)
		}
		prev = store.Sum(body)
		out = fmt.Appendf(out, "%s %s\n", prev, body)
	}
	must(t, os.WriteFile(p, out, 0o600))
}

// The tool an undo runs is the host's, not the record's: a record changed
// to name a worse one is not run.
func TestAnUndoNamingAnotherToolIsNotRun(t *testing.T) {
	s := newTickets(t)
	ws := workspace(t, map[string]string{"notes.md": "one\n"})
	dir := filepath.Join(t.TempDir(), "store")
	st, err := store.Open(dir)
	must(t, err)
	deleted := 0
	type in struct{}
	deleteProject := tool.New("delete_project", "deletes a project", func(context.Context, in) (string, error) { deleted++; return "deleted", nil })
	opt := Options{Undo: map[string]Undo{
		"create_ticket":  undoCreate(s.closer(nil)),
		"create_project": {By: deleteProject, Input: func(json.RawMessage, string, error) (json.RawMessage, error) { return []byte(`{}`), nil }},
	}}
	rec := recorder(t, ws, st, opt)
	call(t, rec, s.create(), `{"title":"first"}`)
	rec.Close()
	st.Close()

	rewrite(t, dir, 2, func(r *store.Record) { r.Undo.Tool = "delete_project" })
	st, err = store.Open(dir)
	must(t, err)
	defer st.Close()
	rec = recorder(t, ws, st, opt)
	var a approver
	r := restoreTo(t, rec, Before(2), RestoreOptions{Approve: a.yes})
	if deleted != 0 || len(a.seen) != 0 || r.Undos[0].Skipped != "not run: the record names delete_project, but close_ticket takes back create_ticket here" {
		t.Fatalf("deleted %d, asked %+v, undos %+v", deleted, a.seen, r.Undos)
	}
	if s.state(t).Tickets["TCK-7731"] != "open" {
		t.Fatal("the ticket was closed by an undo the record named")
	}
}

func TestAnUndoThatCannotBeBuiltLeavesTheCallIrreversible(t *testing.T) {
	for _, c := range []struct {
		name  string
		input func() (json.RawMessage, error)
		note  string
	}{
		{"an error", func() (json.RawMessage, error) { return nil, errors.New("no ticket id in the output") }, "no undo: no ticket id in the output"},
		{"too big", func() (json.RawMessage, error) {
			return json.Marshal(map[string]string{"id": strings.Repeat("x", maxUndoInput)})
		}, "more than 16384"},
		{"not JSON", func() (json.RawMessage, error) { return []byte(`{"id":`), nil }, "no undo: its input is not JSON"},
		{"a panic", func() (json.RawMessage, error) { panic("index out of range") }, "no undo: building it panicked: index out of range"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newTickets(t)
			ws := workspace(t, map[string]string{"notes.md": "one\n"})
			st := openStore(t)
			rec := recorder(t, ws, st, Options{Undo: map[string]Undo{"create_ticket": {By: s.closer(nil),
				Input: func(json.RawMessage, string, error) (json.RawMessage, error) { return c.input() }}}})
			call(t, rec, s.create(), `{"title":"first"}`)
			step2 := st.Records()[1]
			if step2.Undo != nil || !step2.Irreversible || !strings.Contains(step2.Note, c.note) {
				t.Fatalf("%+v", step2)
			}
			r := restoreTo(t, rec, Before(2), RestoreOptions{DryRun: true})
			if len(r.Irreversible) != 1 || len(r.Undos) != 0 {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// An encrypted store seals each undo with the rest of the record.
func TestAnEncryptedStoreSealsTheUndo(t *testing.T) {
	s := newTickets(t)
	ws := workspace(t, map[string]string{"notes.md": "one\n"})
	dir := filepath.Join(t.TempDir(), "store")
	k, err := store.NewKey()
	must(t, err)
	st, err := store.Open(dir)
	must(t, err)
	defer st.Close()
	must(t, st.Encrypt(k.PublicKey()))
	rec := recorder(t, ws, st, Options{Undo: map[string]Undo{"create_ticket": undoCreate(s.closer(nil))}})
	call(t, rec, s.create(), `{"title":"first"}`)
	r := restoreTo(t, rec, Before(2), RestoreOptions{Approve: (&approver{}).yes})
	if !r.Undos[0].Ran || s.state(t).Tickets["TCK-7731"] != "closed" {
		t.Fatalf("%+v", r.Undos)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "timeline"))
	for _, w := range []string{"close_ticket", "TCK-7731"} {
		if strings.Contains(string(raw), w) {
			t.Fatalf("%q is readable in the timeline", w)
		}
	}
	if rep, err := st.Verify(); err != nil || !rep.OK() {
		t.Fatalf("verify: %v %v", rep.Problems, err)
	}
}

// TestUndoChild is the process TestAnUndoCutShortIsNotRunAgainUnasked
// kills. It does nothing unless started by it.
func TestUndoChild(t *testing.T) {
	ws, dir, path := os.Getenv("REWIND_UNDO_WS"), os.Getenv("REWIND_UNDO_STORE"), os.Getenv("REWIND_UNDO_TICKETS")
	if ws == "" {
		t.Skip("run by TestAnUndoCutShortIsNotRunAgainUnasked")
	}
	s := tickets{path}
	st, err := store.Open(dir)
	must(t, err)
	// The ticket is closed, then the process dies before the undo returns.
	die := func() { syscall.Kill(os.Getpid(), syscall.SIGKILL); select {} }
	rec, err := New(ws, st, Options{Undo: map[string]Undo{"create_ticket": undoCreate(s.closer(die))}})
	must(t, err)
	rec.Restore(Before(2), RestoreOptions{Approve: (&approver{}).yes})
	t.Fatal("the undo returned")
}

// An undo that began and was never recorded as ending may have run. It is
// not run again unless a person, told so, approves.
func TestAnUndoCutShortIsNotRunAgainUnasked(t *testing.T) {
	s := newTickets(t)
	ws := workspace(t, map[string]string{"notes.md": "one\n"})
	dir := filepath.Join(t.TempDir(), "store")
	st, err := store.Open(dir)
	must(t, err)
	opt := Options{Undo: map[string]Undo{"create_ticket": undoCreate(s.closer(nil))}}
	rec := recorder(t, ws, st, opt)
	call(t, rec, s.create(), `{"title":"first"}`)
	rec.Close()
	st.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestUndoChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), "REWIND_UNDO_WS="+ws, "REWIND_UNDO_STORE="+dir, "REWIND_UNDO_TICKETS="+s.path)
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("the child was not killed: %v\n%s", err, out)
	}
	if got := s.state(t).Calls; !slices.Equal(got, []string{"create TCK-7731", "close TCK-7731"}) {
		t.Fatalf("calls %q", got)
	}

	rep, err := store.Verify(dir)
	if err != nil || !rep.OK() {
		t.Fatalf("after the kill: %v %v", rep.Problems, err)
	}
	st, err = store.Open(dir)
	must(t, err)
	defer st.Close()
	if got := kinds(st.Records()); got[len(got)-1] != "undoing" {
		t.Fatalf("records %q", got)
	}
	rec = recorder(t, ws, st, opt)
	var seen []UndoCall
	r := restoreTo(t, rec, Before(2), RestoreOptions{Approve: func(_ context.Context, u UndoCall) bool {
		seen = append(seen, u)
		return !u.Unsure
	}})
	if len(seen) != 1 || !seen[0].Unsure || r.Undos[0].Skipped != "not approved" {
		t.Fatalf("asked %+v, got %+v", seen, r.Undos)
	}
	if n := len(s.state(t).Calls); n != 2 {
		t.Fatalf("the undo ran again: %d calls", n)
	}
}

// Through a WAYNE engine: the agent opens a ticket and edits a file, and a
// restore takes back both, the undo keyed to the call it takes back.
func TestAnAgentsTicketIsTakenBack(t *testing.T) {
	s := newTickets(t)
	ws := workspace(t, map[string]string{"README.md": "# demo\n"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Undo: map[string]Undo{"create_ticket": undoCreate(s.closer(nil))}})
	before := state(t, ws)
	fw, err := files.Open(ws)
	must(t, err)
	defer fw.Close()
	run(t, rec.Wrap(append(fw.ChangeTools(), s.create())...), wayne.AllowAll,
		scripted.Call(scripted.Use("t1", "create_ticket", map[string]string{"title": "README is out of date"})),
		scripted.Call(scripted.Use("t2", "write_file", map[string]string{"path": "README.md", "content": "# demo\n\nSee TCK-7731.\n"})),
		scripted.Say("done"),
	)
	r := restoreTo(t, rec, Before(2), RestoreOptions{Approve: (&approver{}).yes})
	same(t, "files", state(t, ws), before)
	if len(r.Undos) != 1 || !r.Undos[0].Ran || s.state(t).Tickets["TCK-7731"] != "closed" {
		t.Fatalf("%+v", r.Undos)
	}
	rs := st.Records()
	if !strings.HasSuffix(rs[1].CallKey, "/t1") || rs[len(rs)-2].CallKey != "undo/"+rs[1].CallKey {
		t.Fatalf("keys %q and %q", rs[1].CallKey, rs[len(rs)-2].CallKey)
	}
}
