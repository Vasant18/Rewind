package anchor_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/anchor"
	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	cpserver "github.com/Vasant18/veil/controlplane/server"
	cpstore "github.com/Vasant18/veil/controlplane/store"
	"github.com/Vasant18/wayne/tool"
)

const (
	admin = "admin-token-0123456789"
	token = "rewind-plane-token-0123"
	other = "other-plane-token-01234"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// controlPlane is VEIL's control plane, the real one, in this process.
func controlPlane(t *testing.T) *httptest.Server {
	t.Helper()
	db, err := cpstore.Open(filepath.Join(t.TempDir(), "cp.db"))
	must(t, err)
	srv, err := cpserver.New(db, admin, map[string]string{"laptop": token, "intruder": other})
	must(t, err)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); db.Close() })
	return ts
}

type fixture struct {
	t     *testing.T
	ws    string
	dir   string
	cp    *anchor.Client
	n     int
	st    *store.Store
	rec   *rewind.Recorder
	opens int
}

func newFixture(t *testing.T, url string) *fixture {
	ws := filepath.Join(t.TempDir(), "ws")
	must(t, os.MkdirAll(ws, 0o755))
	must(t, os.WriteFile(filepath.Join(ws, "a.txt"), []byte("one"), 0o644))
	f := &fixture{t: t, ws: ws, dir: filepath.Join(t.TempDir(), "store"), cp: anchor.New(url, token)}
	must(t, f.open())
	t.Cleanup(f.close)
	return f
}

func (f *fixture) open() error {
	st, err := store.Open(f.dir)
	if err != nil {
		return err
	}
	rec, err := rewind.New(f.ws, st, rewind.Options{Detect: &detect.Config{}, Anchor: f.cp})
	if err != nil {
		st.Close()
		return err
	}
	f.st, f.rec = st, rec
	return nil
}

func (f *fixture) close() {
	if f.rec != nil {
		f.rec.Close()
		f.st.Close()
		f.rec, f.st = nil, nil
	}
}

func (f *fixture) step() error {
	f.n++
	type in struct{}
	tl := tool.New("edit", "edits", func(context.Context, in) (string, error) {
		return "ok", os.WriteFile(filepath.Join(f.ws, "a.txt"), []byte(fmt.Sprint("version ", f.n)), 0o644)
	})
	_, err := f.rec.Wrap(tl)[0].Run(tool.WithCallKey(context.Background(), fmt.Sprintf("run/t%d", f.n)), json.RawMessage(`{}`))
	return err
}

func TestEveryRecordIsAnchored(t *testing.T) {
	cp := controlPlane(t)
	f := newFixture(t, cp.URL)
	for range 4 {
		must(t, f.step())
	}
	chain := anchor.Chain(f.st)
	as, err := f.cp.Anchors(context.Background(), chain[0])
	must(t, err)
	if len(as) != len(chain) || len(chain) != 5 {
		t.Fatalf("%d records, %d anchors", len(chain), len(as))
	}
	if p := anchor.Check(chain, as, nil); len(p) != 0 {
		t.Fatal(p)
	}
}

// rechain rewrites the timeline file the way someone who can write the
// store would: edit a record, then recompute every hash after it, so the
// chain is whole and the store verifies.
func rechain(t *testing.T, dir string, edit func(seq int, rec map[string]any)) {
	t.Helper()
	p := filepath.Join(dir, "timeline")
	b, err := os.ReadFile(p)
	must(t, err)
	var out []string
	prev, touched := "", false
	for i, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		sum, body, _ := strings.Cut(line, " ")
		var rec map[string]any
		must(t, json.Unmarshal([]byte(body), &rec))
		before := fmt.Sprint(rec)
		edit(i+1, rec)
		// Lines before the edit stay as they were.
		if touched = touched || fmt.Sprint(rec) != before; !touched {
			out, prev = append(out, line), sum
			continue
		}
		if prev == "" {
			delete(rec, "prev")
		} else {
			rec["prev"] = prev
		}
		nb, _ := json.Marshal(rec)
		h := sha256.Sum256(nb)
		prev = hex.EncodeToString(h[:])
		out = append(out, prev+" "+string(nb))
	}
	must(t, os.WriteFile(p, []byte(strings.Join(out, "\n")+"\n"), 0o600))
}

func TestARewrittenHistoryIsCaught(t *testing.T) {
	cp := controlPlane(t)
	f := newFixture(t, cp.URL)
	for range 4 {
		must(t, f.step())
	}
	f.close()
	rechain(t, f.dir, func(seq int, rec map[string]any) {
		if seq == 3 {
			rec["note"] = "nothing happened here"
		}
	})
	// The store's own check cannot tell: the chain is whole.
	if r, err := store.Verify(f.dir); err != nil || !r.OK() {
		t.Fatalf("the rewrite does not even verify: %v %v", r.Problems, err)
	}
	err := f.open()
	if err == nil || !strings.Contains(err.Error(), "record 3 is not the record that was anchored") {
		t.Fatalf("recorded over a rewritten history: %v", err)
	}
}

