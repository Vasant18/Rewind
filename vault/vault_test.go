package vault

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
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
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// serve starts a vault and returns its socket and root. With who, the vault
// takes connections to come from whoever it says.
func serve(t *testing.T, who ...func(net.Conn) (peer, error)) (socket, root string) {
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
	if len(who) > 0 {
		srv.peerOf = who[0]
	}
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

// An undo crosses the vault and back: the step keeps it, the restore runs
// it, and the vault's store records both.
func TestAnUndoGoesThroughTheVault(t *testing.T) {
	socket, _ := serve(t)
	ws := workspace(t)
	st, err := Open(socket, ws, true)
	must(t, err)
	defer st.Close()
	type in struct {
		ID string `json:"id"`
	}
	var closed []string
	closer := tool.New("close_ticket", "closes a ticket", func(_ context.Context, x in) (string, error) {
		closed = append(closed, x.ID)
		return "closed", nil
	})
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &detect.Config{}, Undo: map[string]rewind.Undo{"open_ticket": {By: closer,
		Input: func(json.RawMessage, string, error) (json.RawMessage, error) { return []byte(`{"id":"TCK-9"}`), nil }}}})
	must(t, err)
	defer rec.Close()
	opener := tool.New("open_ticket", "opens a ticket", func(context.Context, struct{}) (string, error) { return "opened", nil })
	_, err = rec.Wrap(opener)[0].Run(tool.WithCallKey(context.Background(), "run/t1"), json.RawMessage(`{}`))
	must(t, err)
	if u := st.Records()[1].Undo; u == nil || u.Tool != "close_ticket" || string(u.Input) != `{"id":"TCK-9"}` {
		t.Fatalf("the step's undo after the vault: %+v", u)
	}
	r, err := rec.Restore(rewind.Before(2), rewind.RestoreOptions{Approve: func(context.Context, rewind.UndoCall) bool { return true }})
	must(t, err)
	if !r.Undos[0].Ran || len(closed) != 1 || closed[0] != "TCK-9" {
		t.Fatalf("undos %+v, closed %q", r.Undos, closed)
	}
	if rs := st.Records(); rs[3].Kind != store.Undo || rs[3].Undoes != 2 {
		t.Fatalf("the undo record after the vault: %+v", rs[3])
	}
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
	if _, err := Open(socket, ws, true); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("process %d is recording", os.Getpid())) {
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
	treeBytes := []byte("rewind tree 1\n[]")
	tree := store.Sum(treeBytes)
	must(t, c.Call("Vault.Put", PutArgs{Name: tree, Data: treeBytes}, &struct{}{}))
	// In a plaintext store an object must hash to the name it is put under.
	if err := c.Call("Vault.Put", PutArgs{Name: store.Sum([]byte("other")), Data: treeBytes}, &struct{}{}); err == nil {
		t.Fatal("put an object under another object's name")
	}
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
	want := []string{"Append", "Get", "Has", "Head", "Hello", "Index", "Keys", "Put", "Records", "SetIndex", "SetKeys", "Size", "Verify", "Workspace"}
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

func TestTheKernelNamesWhoConnects(t *testing.T) {
	sd, err := os.MkdirTemp("/tmp", "rv-")
	must(t, err)
	defer os.RemoveAll(sd)
	l, err := net.Listen("unix", filepath.Join(sd, "s"))
	must(t, err)
	defer l.Close()
	go func() {
		c, _ := net.Dial("unix", filepath.Join(sd, "s"))
		time.Sleep(200 * time.Millisecond)
		c.Close()
	}()
	c, err := l.Accept()
	must(t, err)
	defer c.Close()
	p, err := peerOf(c)
	must(t, err)
	if p.uid != uint32(os.Getuid()) || p.pid != int32(os.Getpid()) {
		t.Fatalf("peer %+v, want uid %d pid %d", p, os.Getuid(), os.Getpid())
	}
}

// users makes each new connection come from the next user in uids.
func users(uids ...uint32) func(net.Conn) (peer, error) {
	var n atomic.Int32
	return func(net.Conn) (peer, error) {
		i := int(n.Add(1)) - 1
		if i >= len(uids) {
			return peer{}, errors.New("nobody")
		}
		return peer{uid: uids[i], pid: 1}, nil
	}
}

func TestEachUserHasRecordsOfTheirOwn(t *testing.T) {
	socket, _ := serve(t, users(1000, 1001, 1001))
	ws := workspace(t)
	alice, err := Open(socket, ws, true) // uid 1000
	must(t, err)
	defer alice.Close()
	tree, _ := alice.PutTree(nil)
	if _, _, err := alice.Append(store.Record{Kind: store.Snapshot, After: tree, Note: "alice's"}); err != nil {
		t.Fatal(err)
	}
	// Another user asking for the same path gets a store of their own: not
	// alice's records, and not alice's lease.
	bob, err := Open(socket, ws, true) // uid 1001
	must(t, err)
	defer bob.Close()
	if n := len(bob.Records()); n != 0 {
		t.Fatalf("another user sees %d of alice's records", n)
	}
	bobReads, err := Open(socket, ws, false) // uid 1001 again
	must(t, err)
	defer bobReads.Close()
	if n := len(bobReads.Records()); n != 0 {
		t.Fatal("another user reads alice's records")
	}
}

func TestSomeoneTheKernelCannotNameIsRefused(t *testing.T) {
	socket, _ := serve(t, users()) // nobody the kernel could name
	if _, err := Open(socket, workspace(t), false); err == nil {
		t.Fatal("served a peer nobody could name")
	}
}

func TestAnOversizedMessageIsRefusedBeforeItIsRead(t *testing.T) {
	socket, _ := serve(t)
	c, err := net.Dial("unix", socket)
	must(t, err)
	// A gob length of 2 GiB, and nothing after it.
	c.Write([]byte{0xFC, 0x7F, 0xFF, 0xFF, 0xFF})
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the vault kept a connection that claimed a 2 GiB message")
	}
	c.Close()
	// It is still serving, and large but allowed objects go through.
	ws := workspace(t)
	st, err := Open(socket, ws, true)
	must(t, err)
	defer st.Close()
	big := make([]byte, 10<<20)
	for i := range big {
		big[i] = byte(i * 7)
	}
	if _, err := st.Put(big); err != nil {
		t.Fatalf("a 10 MiB object: %v", err)
	}
	if _, err := st.Put(make([]byte, maxFrame+1)); err == nil {
		t.Fatal("an object over the limit was taken")
	}
}

