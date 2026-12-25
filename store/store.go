// Package store keeps Rewind's record: file chunks, directory trees and the
// timeline, in a directory the agent cannot reach.
//
// Objects are named by their SHA-256 and never change once written. Each
// is written to a temp file, fsynced, made read-only and hard-linked into
// place, which fails rather than replace an existing name. The timeline is
// written last, after a barrier, so a crash leaves at most a temp file or
// an object nothing refers to, never a timeline record pointing at
// something missing.
package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

const (
	objectsDir   = "objects"
	tmpDir       = "tmp"
	timelineFile = "timeline"
	lockFile     = "lock"
)

// Store is an open store: on this machine, or reached through a vault
// that runs as another user (see the vault package). The two behave the
// same; only where the bytes live differs. Naming objects, checking them
// and, for an encrypted store, sealing them all happen here, so a backend
// holds bytes it need not understand.
type Store struct {
	Backend
	seal *sealer // set once an encrypted store is unlocked

	mu     sync.Mutex
	opened []Record // records with their sealed parts opened
}

// Backend is where a store's objects, timeline and stat cache live. It
// keeps bytes under the names it is given.
type Backend interface {
	// Describe says where the store is, for people.
	Describe() string
	// Local is the store's directory on this machine, or "" when it is
	// reached through a vault.
	Local() string
	Has(h Hash) bool
	// Put keeps data under name; Get returns it as it was put.
	Put(name Hash, data []byte) error
	Get(name Hash) ([]byte, error)
	Size(h Hash) (int64, error)
	Append(e Record) (Record, Hash, error)
	Records() []Record
	Head() Hash
	// Keys and SetKeys keep an encrypted store's sealed data key. SetKeys
	// works once, on an empty store.
	Keys() ([]byte, error)
	SetKeys(b []byte) error
	Bind(workspace string) error
	Workspace() string
	// Index and SetIndex keep a snapshotter's stat cache. It lives with
	// the store, out of the agent's reach: a cache the agent could edit
	// could make a snapshot skip a changed file.
	Index(key string) ([]byte, error)
	SetIndex(key string, b []byte) error
	Verify() (Report, error)
	Close() error
}

// files is a store in a directory on this machine. One process at a time
// may hold it.
type files struct {
	dir  string
	lock *os.File
	tl   *timeline
}

// CorruptError means an object's bytes no longer hash to its name.
type CorruptError struct{ Hash Hash }

func (e *CorruptError) Error() string { return "object " + e.Hash.String() + " is damaged" }

// failpoint lets tests stop a write part way, as a crash would.
var failpoint func(op string) error

func fail(op string) error {
	if failpoint == nil {
		return nil
	}
	return failpoint(op)
}

// Exists reports whether dir holds a store, without opening or creating one.
func Exists(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, timelineFile))
	return err == nil && fi.Mode().IsRegular()
}

// Torn reports whether the timeline in dir ends in a line that does not check:
// what a crash leaves, and what an edit of the newest record looks like. Open
// would cut that line off. Torn reads the file and changes nothing, so a
// monitor can ask before it opens a store it must not repair.
func Torn(dir string) (bool, error) {
	f, err := os.Open(filepath.Join(dir, timelineFile))
	if err != nil {
		return false, err
	}
	defer f.Close()
	t, err := readTimeline(f)
	return t.torn, err
}