func TestRecordsCutFromTheEndAreCaught(t *testing.T) {
	cp := controlPlane(t)
	f := newFixture(t, cp.URL)
	for range 4 {
		must(t, f.step())
	}
	f.close()
	p := filepath.Join(f.dir, "timeline")
	b, _ := os.ReadFile(p)
	lines := strings.SplitAfter(string(b), "\n")
	must(t, os.WriteFile(p, []byte(strings.Join(lines[:3], "")), 0o600))
	if r, _ := store.Verify(f.dir); !r.OK() {
		t.Fatal(r.Problems)
	}
	if err := f.open(); err == nil || !strings.Contains(err.Error(), "records were removed from the end") {
		t.Fatalf("recorded over a cut history: %v", err)
	}
}

func TestAReplacedStoreIsCaught(t *testing.T) {
	cp := controlPlane(t)
	f := newFixture(t, cp.URL)
	for range 2 {
		must(t, f.step())
	}
	f.close()
	// A fresh store for the same workspace, as if the old one were thrown away.
	must(t, os.RemoveAll(f.dir))
	if err := f.open(); err == nil || !strings.Contains(err.Error(), "another history of this workspace") {
		t.Fatalf("recorded over a replaced store: %v", err)
	}
}

// Another history arriving at the control plane while recording stops it.
func TestAConflictWhileRecordingStops(t *testing.T) {
	cp := controlPlane(t)
	f := newFixture(t, cp.URL)
	must(t, f.step())
	chain := anchor.Chain(f.st)
	// Someone anchors a different record 3 before the recorder writes its own.
	forged := store.Sum([]byte("forged"))
	must(t, f.cp.Send(context.Background(), anchor.Anchor{Record: chain[0], Seq: int64(len(chain) + 1), Head: forged, Name: anchor.Name(f.rec.Dir())}))
	f.step()
	if err := f.rec.Err(); err == nil || !strings.Contains(err.Error(), "another hash") {
		t.Fatalf("recording went on: %v", err)
	}
	if err := f.step(); err == nil {
		t.Fatal("a call ran after the anchor said the history differs")
	}
}

func TestRecordingStopsWhenTheAnchorIsGoneTooLong(t *testing.T) {
	cp := controlPlane(t)
	f := newFixture(t, cp.URL)
	must(t, f.step())
	cp.Close()
	for range 2 {
		f.step()
	}
	if f.rec.Err() != nil {
		t.Fatal("stopped before the lag ran out")
	}
	f.step()
	if err := f.rec.Err(); err == nil || !strings.Contains(err.Error(), "taken no record since") {
		t.Fatalf("recording went on without its anchor: %v", err)
	}
}

// A store's first hash is no secret. Another plane that anchors it first,
// and a rewritten history with it, fills only its own copy: this plane
// still anchors the store, and its copy still holds.
func TestAnotherPlaneCannotTakeOver(t *testing.T) {
	cp := controlPlane(t)
	f := newFixture(t, cp.URL)
	f.close()
	f.cp = nil
	must(t, f.open()) // a store recorded before it was anchored
	must(t, f.step())
	chain := anchor.Chain(f.st)
	f.close()
	intruder := anchor.New(cp.URL, other)
	ctx := context.Background()
	for _, a := range []anchor.Anchor{
		{Record: chain[0], Seq: 1, Head: chain[0], Name: anchor.Name(f.ws)},
		{Record: chain[0], Seq: 2, Head: store.Sum([]byte("x")), Name: anchor.Name(f.ws)},
		{Record: chain[0], Seq: 99, Head: store.Sum([]byte("y")), Name: anchor.Name(f.ws)},
	} {
		must(t, intruder.Send(ctx, a))
	}

	f.cp = anchor.New(cp.URL, token)
	must(t, f.open())
	must(t, f.step())
	chain = anchor.Chain(f.st)
	as, err := f.cp.Anchors(ctx, chain[0])
	must(t, err)
	hs, err := f.cp.Histories(ctx, f.ws)
	must(t, err)
	if p := anchor.Check(chain, as, hs); len(p) != 0 || len(as) == 0 || as[len(as)-1].Seq != int64(len(chain)) {
		t.Fatalf("this plane's copy: %+v %v", as, p)
	}
	theirs, err := intruder.Anchors(ctx, chain[0])
	must(t, err)
	if len(theirs) != 3 {
		t.Fatalf("the other plane's copy: %+v", theirs)
	}
}