// A user who opens many connections only uses up their own share.
func TestOneUserCannotCrowdOutAnother(t *testing.T) {
	uids := make([]uint32, 0, maxUserConn+3)
	for range maxUserConn + 2 {
		uids = append(uids, 1000)
	}
	uids = append(uids, 2000)
	socket, _ := serve(t, users(uids...))
	// A reader only looks at a record that exists, so one connection makes it.
	first, err := rpc.Dial("unix", socket)
	must(t, err)
	must(t, first.Call("Vault.Hello", HelloArgs{Workspace: "/w", Write: true}, &struct{}{}))
	first.Close()
	for range maxUserConn {
		c, err := rpc.Dial("unix", socket)
		must(t, err)
		defer c.Close()
		must(t, c.Call("Vault.Hello", HelloArgs{Workspace: "/w"}, &struct{}{}))
	}
	extra, err := rpc.Dial("unix", socket) // uid 1000's 17th
	must(t, err)
	if err := extra.Call("Vault.Hello", HelloArgs{Workspace: "/w"}, &struct{}{}); err == nil {
		t.Fatal("a user went over their share of connections")
	}
	other, err := Open(socket, workspace(t), true) // uid 2000
	if err != nil {
		t.Fatalf("another user was crowded out: %v", err)
	}
	other.Close()
}

func TestAConnectionThatNeverSaysHelloIsDropped(t *testing.T) {
	defer func(d time.Duration) { helloWithin = d }(helloWithin)
	helloWithin = 100 * time.Millisecond
	socket, _ := serve(t)
	c, err := net.Dial("unix", socket)
	must(t, err)
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	if _, err := c.Read(make([]byte, 1)); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("a silent connection was kept: %v after %v", err, time.Since(start))
	}
	// One that says hello may then stay idle.
	st, err := Open(socket, workspace(t), true)
	must(t, err)
	defer st.Close()
	time.Sleep(300 * time.Millisecond)
	if _, err := st.Put([]byte("still here")); err != nil {
		t.Fatalf("an idle recorder was dropped: %v", err)
	}
}

