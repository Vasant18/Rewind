// Package vault keeps Rewind stores in a process of their own, run as a user
// the agent is not. The agent's user, and any shell it runs, can then
// neither change nor delete the record: the store's files belong to the
// vault's user, and the vault offers nothing that removes or replaces
// anything. Objects can be added, checked against their names; records
// can be appended, chained by the vault itself; everything can be read.
//
// Each connection is named by the kernel: a store belongs to the user who
// made it, and no other user can read it or take its lease.
//
// One process may write each workspace's store at a time: the recorder
// takes the lease when it connects, and holds it while connected. Anyone
// else of that user who connects, a shell the agent runs included, can
// only read. A process of the same user that connects first can hold the
// lease and keep the recorder out; recording then fails closed, the
// vault's log names the process, and restarting rewindd clears it. Only
// running the agent's tools as a user of their own would prevent it.
package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Vasant18/rewind/internal/printable"
	"github.com/Vasant18/rewind/store"
)

// MaxObject bounds one object sent to the vault. The rest bound what one
// user can hold of the vault, so no user can crowd out another: their
// connections, the bytes of their messages being read at once, and the
// time a connection may take to say hello.
const (
	MaxObject   = 64 << 20
	maxFrame    = MaxObject + 1<<20 // an object with the call around it
	maxConns    = 1024              // in all
	maxUserConn = 16
	maxInFlight = 128 << 20 // per user
)

// helloWithin is how long a new connection has to say hello, and
// progress how long a message may go without a byte arriving, or wait for
// room in its user's budget.
var (
	helloWithin = 5 * time.Second
	progress    = 30 * time.Second
)

// peer is who connected, as the kernel tells it.
type peer struct {
	uid uint32
	pid int32
}

// Server serves the stores under one root directory.
type Server struct {
	root string
	log  *log.Logger

	// peerOf names who connected; tests stand in for the kernel.
	peerOf func(net.Conn) (peer, error)

	mu     sync.Mutex
	stores map[string]*shared // by user and workspace
	users  map[uint32]*user
	conns  chan struct{}
}

// user is what one user holds of the vault.
type user struct {
	conns int
	mu    sync.Mutex
	cond  *sync.Cond
	bytes int64 // of messages being read
}

// take waits until n more bytes of messages may be held for this user, or
// until the deadline, when it gives up.
func (u *user) take(n int64, deadline time.Time) bool {
	// The lock orders the wake-up after the check: without it, the timer
	// could fire between the check and the wait, and the wait would go on.
	t := time.AfterFunc(time.Until(deadline), func() {
		u.mu.Lock()
		u.cond.Broadcast()
		u.mu.Unlock()
	})
	defer t.Stop()
	u.mu.Lock()
	defer u.mu.Unlock()
	for u.bytes > 0 && u.bytes+n > maxInFlight {
		if !time.Now().Before(deadline) {
			return false
		}
		u.cond.Wait()
	}
	u.bytes += n
	return true
}

func (u *user) give(n int64) {
	if n == 0 {
		return
	}
	u.mu.Lock()
	u.bytes -= n
	u.mu.Unlock()
	u.cond.Broadcast()
}

type shared struct {
	st     *store.Store
	writer *Vault
	users  int
}

// NewServer serves the stores under root, which only the vault's user may
// reach.
func NewServer(root string, logger *log.Logger) (*Server, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a directory only its owner can use (mode 700), not %v", root, info.Mode())
	}
	if logger == nil {
		logger = log.New(os.Stderr, "rewindd: ", log.LstdFlags)
	}
	return &Server{root: root, log: logger, peerOf: peerOf, stores: map[string]*shared{},
		users: map[uint32]*user{}, conns: make(chan struct{}, maxConns)}, nil
}

// Serve answers connections on l until it is closed.
func (s *Server) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		select {
		case s.conns <- struct{}{}:
			go func() {
				defer func() { <-s.conns }()
				s.serveConn(c)
			}()
		default:
			s.log.Print("too many connections; refusing one")
			c.Close()
		}
	}
}