// Open opens the store in dir, creating it if needed, and takes its lock.
func Open(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{abs, filepath.Join(abs, objectsDir), filepath.Join(abs, tmpDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	lf, err := os.OpenFile(filepath.Join(abs, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lock(lf); err != nil {
		lf.Close()
		return nil, fmt.Errorf("store %s is in use by another process: %w", abs, err)
	}
	if err := syncDir(abs); err != nil {
		lf.Close()
		return nil, err
	}
	tl, err := openTimeline(filepath.Join(abs, timelineFile))
	if err != nil {
		lf.Close()
		return nil, fmt.Errorf("store %s: %w", abs, err)
	}
	return &Store{Backend: &files{dir: abs, lock: lf, tl: tl}}, nil
}

// Dir is the store's directory, or a description of where it is when it is
// reached through a vault.
func (s *Store) Dir() string {
	if d := s.Local(); d != "" {
		return d
	}
	return s.Describe()
}

func (s *files) Describe() string { return s.dir }
func (s *files) Local() string    { return s.dir }

// Verify checks the store; see the package function Verify.
func (s *files) Verify() (Report, error) { return Verify(s.dir) }

// Close releases the timeline and the lock.
func (s *files) Close() error {
	return errors.Join(s.tl.close(), s.lock.Close())
}

func objectPath(dir string, h Hash) string {
	x := h.String()
	return filepath.Join(dir, objectsDir, x[:2], x[2:])
}

// Has reports whether the object is in the store. It does not check the
// object's bytes; Get and Verify do.
func (s *files) Has(h Hash) bool {
	_, err := os.Lstat(objectPath(s.dir, h))
	return err == nil
}

// Put keeps data under name. Putting a name twice keeps the first.
func (s *files) Put(h Hash, data []byte) error {
	p := objectPath(s.dir, h)
	if _, err := os.Lstat(p); err == nil {
		return nil
	}
	shard := filepath.Dir(p)
	if _, err := os.Lstat(shard); errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(shard, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := fsyncDir(filepath.Dir(shard)); err != nil {
			return err
		}
	}
	tmp, err := s.writeTemp(data)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := fail("object.link"); err != nil {
		return err
	}
	if err := os.Link(tmp, p); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := fail("object.syncdir"); err != nil {
		return err
	}
	return fsyncDir(shard)
}

func (s *files) writeTemp(data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Join(s.dir, tmpDir), "obj-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	err = func() error {
		if err := fail("object.write"); err != nil {
			f.Write(data[:len(data)/2])
			return err
		}
		if _, err := f.Write(data); err != nil {
			return err
		}
		if err := fail("object.sync"); err != nil {
			return err
		}
		if err := fsync(f); err != nil {
			return err
		}
		return f.Chmod(0o444)
	}()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// Size is an object's length, without reading it.
func (s *files) Size(h Hash) (int64, error) {
	info, err := os.Stat(objectPath(s.dir, h))
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Get returns the bytes kept under a name.
func (s *files) Get(h Hash) ([]byte, error) { return os.ReadFile(objectPath(s.dir, h)) }

// get reads a plaintext store's object, checked against its name.
func get(dir string, h Hash) ([]byte, error) {
	b, err := os.ReadFile(objectPath(dir, h))
	if err != nil {
		return nil, err
	}
	if Sum(b) != h {
		return nil, &CorruptError{h}
	}
	return b, nil
}

// Put stores data and returns its name: its SHA-256, or in an encrypted
// store a keyed hash, its contents sealed. Storing the same bytes twice
// keeps one copy.
func (s *Store) Put(data []byte) (Hash, error) {
	if s.seal != nil {
		h := s.seal.name(data)
		return h, s.Backend.Put(h, s.seal.object(h, data))
	}
	if err := s.locked(); err != nil {
		return Hash{}, err
	}
	h := Sum(data)
	return h, s.Backend.Put(h, data)
}

// Get returns an object's bytes, checked against its name.
func (s *Store) Get(h Hash) ([]byte, error) {
	raw, err := s.Backend.Get(h)
	if err != nil {
		return nil, err
	}
	if s.seal != nil {
		return s.seal.open(h, raw)
	}
	if err := s.locked(); err != nil {
		return nil, err
	}
	if Sum(raw) != h {
		return nil, &CorruptError{h}
	}
	return raw, nil
}

// PutFile splits r into chunks and stores them.
func (s *Store) PutFile(r io.Reader) (chunks []Hash, size int64, err error) {
	err = Split(r, func(c []byte) error {
		h, err := s.Put(c)
		if err != nil {
			return err
		}
		chunks = append(chunks, h)
		size += int64(len(c))
		return nil
	})
	return chunks, size, err
}

// Copy writes the file made of chunks to w.
func (s *Store) Copy(w io.Writer, chunks []Hash) (int64, error) {
	var n int64
	for _, h := range chunks {
		b, err := s.Get(h)
		if err != nil {
			return n, err
		}
		m, err := io.Copy(w, bytes.NewReader(b))
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return fsync(d)
}