func TestAUsersMessagesWaitOnlyOnTheirOwnBudget(t *testing.T) {
	u := &user{}
	u.cond = sync.NewCond(&u.mu)
	far := time.Now().Add(time.Minute)
	u.take(maxInFlight-10, far)
	done := make(chan bool)
	go func() { u.take(100, far); done <- true }()
	select {
	case <-done:
		t.Fatal("went over the budget")
	case <-time.After(100 * time.Millisecond):
	}
	u.give(maxInFlight - 10)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("never let through once there was room")
	}
	// Another user's budget is untouched by all this.
	v := &user{}
	v.cond = sync.NewCond(&v.mu)
	v.take(maxInFlight, far)
	// A wait that cannot be met gives up at its deadline.
	if u.take(maxInFlight, time.Now().Add(50*time.Millisecond)) {
		t.Fatal("took more than the budget")
	}
}

// A message that stops arriving does not hold its user's budget, or the
// connection, for ever.
func TestAStalledMessageGivesUp(t *testing.T) {
	defer func(d time.Duration) { progress = d }(progress)
	progress = 200 * time.Millisecond
	socket, _ := serve(t)
	ws, _ := filepath.EvalSymlinks(workspace(t))
	c, err := net.Dial("unix", socket)
	must(t, err)
	defer c.Close()
	// Hello, then the start of a 1 MiB message and nothing more.
	cl := rpc.NewClient(c)
	must(t, cl.Call("Vault.Hello", HelloArgs{Workspace: ws, Write: true}, &struct{}{}))
	c.Write([]byte{0xFD, 0x10, 0x00, 0x00}) // a gob length of 1 MiB
	start := time.Now()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, err := c.Read(make([]byte, 64)); err != nil {
			break
		}
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("a stalled message held the connection for %v", d)
	}
	// The lease went with it, and the budget is free.
	st, err := Open(socket, ws, true)
	must(t, err)
	defer st.Close()
	if _, err := st.Put(make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
}

// A client that asks for something big and never reads the answer does
// not keep the vault writing.
func TestAnAnswerNobodyReadsEndsTheConnection(t *testing.T) {
	defer func(d time.Duration) { progress = d }(progress)
	progress = 300 * time.Millisecond
	socket, _ := serve(t)
	ws := workspace(t)
	w, err := Open(socket, ws, true)
	must(t, err)
	big := make([]byte, 32<<20)
	for i := range big {
		big[i] = byte(i)
	}
	h, err := w.Put(big)
	must(t, err)
	w.Close()

	c, err := net.Dial("unix", socket)
	must(t, err)
	defer c.Close()
	ws, _ = filepath.EvalSymlinks(ws)
	// Hello for the lease, then a Get for 32 MiB, written by hand: nothing
	// on this side ever reads, so the answer cannot be written.
	go c.Write(calls(t, rpcCall{"Vault.Hello", HelloArgs{Workspace: ws, Write: true}}, rpcCall{"Vault.Get", h}))
	time.Sleep(2 * time.Second)
	// The vault gave up on that answer and ended the connection, so its
	// writer lease is free again.
	w2, err := Open(socket, ws, true)
	if err != nil {
		t.Fatalf("the stuck connection still holds the lease: %v", err)
	}
	w2.Close()
}

type rpcCall struct {
	method string
	args   any
}

// calls is a run of net/rpc calls as gob puts them on the wire, to send
// without a client that would read the answers.
func calls(t *testing.T, cs ...rpcCall) []byte {
	var b bytes.Buffer
	enc := gob.NewEncoder(&b)
	for i, c := range cs {
		must(t, enc.Encode(rpc.Request{ServiceMethod: c.method, Seq: uint64(i + 1)}))
		must(t, enc.Encode(c.args))
	}
	return b.Bytes()
}

// The deadline holds even when it falls between the check and the wait.
func TestABudgetWaitAlwaysEnds(t *testing.T) {
	u := &user{}
	u.cond = sync.NewCond(&u.mu)
	u.take(maxInFlight, time.Now().Add(time.Minute))
	for range 200 {
		start := time.Now()
		if u.take(1, time.Now().Add(time.Millisecond)) {
			t.Fatal("took more than the budget")
		}
		if time.Since(start) > time.Second {
			t.Fatalf("a 1 ms wait took %v", time.Since(start))
		}
	}
}