func (s *Server) serveConn(c net.Conn) {
	// Every store belongs to the user who made it: the kernel says who is
	// connecting, and nobody it cannot name is served.
	p, err := s.peerOf(c)
	if err != nil {
		s.log.Printf("refused a connection: %v", err)
		c.Close()
		return
	}
	u, ok := s.join(p.uid)
	if !ok {
		s.log.Printf("refused a connection: uid %d already has %d", p.uid, maxUserConn)
		c.Close()
		return
	}
	defer s.part(p.uid)
	v := &Vault{srv: s, peer: p, conn: c}
	rs := rpc.NewServer()
	if err := rs.Register(v); err != nil {
		s.log.Print(err)
		c.Close()
		return
	}
	// A connection that never says hello does not keep its place. A
	// recorder that has said hello may then sit idle for as long as the
	// agent thinks, holding its lease.
	f := &frames{Conn: c, max: maxFrame, budget: u, until: time.Now().Add(helloWithin)}
	c.SetReadDeadline(f.until)
	v.frames = f
	rs.ServeCodec(newCodec(f))
	f.release()
	v.leave()
}

// join counts a connection against its user, if there is room.
func (s *Server) join(uid uint32) (*user, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[uid]
	if u == nil {
		u = &user{}
		u.cond = sync.NewCond(&u.mu)
		s.users[uid] = u
	}
	if u.conns >= maxUserConn {
		return nil, false
	}
	u.conns++
	return u, true
}

func (s *Server) part(uid uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u := s.users[uid]; u != nil {
		if u.conns--; u.conns == 0 {
			delete(s.users, uid)
		}
	}
}

// Close closes every open store.
func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for ws, sh := range s.stores {
		errs = append(errs, sh.st.Close())
		delete(s.stores, ws)
	}
	return errors.Join(errs...)
}

// Vault is one connection's view of one workspace's store. Its exported
// methods are the whole protocol.
type Vault struct {
	srv    *Server
	peer   peer
	conn   net.Conn
	frames *frames
	key    string // the user and the workspace
	ws     string
	sh     *shared
	write  bool
}

// HelloArgs open a workspace's store.
type HelloArgs struct {
	Workspace string
	Write     bool
}

// Hello opens the store for a workspace, the first call on a connection.
// Write asks for the workspace's one writer lease.
func (v *Vault) Hello(a HelloArgs, _ *struct{}) error {
	if v.sh != nil {
		return errors.New("hello was already said on this connection")
	}
	if !filepath.IsAbs(a.Workspace) || filepath.Clean(a.Workspace) != a.Workspace {
		return fmt.Errorf("workspace %q must be a clean absolute path", a.Workspace)
	}
	s := v.srv
	s.mu.Lock()
	defer s.mu.Unlock()
	// Stores are kept per user: one user can neither read another's record
	// nor take its lease, whatever path is asked for.
	key := fmt.Sprintf("%d\x00%s", v.peer.uid, a.Workspace)
	sh := s.stores[key]
	if sh == nil {
		sum := sha256.Sum256([]byte(key))
		dir := filepath.Join(s.root, hex.EncodeToString(sum[:8]))
		// Looking is not recording: a reader asking about a workspace that
		// has no record gets an error, and no store is made for it.
		if !a.Write && !store.Exists(dir) {
			return fmt.Errorf("the vault has no record of %s", a.Workspace)
		}
		st, err := store.Open(dir)
		if err != nil {
			return err
		}
		if err := st.Bind(a.Workspace); err != nil {
			st.Close()
			return err
		}
		sh = &shared{st: st}
		s.stores[key] = sh
	}
	if a.Write {
		if w := sh.writer; w != nil {
			return fmt.Errorf("process %d is recording %s; restart rewindd to clear a lease it should not hold", w.peer.pid, a.Workspace)
		}
		sh.writer = v
		s.log.Printf("writer for %s: uid %d, pid %d", printable.Line(a.Workspace), v.peer.uid, v.peer.pid)
	}
	sh.users++
	v.key, v.ws, v.sh, v.write = key, a.Workspace, sh, a.Write
	v.frames.hello()
	return nil
}

// leave gives up the lease, and closes the store when nobody is left.
func (v *Vault) leave() {
	if v.sh == nil {
		return
	}
	s := v.srv
	s.mu.Lock()
	defer s.mu.Unlock()
	if v.sh.writer == v {
		v.sh.writer = nil
		s.log.Printf("writer for %s left: uid %d, pid %d", printable.Line(v.ws), v.peer.uid, v.peer.pid)
	}
	if v.sh.users--; v.sh.users == 0 {
		v.sh.st.Close()
		delete(s.stores, v.key)
	}
}

