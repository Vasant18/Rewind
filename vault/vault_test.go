package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne/tool"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// serve starts a vault and returns its socket and root.
func serve(t *testing.T) (socket, root string) {
	t.Helper()
	root = t.TempDir()
	must(t, os.Chmod(root, 0o700))
	// Unix socket paths are short on macOS: keep it out of the long temp dir.
	sd, err := os.MkdirTemp("/tmp", "rv-")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(sd) })
	socket = filepath.Join(sd, "s")
	srv, err := NewServer(root, log.New(io.Discard, "", 0))
	must(t, err)
	l, err := net.Listen("unix", socket)
	must(t, err)
	go srv.Serve(l)
	t.Cleanup(func() { l.Close(); srv.Close() })
	return socket, root
}

func workspace(t *testing.T) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "ws")
	for i := range 5 {
		p := filepath.Join(ws, fmt.Sprintf("doc%d.md", i))
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(strings.Repeat("Notes the team keeps, dated and signed. ", 20)), 0o644))
	}
	return ws
}

func step(t *testing.T, rec *rewind.Recorder, fn func()) error {
	t.Helper()
	type in struct{}
	tl := tool.New("edit", "edits", func(context.Context, in) (string, error) { fn(); return "ok", nil })
	_, err := rec.Wrap(tl)[0].Run(tool.WithCallKey(context.Background(), "run/t"), json.RawMessage(`{}`))
	return err
}

func TestARecorderWorksThroughTheVault(t *testing.T) {
	socket, root := serve(t)
	ws := workspace(t)
	st, err := Open(socket, ws, true)
	must(t, err)
	defer st.Close()
	if st.Local() != "" {
		t.Fatal("a vault store claims to be local")
	}
	cfg := detect.Defaults()
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &cfg})
	must(t, err)
	defer rec.Close()
	before, _ := os.ReadFile(filepath.Join(ws, "doc0.md"))
	must(t, step(t, rec, func() { os.WriteFile(filepath.Join(ws, "doc0.md"), []byte("rewritten"), 0o644) }))
	must(t, step(t, rec, func() { os.Remove(filepath.Join(ws, "doc1.md")) }))
	if n := len(st.Records()); n != 3 {
		t.Fatalf("%d records", n)
	}
	if _, err := rec.Restore(rewind.Before(2), rewind.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "doc0.md")); string(got) != string(before) {
		t.Fatal("not restored")
	}
	if _, err := os.Stat(filepath.Join(ws, "doc1.md")); err != nil {
		t.Fatal("doc1.md not restored")
	}
	rep, err := st.Verify()
	if err != nil || !rep.OK() || rep.Records != 4 {
		t.Fatalf("verify %+v %v", rep, err)
	}
	// The store and its stat cache are in the vault's root, nowhere near
	// the workspace.
	if idx, _ := filepath.Glob(filepath.Join(root, "*", "index", "*.json")); len(idx) != 1 {
		t.Fatalf("stat cache: %v", idx)
	}
}

func TestOneWriterPerWorkspace(t *testing.T) {
	socket, _ := serve(t)
	ws := workspace(t)
	w, err := Open(socket, ws, true)
	must(t, err)
	if _, err := Open(socket, ws, true); err == nil || !strings.Contains(err.Error(), "another process is recording") {
		t.Fatalf("a second writer: %v", err)
	}
	r, err := Open(socket, ws, false)
	must(t, err)
	defer r.Close()
	if _, err := r.Put([]byte("x")); err == nil {
		t.Error("a reader stored an object")
	}
	if err := r.SetIndex("ab", []byte("{}")); err == nil {
		t.Error("a reader replaced the stat cache")
	}
	tree, _ := w.PutTree(nil)
	if _, _, err := r.Append(store.Record{Kind: store.Snapshot, After: tree}); err == nil {
		t.Error("a reader appended a record")
	}
	if _, _, err := w.Append(store.Record{Kind: store.Snapshot, After: tree}); err != nil {
		t.Fatal(err)
	}
	if n := len(r.Records()); n != 1 {
		t.Fatalf("the reader sees %d records", n)
	}
	// When the writer goes, the lease is free again.
	w.Close()
	w2, err := Open(socket, ws, true)
	must(t, err)
	w2.Close()
}