// Encrypted, a store reaches the vault already sealed: the vault, and its
// disk, hold no name or byte of the work.
func TestTheVaultSeesOnlyCiphertext(t *testing.T) {
	socket, root := serve(t)
	ws := workspace(t)
	must(t, os.WriteFile(filepath.Join(ws, "board-minutes.md"), []byte(strings.Repeat("the merger closes in March. ", 30)), 0o644))
	k, err := store.NewKey()
	must(t, err)
	st, err := Open(socket, ws, true)
	must(t, err)
	must(t, st.Encrypt(k.PublicKey()))
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &detect.Config{}})
	must(t, err)
	must(t, step(t, rec, func() { os.WriteFile(filepath.Join(ws, "board-minutes.md"), []byte("gone"), 0o644) }))
	rec.Close()
	st.Close()

	var all []byte
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			all = append(all, b...)
		}
		return nil
	})
	for _, w := range []string{"merger", "board-minutes", "Notes the team keeps", "edit"} {
		if bytes.Contains(all, []byte(w)) {
			t.Errorf("%q is readable in the vault's files", w)
		}
	}

	// With the key, everything comes back, restore included.
	st, err = Open(socket, ws, true)
	must(t, err)
	defer st.Close()
	must(t, st.Unlock(k))
	rec, err = rewind.New(ws, st, rewind.Options{Detect: &detect.Config{}})
	must(t, err)
	defer rec.Close()
	if _, err := rec.Restore(rewind.Before(2), rewind.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "board-minutes.md")); !strings.HasPrefix(string(b), "the merger") {
		t.Fatalf("restored %q", b)
	}
	if rep, err := st.Verify(); err != nil || !rep.OK() {
		t.Fatalf("verify %+v %v", rep, err)
	}
}

// Looking is not recording: a reader who names a workspace with no record gets
// an error, and the vault makes no store for it, so no one can fill the vault's
// disk with empty stores by asking about paths.
func TestAReaderAskingAboutAnUnknownWorkspaceMakesNoStore(t *testing.T) {
	socket, root := serve(t)
	before, err := os.ReadDir(root)
	must(t, err)
	for range 5 {
		if st, err := Open(socket, workspace(t), false); err == nil {
			st.Close()
			t.Fatal("a reader got a store for a workspace nobody recorded")
		} else if !strings.Contains(err.Error(), "no record") {
			t.Fatalf("the error does not say there is no record: %v", err)
		}
	}
	after, err := os.ReadDir(root)
	must(t, err)
	if len(after) != len(before) {
		t.Fatalf("the vault made %d stores for readers", len(after)-len(before))
	}
	// Once someone has recorded it, a reader may look.
	ws := workspace(t)
	w, err := Open(socket, ws, true)
	must(t, err)
	tree, _ := w.PutTree(nil)
	if _, _, err := w.Append(store.Record{Kind: store.Snapshot, After: tree, Note: "first"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	r, err := Open(socket, ws, false)
	must(t, err)
	defer r.Close()
	if n := len(r.Records()); n != 1 {
		t.Fatalf("the reader sees %d records, want 1", n)
	}
}

// A workspace name comes from the client, and the log is read on a terminal.
func TestTheLogHidesNothingTheClientNamed(t *testing.T) {
	root := t.TempDir()
	must(t, os.Chmod(root, 0o700))
	var logged syncBuffer
	srv, err := NewServer(root, log.New(&logged, "", 0))
	must(t, err)
	sd, err := os.MkdirTemp("/tmp", "rv-")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(sd) })
	l, err := net.Listen("unix", filepath.Join(sd, "s"))
	must(t, err)
	go srv.Serve(l)
	t.Cleanup(func() { l.Close(); srv.Close() })
	ws := filepath.Join(t.TempDir(), "ws\r\x1b[2K\u202e\u2800\u200b")
	must(t, os.MkdirAll(ws, 0o755))
	w, err := Open(filepath.Join(sd, "s"), ws, true)
	must(t, err)
	w.Close()
	time.Sleep(200 * time.Millisecond)
	out := logged.String()
	if !strings.Contains(out, "writer for") {
		t.Fatalf("no writer line in %q", out)
	}
	if strings.ContainsAny(out, "\x1b\u202e\u2800\u200b") || strings.Count(out, "\r") > 0 {
		t.Errorf("the log holds a hidden character: %q", out)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