func (v *Vault) reader() (*store.Store, error) {
	if v.sh == nil {
		return nil, errors.New("say hello first")
	}
	return v.sh.st, nil
}

func (v *Vault) writer() (*store.Store, error) {
	st, err := v.reader()
	if err == nil && !v.write {
		err = errors.New("this connection may only read: another process holds the writer lease, or none was asked for")
	}
	return st, err
}

// PutArgs add an object under its name.
type PutArgs struct {
	Name store.Hash
	Data []byte
}

// Put adds an object. The vault never holds an encrypted store's key, so
// it keeps what it is given; a plaintext store's objects must hash to
// their names.
func (v *Vault) Put(a PutArgs, _ *struct{}) error {
	st, err := v.writer()
	if err != nil {
		return err
	}
	if len(a.Data) > MaxObject {
		return fmt.Errorf("object of %d bytes: the vault takes up to %d", len(a.Data), MaxObject)
	}
	if !st.Encrypted() && store.Sum(a.Data) != a.Name {
		return errors.New("the object does not hash to its name")
	}
	return st.Backend.Put(a.Name, a.Data)
}

// Get reads an object as it was put; the client checks it.
func (v *Vault) Get(h store.Hash, data *[]byte) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	*data, err = st.Backend.Get(h)
	return err
}

// Has reports whether an object is stored.
func (v *Vault) Has(h store.Hash, ok *bool) error {
	st, err := v.reader()
	if err == nil {
		*ok = st.Has(h)
	}
	return err
}

// Size is an object's length.
func (v *Vault) Size(h store.Hash, n *int64) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	*n, err = st.Size(h)
	return err
}

// Appended is what Append wrote.
type Appended struct {
	Record store.Record
	Hash   store.Hash
}

// Append adds a record. The vault sets its number and the hash of the
// record before it, and refuses one that names an object it does not have.
func (v *Vault) Append(rec store.Record, out *Appended) error {
	st, err := v.writer()
	if err != nil {
		return err
	}
	out.Record, out.Hash, err = st.Backend.Append(rec)
	return err
}

// Records are the records from number from+1 on.
func (v *Vault) Records(from int, out *[]store.Record) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	rs := st.Backend.Records()
	if from < 0 || from > len(rs) {
		return fmt.Errorf("from %d: there are %d records", from, len(rs))
	}
	*out = rs[from:]
	return nil
}

// Head is the newest record's hash.
func (v *Vault) Head(_ struct{}, h *store.Hash) error {
	st, err := v.reader()
	if err == nil {
		*h = st.Head()
	}
	return err
}

// Workspace is the workspace the store records.
func (v *Vault) Workspace(_ struct{}, ws *string) error {
	st, err := v.reader()
	if err == nil {
		*ws = st.Workspace()
	}
	return err
}

// Index reads a stat cache.
func (v *Vault) Index(key string, b *[]byte) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	*b, err = st.Backend.Index(key)
	return err
}

// IndexArgs save a stat cache.
type IndexArgs struct {
	Key  string
	Data []byte
}

// SetIndex saves a stat cache. Only the writer may: a cache anyone could
// replace could make the next snapshot skip a changed file.
func (v *Vault) SetIndex(a IndexArgs, _ *struct{}) error {
	st, err := v.writer()
	if err != nil {
		return err
	}
	if len(a.Data) > MaxObject {
		return errors.New("stat cache too large")
	}
	return st.Backend.SetIndex(a.Key, a.Data)
}

// Keys reads an encrypted store's sealed data key.
func (v *Vault) Keys(_ struct{}, b *[]byte) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	*b, err = st.Backend.Keys()
	return err
}

// SetKeys makes a new, empty store encrypted.
func (v *Vault) SetKeys(b []byte, _ *struct{}) error {
	st, err := v.writer()
	if err != nil {
		return err
	}
	if len(b) > 1<<20 {
		return errors.New("keys too large")
	}
	return st.Backend.SetKeys(b)
}

// Verify checks the whole store.
func (v *Vault) Verify(_ struct{}, r *store.Report) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	*r, err = st.Backend.Verify()
	return err
}
