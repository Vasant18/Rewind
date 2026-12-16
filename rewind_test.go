package rewind

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func workspace(t *testing.T, fs map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws")
	for name, data := range fs {
		p := filepath.Join(dir, name)
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(data), 0o644))
	}
	return dir
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "store"))
	must(t, err)
	t.Cleanup(func() { st.Close() })
	return st
}

// recorder starts a Recorder with the detector off, unless opt sets it.
func recorder(t *testing.T, ws string, st *store.Store, opt Options) *Recorder {
	t.Helper()
	if opt.Detect == nil {
		opt.Detect = &detect.Config{}
	}
	r, err := New(ws, st, opt)
	must(t, err)
	t.Cleanup(func() { r.Close() })
	return r
}

// run drives a WAYNE engine with a scripted model over the tools.
func run(t *testing.T, tools []tool.Tool, approver wayne.Approver, turns ...scripted.Turn) *wayne.MemoryJournal {
	t.Helper()
	reg, err := tool.NewRegistry(tools...)
	must(t, err)
	eng, err := wayne.New(wayne.Config{Model: scripted.New(turns...), Tools: reg, Approver: approver, ToolTimeout: time.Second})
	must(t, err)
	j := wayne.NewMemoryJournal()
	if _, err := eng.Run(context.Background(), "tidy the workspace", wayne.WithJournal(j)); err != nil {
		t.Fatal(err)
	}
	return j
}

func paths(t *testing.T, st *store.Store, root store.Hash) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	must(t, st.Walk(root, func(p string, _ store.Entry) error { got[p] = true; return nil }))
	return got
}