// A client speaking the protocol by hand gets no more than the API allows.
func TestTheVaultChainsAndChecksWhatItIsSent(t *testing.T) {
	socket, _ := serve(t)
	ws, _ := filepath.EvalSymlinks(workspace(t))
	c, err := rpc.Dial("unix", socket)
	must(t, err)
	defer c.Close()
	must(t, c.Call("Vault.Hello", HelloArgs{Workspace: ws, Write: true}, &struct{}{}))
	var tree store.Hash
	must(t, c.Call("Vault.Put", []byte("rewind tree 1\n[]"), &tree))
	var out Appended
	// A forged number and chain are replaced by the vault's own.
	must(t, c.Call("Vault.Append", store.Record{Seq: 99, Prev: store.Sum([]byte("forged")), Kind: store.Snapshot, After: tree}, &out))
	if out.Record.Seq != 1 || !out.Record.Prev.IsZero() {
		t.Fatalf("the vault kept a forged chain: %+v", out.Record)
	}
	// A record naming an object the vault does not have is refused.
	if err := c.Call("Vault.Append", store.Record{Kind: store.Snapshot, After: store.Sum([]byte("missing"))}, &out); err == nil {
		t.Fatal("appended a record ahead of its data")
	}
	for _, bad := range []string{"relative/ws", "/a/../b", ""} {
		c2, _ := rpc.Dial("unix", socket)
		if err := c2.Call("Vault.Hello", HelloArgs{Workspace: bad}, &struct{}{}); err == nil {
			t.Errorf("hello for %q", bad)
		}
		c2.Close()
	}
	var rep store.Report
	must(t, c.Call("Vault.Verify", struct{}{}, &rep))
	if !rep.OK() {
		t.Fatal(rep.Problems)
	}
}

// Nothing in the protocol removes or replaces anything. Adding a method
// must be a decision this test makes visible.
func TestTheProtocolOnlyAddsAndReads(t *testing.T) {
	var got []string
	ty := reflect.TypeOf(&Vault{})
	for i := range ty.NumMethod() {
		got = append(got, ty.Method(i).Name)
	}
	want := []string{"Append", "Get", "Has", "Head", "Hello", "Index", "Put", "Records", "SetIndex", "Size", "Verify", "Workspace"}
	if !slices.Equal(got, want) {
		t.Fatalf("the protocol is %v", got)
	}
}

func TestTheRootMustBeTheVaultsAlone(t *testing.T) {
	root := t.TempDir()
	must(t, os.Chmod(root, 0o755))
	if _, err := NewServer(root, nil); err == nil {
		t.Fatal("served a root others can read")
	}
}

func TestTheRecordOutlivesTheVaultProcess(t *testing.T) {
	socket, root := serve(t)
	ws := workspace(t)
	st, err := Open(socket, ws, true)
	must(t, err)
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &detect.Config{}})
	must(t, err)
	must(t, step(t, rec, func() { os.WriteFile(filepath.Join(ws, "doc0.md"), []byte("x"), 0o644) }))
	rec.Close()
	st.Close()

	// A second vault on the same root, as after a restart.
	srv, err := NewServer(root, log.New(io.Discard, "", 0))
	must(t, err)
	socket2 := socket + "2"
	l, err := net.Listen("unix", socket2)
	must(t, err)
	defer l.Close()
	go srv.Serve(l)
	st2, err := Open(socket2, ws, false)
	must(t, err)
	defer st2.Close()
	if n := len(st2.Records()); n != 2 {
		t.Fatalf("%d records after a restart", n)
	}
}
