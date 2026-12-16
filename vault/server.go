// Package vault keeps Rewind stores in a process of their own, run as a user
// the agent is not. The agent's user, and any shell it runs, can then
// neither change nor delete the record: the store's files belong to the
// vault's user, and the vault offers nothing that removes or replaces
// anything. Objects can be added, checked against their names; records
// can be appended, chained by the vault itself; everything can be read.
//
// One process may write each workspace's store at a time: the recorder
// takes the lease when it connects, and holds it while connected. Anyone
// else who connects, a shell the agent runs included, can only read.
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

	"github.com/Vasant18/rewind/store"
)

// MaxObject bounds one object sent to the vault.
const MaxObject = 64 << 20

// Server serves the stores under one root directory.
type Server struct {
	root string
	log  *log.Logger

	mu     sync.Mutex
	stores map[string]*shared // by workspace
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
	return &Server{root: root, log: logger, stores: map[string]*shared{}}, nil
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
		go s.serveConn(c)
	}
}

func (s *Server) serveConn(c net.Conn) {
	v := &Vault{srv: s}
	rs := rpc.NewServer()
	if err := rs.Register(v); err != nil {
		s.log.Print(err)
		c.Close()
		return
	}
	rs.ServeConn(c)
	v.leave()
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
	srv   *Server
	ws    string
	sh    *shared
	write bool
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
	sh := s.stores[a.Workspace]
	if sh == nil {
		sum := sha256.Sum256([]byte(a.Workspace))
		st, err := store.Open(filepath.Join(s.root, hex.EncodeToString(sum[:8])))
		if err != nil {
			return err
		}
		if err := st.Bind(a.Workspace); err != nil {
			st.Close()
			return err
		}
		sh = &shared{st: st}
		s.stores[a.Workspace] = sh
	}
	if a.Write {
		if sh.writer != nil {
			return fmt.Errorf("another process is recording %s", a.Workspace)
		}
		sh.writer = v
		s.log.Printf("writer for %s", a.Workspace)
	}
	sh.users++
	v.ws, v.sh, v.write = a.Workspace, sh, a.Write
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
		s.log.Printf("writer for %s left", v.ws)
	}
	if v.sh.users--; v.sh.users == 0 {
		v.sh.st.Close()
		delete(s.stores, v.ws)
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

// Put adds an object and returns its name.
func (v *Vault) Put(data []byte, h *store.Hash) error {
	st, err := v.writer()
	if err != nil {
		return err
	}
	if len(data) > MaxObject {
		return fmt.Errorf("object of %d bytes: the vault takes up to %d", len(data), MaxObject)
	}
	*h, err = st.Put(data)
	return err
}

// Get reads an object, checked against its name.
func (v *Vault) Get(h store.Hash, data *[]byte) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	*data, err = st.Get(h)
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
	out.Record, out.Hash, err = st.Append(rec)
	return err
}

// Records are the records from number from+1 on.
func (v *Vault) Records(from int, out *[]store.Record) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	rs := st.Records()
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
	*b, err = st.Index(key)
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
	return st.SetIndex(a.Key, a.Data)
}

// Verify checks the whole store.
func (v *Vault) Verify(_ struct{}, r *store.Report) error {
	st, err := v.reader()
	if err != nil {
		return err
	}
	*r, err = st.Verify()
	return err
}