func TestEveryStepMatchesItsJournalRecord(t *testing.T) {
	ws := workspace(t, map[string]string{"README.md": "# demo\n", "old.txt": "stale", "a.txt": "a", "keep.txt": "k", "src/main.go": "package main\n"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	fw, err := files.Open(ws)
	must(t, err)
	defer fw.Close()

	tools := append(rec.Wrap(fw.ReadTools()...), rec.Wrap(fw.ChangeTools()...)...)
	deny := wayne.ApproverFunc(func(_ context.Context, c wayne.Call) wayne.Decision {
		if c.Tool == "move_file" && strings.Contains(string(c.Input), "keep.txt") {
			return wayne.Decision{Reason: "keep.txt stays"}
		}
		return wayne.Decision{Allow: true}
	})
	j := run(t, tools, deny,
		scripted.Call(scripted.Use("t1", "read_file", map[string]string{"path": "README.md"}),
			scripted.Use("t2", "write_file", map[string]string{"path": "src/new.go", "content": "package main\n"})),
		scripted.Call(scripted.Use("t3", "delete_file", map[string]string{"path": "old.txt"}),
			scripted.Use("t4", "move_file", map[string]string{"from": "a.txt", "to": "b/a.txt"})),
		scripted.Call(scripted.Use("t5", "move_file", map[string]string{"from": "keep.txt", "to": "gone.txt"}),
			scripted.Use("t6", "delete_file", map[string]string{"path": "."})),
		scripted.Say("done"),
	)

	journal, _ := j.Records()
	var runID string
	var started []wayne.Record
	for _, r := range journal {
		switch r.Type {
		case wayne.RecordStart:
			runID = r.RunID
		case wayne.RecordCallStarted:
			started = append(started, r)
		}
	}
	// read_file is read-only and the denied move never started.
	var want []string
	for _, r := range started {
		if r.Tool != "read_file" {
			want = append(want, runID+"/"+r.ToolUseID+" "+r.Tool)
		}
	}
	if strings.Join(want, ",") != runID+"/t2 write_file,"+runID+"/t3 delete_file,"+runID+"/t4 move_file,"+runID+"/t6 delete_file" {
		t.Fatalf("journal started %v", want)
	}

	rs := st.Records()
	if rs[0].Kind != store.Snapshot {
		t.Fatalf("first record %+v", rs[0])
	}
	var got []string
	for i, r := range rs[1:] {
		if r.Kind != store.Step {
			t.Fatalf("record %d is %s", r.Seq, r.Kind)
		}
		got = append(got, r.CallKey+" "+r.Tool)
		if r.Before != rs[i].After {
			t.Errorf("record %d does not start where record %d ended", r.Seq, rs[i].Seq)
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("timeline %v\njournal  %v", got, want)
	}

	write, del, move, bad := rs[1], rs[2], rs[3], rs[4]
	if !paths(t, st, write.After)["src/new.go"] || paths(t, st, write.Before)["src/new.go"] || *write.Changed != (store.Counts{Added: 1}) {
		t.Errorf("write step: %+v", write.Changed)
	}
	if paths(t, st, del.After)["old.txt"] || *del.Changed != (store.Counts{Deleted: 1}) {
		t.Errorf("delete step: %+v", del.Changed)
	}
	if after := paths(t, st, move.After); !after["b/a.txt"] || after["a.txt"] || *move.Changed != (store.Counts{Added: 2, Deleted: 1}) {
		t.Errorf("move step: %+v", move.Changed)
	}
	if bad.Error == "" || bad.Changed != nil || bad.Before != bad.After {
		t.Errorf("failed step: %+v", bad)
	}
	in, err := st.Get(write.Input)
	must(t, err)
	var input map[string]string
	if json.Unmarshal(in, &input); input["path"] != "src/new.go" {
		t.Errorf("stored input %s", in)
	}
	if rec.Err() != nil {
		t.Fatal(rec.Err())
	}
	if r, _ := store.Verify(st.Dir()); !r.OK() {
		t.Fatal(r.Problems)
	}
}

// writer is a tool that writes one file, ignoring its context.
func writer(name, file string, wait, timeout time.Duration) tool.Tool {
	type in struct{}
	return tool.New(name, "writes "+file, func(_ context.Context, _ in) (string, error) {
		time.Sleep(wait)
		return "ok", os.WriteFile(file, []byte(name), 0o644)
	}, tool.Timeout(timeout))
}

func TestChangesOutsideTheAgentAreDrift(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	must(t, os.WriteFile(filepath.Join(ws, "by-hand"), []byte("a person did this"), 0o644))
	run(t, rec.Wrap(writer("w", filepath.Join(ws, "by-agent"), 0, time.Second)), nil,
		scripted.Call(scripted.Use("t1", "w", map[string]string{})), scripted.Say("done"))

	rs := st.Records()
	if len(rs) != 3 || rs[1].Kind != store.Drift || rs[2].Kind != store.Step {
		t.Fatalf("records %v", kinds(rs))
	}
	if d := paths(t, st, rs[1].After); !d["by-hand"] || d["by-agent"] {
		t.Fatal("the drift record holds the wrong change")
	}
	if s := paths(t, st, rs[2].After); !s["by-agent"] || *rs[2].Changed != (store.Counts{Added: 1}) {
		t.Fatalf("the step was blamed for the person's change: %+v", rs[2].Changed)
	}

	// A change while nothing records is drift on the next start.
	rec.Close()
	must(t, os.Remove(filepath.Join(ws, "a")))
	recorder(t, ws, st, Options{})
	if rs := st.Records(); len(rs) != 4 || rs[3].Kind != store.Drift || *rs[3].Changed != (store.Counts{Deleted: 1}) {
		t.Fatalf("records %v", kinds(rs))
	}
	// And nothing when nothing changed.
	recorder(t, ws, st, Options{})
	if n := len(st.Records()); n != 4 {
		t.Fatalf("%d records after an idle start", n)
	}
}

func kinds(rs []store.Record) []string {
	var out []string
	for _, r := range rs {
		out = append(out, string(r.Kind))
	}
	return out
}

func TestAStoreRecordsOneWorkspace(t *testing.T) {
	st := openStore(t)
	recorder(t, workspace(t, map[string]string{"a": "1"}), st, Options{})
	if _, err := New(workspace(t, map[string]string{"b": "2"}), st, Options{}); err == nil {
		t.Fatal("one store recorded two workspaces")
	}
}

// The engine stops waiting for a slow call, but the call goes on. The next
// call waits its turn only until its own deadline, then is not run: the
// engine has already told the model it timed out.
func TestACallTheEngineGaveUpOnHoldsBackTheNext(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	slow := writer("slow", filepath.Join(ws, "slow"), 400*time.Millisecond, 50*time.Millisecond)
	fast := writer("fast", filepath.Join(ws, "fast"), 0, 100*time.Millisecond)
	j := run(t, rec.Wrap(slow, fast), nil,
		scripted.Call(scripted.Use("t1", "slow", map[string]string{}), scripted.Use("t2", "fast", map[string]string{})),
		scripted.Say("done"))
	time.Sleep(500 * time.Millisecond) // let the slow call finish

	if _, err := os.Stat(filepath.Join(ws, "fast")); err == nil {
		t.Fatal("fast ran after the engine reported it as not done")
	}
	journal, _ := j.Records()
	var results []string
	for _, r := range journal {
		if r.Type == wayne.RecordCallFinished {
			results = append(results, r.Tool+": "+r.Result.Text)
		}
	}
	// The engine's deadline and the refusal land together; either way the
	// model hears that fast did not finish.
	if len(results) != 2 || !strings.Contains(results[0], "timed out") || !strings.Contains(results[1], "fast: tool timed out") {
		t.Fatalf("results %q", results)
	}
	rs := st.Records()
	if len(rs) != 2 || rs[1].Tool != "slow" || !strings.Contains(rs[1].Note, "stopped waiting") || !paths(t, st, rs[1].After)["slow"] {
		t.Fatalf("records %+v", rs)
	}
}

func TestReadOnlyToolsAreLeftAloneUnlessAllIsSet(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	fw, err := files.Open(ws)
	must(t, err)
	defer fw.Close()

	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	read := fw.ReadTools()
	if wrapped := rec.Wrap(read...); wrapped[0] != read[0] {
		t.Fatal("a read-only tool was wrapped")
	}

	st2 := openStore(t)
	all := recorder(t, ws, st2, Options{All: true})
	run(t, all.Wrap(read...), nil, scripted.Call(scripted.Use("t1", "read_file", map[string]string{"path": "a"})), scripted.Say("done"))
	if rs := st2.Records(); len(rs) != 2 || rs[1].Tool != "read_file" || rs[1].Changed != nil {
		t.Fatalf("records %v", kinds(rs))
	}
}

func TestRecordingFailsClosed(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1", "locked/x": "2"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	// A directory the snapshot cannot read: nothing can be recorded.
	must(t, os.Chmod(filepath.Join(ws, "locked"), 0))
	t.Cleanup(func() { os.Chmod(filepath.Join(ws, "locked"), 0o755) })

	j := run(t, rec.Wrap(writer("w", filepath.Join(ws, "w1"), 0, time.Second), writer("w2", filepath.Join(ws, "w2"), 0, time.Second)), nil,
		scripted.Call(scripted.Use("t1", "w", map[string]string{})),
		scripted.Call(scripted.Use("t2", "w2", map[string]string{})),
		scripted.Say("done"))
	for _, f := range []string{"w1", "w2"} {
		if _, err := os.Stat(filepath.Join(ws, f)); err == nil {
			t.Errorf("%s ran without being recorded", f)
		}
	}
	if rec.Err() == nil {
		t.Fatal("recorder did not report the failure")
	}
	journal, _ := j.Records()
	for _, r := range journal {
		if r.Type == wayne.RecordCallFinished && !strings.Contains(r.Result.Text, "rewind stopped recording") {
			t.Errorf("%s: %q", r.Tool, r.Result.Text)
		}
	}
}
