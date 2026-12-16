package vault

import (
	"errors"
	"fmt"
	"net/rpc"
	"path/filepath"
	"sync"

	"github.com/Vasant18/rewind/store"
)

// Open connects to the vault listening on socket and opens the store for
// workspace. write asks for the workspace's writer lease, which a recorder
// needs; reading needs none.
func Open(socket, workspace string, write bool) (*store.Store, error) {
	ws, err := filepath.Abs(workspace)
	if err == nil {
		ws, err = filepath.EvalSymlinks(ws)
	}
	if err != nil {
		return nil, err
	}
	c, err := rpc.Dial("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("the vault at %s: %w", socket, err)
	}
	if err := c.Call("Vault.Hello", HelloArgs{Workspace: ws, Write: write}, &struct{}{}); err != nil {
		c.Close()
		return nil, fmt.Errorf("the vault at %s: %w", socket, err)
	}
	r := &remote{c: c, socket: socket, ws: ws}
	if err := r.fetch(); err != nil {
		c.Close()
		return nil, err
	}
	return &store.Store{Backend: r}, nil
}

// remote is a store reached through a vault. It keeps a copy of the
// timeline, and asks only for records it has not seen.
type remote struct {
	c          *rpc.Client
	socket, ws string

	mu   sync.Mutex
	recs []store.Record
	head store.Hash
}

func (r *remote) call(method string, args, reply any) error {
	if err := r.c.Call("Vault."+method, args, reply); err != nil {
		return fmt.Errorf("vault: %w", err)
	}
	return nil
}

func (r *remote) Describe() string { return "vault " + r.socket + " for " + r.ws }
func (r *remote) Local() string    { return "" }

func (r *remote) Has(h store.Hash) bool {
	var ok bool
	return r.call("Has", h, &ok) == nil && ok
}

func (r *remote) Put(data []byte) (store.Hash, error) {
	var h store.Hash
	err := r.call("Put", data, &h)
	// The vault named it; the name must be the bytes' own.
	if err == nil && h != store.Sum(data) {
		err = errors.New("vault: the stored object came back under another name")
	}
	return h, err
}

func (r *remote) Get(h store.Hash) ([]byte, error) {
	var b []byte
	if err := r.call("Get", h, &b); err != nil {
		return nil, err
	}
	// Checked here too: the bytes crossed a socket.
	if store.Sum(b) != h {
		return nil, &store.CorruptError{Hash: h}
	}
	return b, nil
}

func (r *remote) Size(h store.Hash) (int64, error) {
	var n int64
	err := r.call("Size", h, &n)
	return n, err
}

func (r *remote) Append(e store.Record) (store.Record, store.Hash, error) {
	var out Appended
	if err := r.call("Append", e, &out); err != nil {
		return e, store.Hash{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if out.Record.Seq == int64(len(r.recs))+1 {
		r.recs = append(r.recs, out.Record)
		r.head = out.Hash
	}
	return out.Record, out.Hash, nil
}

// fetch brings the copy of the timeline up to date.
func (r *remote) fetch() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var more []store.Record
	if err := r.call("Records", len(r.recs), &more); err != nil {
		return err
	}
	if len(more) == 0 {
		return nil
	}
	r.recs = append(r.recs, more...)
	return r.call("Head", struct{}{}, &r.head)
}

func (r *remote) Records() []store.Record {
	r.fetch()
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]store.Record(nil), r.recs...)
}

func (r *remote) Head() store.Hash {
	r.fetch()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.head
}

// Bind holds the store to the workspace it was opened for.
func (r *remote) Bind(workspace string) error {
	if workspace != r.ws {
		return fmt.Errorf("the vault store was opened for %s, not %s", r.ws, workspace)
	}
	return nil
}

func (r *remote) Workspace() string {
	var ws string
	r.call("Workspace", struct{}{}, &ws)
	return ws
}

func (r *remote) Index(key string) ([]byte, error) {
	var b []byte
	err := r.call("Index", key, &b)
	return b, err
}

func (r *remote) SetIndex(key string, b []byte) error {
	return r.call("SetIndex", IndexArgs{Key: key, Data: b}, &struct{}{})
}

func (r *remote) Verify() (store.Report, error) {
	var rep store.Report
	err := r.call("Verify", struct{}{}, &rep)
	return rep, err
}

func (r *remote) Close() error { return r.c.Close() }
