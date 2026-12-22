package arkstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Vasant18/ark/chunk"
	"github.com/Vasant18/ark/meta"
	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne/tool"
)

func open(t *testing.T, cfg Config) *store.Store {
	t.Helper()
	st, err := Open(context.Background(), cfg)
	must(t, err)
	t.Cleanup(func() { st.Close() })
	return st
}

// writer is a tool that writes one file, as an agent's step would.
type writer struct {
	path, data string
}

func (w writer) Info() tool.Info {
	return tool.Info{Name: "write", Description: "writes a file", Schema: json.RawMessage(`{"type":"object"}`), Timeout: 10 * time.Second}
}
func (w writer) Run(ctx context.Context, in json.RawMessage) (string, error) {
	return "ok", os.WriteFile(w.path, []byte(w.data), 0o644)
}

func workspace(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws")
	for name, data := range files {
		p := filepath.Join(dir, name)
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(data), 0o644))
	}
	return dir
}

func step(t *testing.T, rec *rewind.Recorder, path, data string) {
	t.Helper()
	w := rec.Wrap(writer{path, data})[0]
	if _, err := w.Run(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

// Rewind's recorder, on a store that is on a cluster: it records steps, the store
// is opened again from the catalog alone with the same timeline and objects, and a
// restore puts the workspace back, even with a storage node down.
func TestARecorderOnTheClusterRestoresAfterReopening(t *testing.T) {
	c := newTestCluster(t, 4)
	ws := workspace(t, map[string]string{"a.txt": "one", "dir/b.txt": "two"})
	cfg := c.config("demo", 0)
	st := open(t, cfg)
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &detect.Config{}})
	must(t, err)
	step(t, rec, filepath.Join(ws, "a.txt"), "changed by step 1")
	step(t, rec, filepath.Join(ws, "new.txt"), "made by step 2")
	rec.Close()
	before := st.Records()
	head := st.Head()
	if len(before) != 3 {
		t.Fatalf("%d records: %+v", len(before), before)
	}

	// Another process, later: the same store, from the catalog.
	cfg2 := cfg
	cfg2.Dir = t.TempDir()
	st2 := open(t, cfg2)
	if got := st2.Records(); len(got) != len(before) || st2.Head() != head || got[2].After != before[2].After {
		t.Fatalf("reopened with %d records, head %v (was %d, %v)", len(got), st2.Head(), len(before), head)
	}
	rep, err := st2.Verify()
	must(t, err)
	if !rep.OK() || rep.Records != 3 || rep.Objects == 0 || rep.Head != head {
		t.Fatalf("%+v", rep)
	}
	if st2.Workspace() != st.Workspace() || st2.Workspace() == "" {
		t.Errorf("workspace %q, was %q", st2.Workspace(), st.Workspace())
	}

	// A node goes down; the data is on the others.
	c.kill(c.nodes[1])
	rec2, err := rewind.New(ws, st2, rewind.Options{Detect: &detect.Config{}})
	must(t, err)
	defer rec2.Close()
	// Record 1 is the first snapshot, 2 the first step, 3 the second.
	if _, err := rec2.Restore(rewind.Before(3), rewind.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(ws, "a.txt")); got != "changed by step 1" {
		t.Errorf("a.txt is %q after a restore to before the second step", got)
	}
	if got := read(t, filepath.Join(ws, "new.txt")); strings.HasPrefix(got, "made") {
		t.Errorf("new.txt survived the restore: %q", got)
	}
	if _, err := rec2.Restore(rewind.After(1), rewind.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(ws, "a.txt")); got != "one" {
		t.Errorf("a.txt is %q after a restore to the start", got)
	}
}

// An encrypted store names its objects by an HMAC, so the name is not the
// address of the bytes: the catalog keeps the one for the other, and a store opened
// again from it needs its key.
func TestAnEncryptedStoreOnTheClusterNeedsItsKey(t *testing.T) {
	c := newTestCluster(t, 3)
	ws := workspace(t, map[string]string{"secret.txt": "the plans"})
	cfg := c.config("sealed", 0)
	st := open(t, cfg)
	key, err := store.NewKey()
	must(t, err)
	must(t, st.Encrypt(key.PublicKey()))
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &detect.Config{}})
	must(t, err)
	step(t, rec, filepath.Join(ws, "secret.txt"), "the plans, changed")
	rec.Close()

	cfg2 := cfg
	cfg2.Dir = t.TempDir()
	st2 := open(t, cfg2)
	if !st2.Encrypted() {
		t.Fatal("the reopened store is not encrypted")
	}
	if _, err := st2.Get(st.Records()[1].After); err == nil {
		t.Error("an encrypted store was read without its key")
	}
	must(t, st2.Unlock(key))
	rs := st2.Records()
	if len(rs) != 2 || rs[1].Kind != store.Step {
		t.Fatalf("records %+v", rs)
	}
	rep, err := st2.Verify()
	must(t, err)
	if !rep.OK() {
		t.Fatalf("%+v", rep)
	}
	// Nothing on the nodes is the plaintext.
	for _, n := range c.nodes {
		hs, _ := n.st.List("", 1<<20)
		for _, h := range hs {
			data, _ := n.st.Get(h)
			if bytes.Contains(data, []byte("the plans")) {
				t.Fatalf("node %s holds plaintext", n.id)
			}
		}
	}
}

// What the catalog lists survives the cluster's collection, which sweeps chunks no
// backup uses; an object that was put and never named by a record does not.
func TestObjectsNamedByARecordSurviveCollection(t *testing.T) {
	c := newTestClusterGC(t, 3, 300*time.Millisecond)
	st := open(t, c.config("gc", 0))
	keep := []byte("an object a record names")
	orphan := []byte("an object nothing names")
	keepHash, err := st.Put(keep)
	must(t, err)
	orphanHash, err := st.Put(orphan)
	must(t, err)
	_ = orphanHash
	// A record names one of them, as a snapshot does.
	_, _, err = st.Append(store.Record{Kind: store.Snapshot, After: keepHash})
	must(t, err)
	// The orphan was put in the same breath, so it is listed too: put another one
	// after, which no record will name, and let collection run.
	lonely := []byte("put after the record, never named")
	lonelyAddr := chunk.Sum(lonely)
	if _, err := st.Put(lonely); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for c.held(lonelyAddr) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the object nothing names was never collected")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Several more rounds: what is listed stays.
	time.Sleep(3 * time.Second)
	rep, err := st.Verify()
	must(t, err)
	for _, p := range rep.Problems {
		if strings.Contains(p, keepHash.String()) {
			t.Errorf("a named object was lost: %s", p)
		}
	}
	if got, err := st.Get(keepHash); err != nil || !bytes.Equal(got, keep) {
		t.Errorf("%q %v", got, err)
	}
}

func TestTwoWritersDoNotForkTheTimeline(t *testing.T) {
	c := newTestCluster(t, 3)
	cfg := c.config("fork", 0)
	a := open(t, cfg)
	cfg2 := cfg
	cfg2.Dir = t.TempDir()
	b := open(t, cfg2)
	h, _ := a.Put([]byte("x"))
	if _, _, err := a.Append(store.Record{Kind: store.Snapshot, After: h}); err != nil {
		t.Fatal(err)
	}
	h2, _ := b.Put([]byte("y"))
	if _, _, err := b.Append(store.Record{Kind: store.Snapshot, After: h2}); err == nil || !strings.Contains(err.Error(), "another writer") {
		t.Fatalf("a second writer appended record 1: %v", err)
	}
}

func TestManyObjectsAreSplitAcrossManifests(t *testing.T) {
	defer func(old int) { perManifest = old }(perManifest)
	perManifest = 40
	c := newTestCluster(t, 3)
	cfg := c.config("many", 0)
	st := open(t, cfg)
	var last store.Hash
	for i := 0; i < perManifest+15; i++ {
		h, err := st.Put([]byte(fmt.Sprintf("object %d", i)))
		must(t, err)
		last = h
	}
	_, _, err := st.Append(store.Record{Kind: store.Snapshot, After: last})
	must(t, err)
	bs, err := c.meta.Backups(context.Background(), "rewind/many")
	must(t, err)
	if len(bs) < 2 {
		t.Fatalf("%d backups for %d objects", len(bs), perManifest+15)
	}
	cfg2 := cfg
	cfg2.Dir = t.TempDir()
	st2 := open(t, cfg2)
	rep, err := st2.Verify()
	must(t, err)
	if rep.Objects != perManifest+15 || !rep.OK() {
		t.Fatalf("%d objects: %+v", rep.Objects, rep.Problems)
	}
}

func TestTheBackendsSmallPrint(t *testing.T) {
	c := newTestCluster(t, 3)
	cfg := c.config("small", 0)
	st := open(t, cfg)

	// An empty object, and one over a chunk.
	empty, err := st.Put(nil)
	must(t, err)
	if got, err := st.Get(empty); err != nil || len(got) != 0 {
		t.Errorf("empty: %v %v", got, err)
	}
	if _, err := st.Put(bytes.Repeat([]byte("x"), chunk.Max+1)); err == nil {
		t.Error("an object over a chunk was taken")
	}
	// Missing objects are ErrNotExist, as on a disk.
	if _, err := st.Get(store.Sum([]byte("never"))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%v", err)
	}
	if st.Has(store.Sum([]byte("never"))) {
		t.Error("Has of what is not there")
	}
	// A record naming what is not stored is refused.
	if _, _, err := st.Append(store.Record{Kind: store.Snapshot, After: store.Sum([]byte("nowhere"))}); err == nil {
		t.Error("a record named an object that is not stored")
	}
	// One workspace.
	must(t, st.Bind("/ws/one"))
	must(t, st.Bind("/ws/one"))
	if err := st.Bind("/ws/two"); err == nil {
		t.Error("a second workspace")
	}
	cfg2 := cfg
	cfg2.Dir = t.TempDir()
	st2 := open(t, cfg2)
	if st2.Workspace() != "/ws/one" {
		t.Errorf("workspace %q", st2.Workspace())
	}
	if err := st2.Bind("/ws/two"); err == nil {
		t.Error("a second workspace after reopening")
	}
	// The stat cache is local.
	must(t, st.SetIndex("ab12", []byte("cache")))
	if got, _ := st.Index("ab12"); string(got) != "cache" {
		t.Errorf("%q", got)
	}
	if got, _ := st2.Index("ab12"); got != nil {
		t.Errorf("another directory's cache: %q", got)
	}
	if err := st.SetIndex("../x", nil); err == nil {
		t.Error("an index key that is a path")
	}
	// Keys: once, on an empty store.
	h, _ := st.Put([]byte("x"))
	st.Append(store.Record{Kind: store.Snapshot, After: h})
	if err := st.Backend.SetKeys([]byte("k")); err == nil {
		t.Error("keys on a store with records")
	}
	if err := st.Close(); err != nil {
		t.Error(err)
	}
	if _, err := Open(context.Background(), Config{}); err == nil {
		t.Error("an empty config")
	}
}

// A set's lock keeps its backups from being forgotten, however the cluster is asked.
func TestTheTimelineIsLockedAgainstForgetting(t *testing.T) {
	c := newTestCluster(t, 3)
	st := open(t, c.config("locked", 24*time.Hour))
	h, _ := st.Put([]byte("x"))
	_, _, err := st.Append(store.Record{Kind: store.Snapshot, After: h})
	must(t, err)
	bs, err := c.meta.Backups(context.Background(), "rewind/locked")
	must(t, err)
	if len(bs) != 1 || !bs[0].LockUntil.After(time.Now().Add(23*time.Hour)) {
		t.Fatalf("%+v", bs)
	}
	if err := c.meta.Forget(context.Background(), "rewind/locked", bs[0].ID); !errors.Is(err, meta.ErrLocked) {
		t.Errorf("forgetting a locked record: %v", err)
	}
}

// An object that a sweep took before its record was written is sent again inside
// the commit's session, so the record never names what the cluster no longer has.
func TestAnObjectSweptBeforeItsRecordIsSentAgain(t *testing.T) {
	c := newTestClusterGC(t, 3, 300*time.Millisecond)
	st := open(t, c.config("swept", 0))
	data := []byte("put, swept, and then named by a record")
	h, err := st.Put(data)
	must(t, err)
	addr := chunk.Sum(data)
	deadline := time.Now().Add(20 * time.Second)
	for c.held(addr) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the unnamed object was never swept")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, _, err := st.Append(store.Record{Kind: store.Snapshot, After: h}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Get(h); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("%q %v", got, err)
	}
	if n := c.held(addr); n < 2 {
		t.Errorf("the object is on %d nodes after its record", n)
	}
}

// A timeline with two different records for one place, which only another
// writer could have made, is refused when the store is opened.
func TestAForkedTimelineIsRefusedOnOpen(t *testing.T) {
	c := newTestCluster(t, 3)
	cfg := c.config("forked", 0)
	st := open(t, cfg)
	h, _ := st.Put([]byte("x"))
	rec, _, err := st.Append(store.Record{Kind: store.Snapshot, After: h})
	must(t, err)

	// Another record 1, with other content, as a second writer's commit would leave.
	b := st.Backend.(*backend)
	var chain store.Chain
	other, line, _, err := chain.Next(store.Record{Kind: store.Snapshot, After: h, Note: "the other writer"})
	must(t, err)
	if other.Seq != rec.Seq {
		t.Fatal("not the same place")
	}
	b.mu.Lock()
	err = b.commit(context.Background(), nil, line, other.Seq)
	b.mu.Unlock()
	must(t, err)

	cfg2 := cfg
	cfg2.Dir = t.TempDir()
	if _, err := Open(context.Background(), cfg2); err == nil || !strings.Contains(err.Error(), "forked") {
		t.Fatalf("a forked timeline was opened: %v", err)
	}
}

// A record that is missing from the middle is not a timeline with a short history:
// it is refused.
func TestAGapInTheTimelineIsRefusedOnOpen(t *testing.T) {
	c := newTestCluster(t, 3)
	cfg := c.config("gap", 0)
	st := open(t, cfg)
	h, _ := st.Put([]byte("x"))
	_, _, err := st.Append(store.Record{Kind: store.Snapshot, After: h})
	must(t, err)
	b := st.Backend.(*backend)
	var chain store.Chain
	e1, l1, h1, _ := chain.Next(store.Record{Kind: store.Snapshot, After: h})
	chain.Add(e1, h1)
	chain.Add(e1, h1) // a chain with a record 2 that is not in the catalog's record 1's line
	e3, l3, _, err := chain.Next(store.Record{Kind: store.Step, Before: h, After: h})
	must(t, err)
	_ = l1
	b.mu.Lock()
	err = b.commit(context.Background(), nil, l3, e3.Seq) // record 3, with no record 2
	b.mu.Unlock()
	must(t, err)
	cfg2 := cfg
	cfg2.Dir = t.TempDir()
	if _, err := Open(context.Background(), cfg2); err == nil {
		t.Fatal("a timeline with a record missing was opened")
	}
}
