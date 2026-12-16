// Package snap records a workspace into a store, one tree per directory.
//
// A file is read again only when its stat changed since the last snapshot,
// as git's index works: size, mtime, ctime, inode and device must all
// match. A process cannot set ctime, so putting an mtime back after an edit
// does not hide the edit. A file modified within the clock's granularity of
// being read is read again next time, since a second write in the same tick
// would leave its stat unchanged (git calls these "racy").
//
// Nothing is skipped by default: an ignore list is a place to hide damage.
package snap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Vasant18/rewind/store"
)

// racyWindow covers filesystems with coarse timestamps (FAT keeps two
// seconds). Files changed this close to being read are read again.
var racyWindow = 2 * time.Second

type key struct {
	Size, Mtime, Ctime int64
	Ino, Dev           uint64
}

type cached struct {
	Key    key          `json:"key"`
	Seen   int64        `json:"seen"` // when it was read, in Unix nanoseconds
	Chunks []store.Hash `json:"chunks,omitempty"`
}

// Options change what a snapshot records.
type Options struct {
	// Exclude leaves paths out. A pattern without a slash matches any name
	// in the tree, one with a slash matches a whole path from the
	// workspace root; both use path.Match. An excluded directory is not
	// entered.
	Exclude []string
}

// Snapshotter records one workspace.
type Snapshotter struct {
	dir       string
	root      *os.Root
	st        *store.Store
	opt       Options
	index     map[string]cached
	indexPath string
}

// Result is what one snapshot recorded.
type Result struct {
	Root     store.Hash
	Files    int   // regular files recorded
	Bytes    int64 // their total size
	Read     int   // files read this time; the rest matched the stat cache
	Skipped  []string
	Excluded []string
}

// New prepares snapshots of dir into st. The store must not be inside the
// workspace, where the agent could reach it, nor the workspace inside the
// store.
func New(dir string, st *store.Store, opt Options) (*Snapshotter, error) {
	ws, err := resolve(dir)
	if err != nil {
		return nil, err
	}
	sd, err := resolve(st.Dir())
	if err != nil {
		return nil, err
	}
	if within(sd, ws) {
		return nil, fmt.Errorf("the store %s is inside the workspace %s, where the agent could reach it", sd, ws)
	}
	if within(ws, sd) {
		return nil, fmt.Errorf("the workspace %s is inside the store %s", ws, sd)
	}
	for _, p := range opt.Exclude {
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("exclude pattern %q: %w", p, err)
		}
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(ws))
	s := &Snapshotter{
		dir: ws, root: root, st: st, opt: opt,
		indexPath: filepath.Join(sd, "index", hex.EncodeToString(sum[:8])+".json"),
	}
	s.loadIndex()
	return s, nil
}

// Dir is the workspace, absolute and with symlinks resolved.
func (s *Snapshotter) Dir() string { return s.dir }

// Close releases the workspace.
func (s *Snapshotter) Close() error { return s.root.Close() }

func resolve(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// within reports whether p is dir or under it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// The index only saves reading: a missing or damaged one means every file
// is read again, never that a change is missed.
func (s *Snapshotter) loadIndex() {
	s.index = map[string]cached{}
	b, err := os.ReadFile(s.indexPath)
	if err != nil {
		return
	}
	if json.Unmarshal(b, &s.index) != nil {
		s.index = map[string]cached{}
	}
}

func (s *Snapshotter) saveIndex() error {
	b, err := json.Marshal(s.index)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.indexPath), 0o700); err != nil {
		return err
	}
	tmp := s.indexPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.indexPath)
}

// Snapshot records the workspace as it is now. Each file's content matches
// a stat of that file, but the snapshot is not atomic across files: a
// workspace changing while it is walked is caught as drift by the next one.
func (s *Snapshotter) Snapshot() (Result, error) {
	w := &walker{s: s, next: map[string]cached{}}
	root, err := w.dir(".")
	if err != nil {
		return w.res, err
	}
	w.res.Root = root
	changed := w.res.Read > 0 || len(w.next) != len(s.index)
	s.index = w.next
	if changed {
		if err := s.saveIndex(); err != nil {
			return w.res, fmt.Errorf("saving the stat cache: %w", err)
		}
	}
	return w.res, nil
}

type walker struct {
	s    *Snapshotter
	next map[string]cached
	res  Result
}

func (w *walker) excluded(p, name string) bool {
	for _, pat := range w.s.opt.Exclude {
		target := name
		if strings.Contains(pat, "/") {
			target = p
		}
		if ok, _ := path.Match(pat, target); ok {
			return true
		}
	}
	return false
}

func (w *walker) skip(p, why string) { w.res.Skipped = append(w.res.Skipped, p+" ("+why+")") }

func (w *walker) dir(rel string) (store.Hash, error) {
	f, err := w.s.root.Open(rel)
	if err != nil {
		return store.Hash{}, err
	}
	des, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return store.Hash{}, fmt.Errorf("reading %s: %w", rel, err)
	}
	slices.SortFunc(des, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	var es []store.Entry
	for _, de := range des {
		name := de.Name()
		p := path.Join(rel, name)
		if w.excluded(p, name) {
			w.res.Excluded = append(w.res.Excluded, p)
			continue
		}
		if !utf8.ValidString(name) {
			w.skip(p, "name is not UTF-8")
			continue
		}
		info, err := w.s.root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed while we walked
		}
		if err != nil {
			return store.Hash{}, err
		}
		// Set-id and sticky bits are not recorded, so no restore sets them.
		e := store.Entry{Name: name, Mode: info.Mode().Perm()}
		switch {
		case info.IsDir():
			if e.Tree, err = w.dir(p); err != nil {
				return store.Hash{}, err
			}
			e.Kind = store.Dir
		case info.Mode()&fs.ModeSymlink != 0:
			if e.Target, err = w.s.root.Readlink(p); err != nil {
				return store.Hash{}, err
			}
			if e.Target == "" || !utf8.ValidString(e.Target) {
				w.skip(p, "link target is not UTF-8")
				continue
			}
			e.Kind = store.Link
		case info.Mode().IsRegular():
			if e.Chunks, e.Size, err = w.file(p, info); err != nil {
				return store.Hash{}, err
			}
			e.Kind = store.File
		default:
			w.skip(p, kindOf(info.Mode()))
			continue
		}
		es = append(es, e)
	}
	return w.s.st.PutTree(es)
}

func kindOf(m fs.FileMode) string {
	switch {
	case m&fs.ModeNamedPipe != 0:
		return "named pipe"
	case m&fs.ModeSocket != 0:
		return "socket"
	case m&fs.ModeDevice != 0:
		return "device"
	}
	return "special file"
}

func (w *walker) file(p string, info fs.FileInfo) ([]store.Hash, int64, error) {
	k, ok := statKey(info)
	if c, hit := w.s.index[p]; ok && hit && c.Key == k && settled(c) && w.stored(c.Chunks) {
		w.keep(p, c, k.Size)
		return c.Chunks, k.Size, nil
	}
	for range 3 {
		c, size, done, err := w.read(p, info)
		if err != nil || done {
			return c.Chunks, size, err
		}
		if info, err = w.s.root.Lstat(p); err != nil {
			return nil, 0, err
		}
		if !info.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("%s stopped being a file while it was read", p)
		}
	}
	return nil, 0, fmt.Errorf("%s kept changing while it was read", p)
}

// read stores the file's content. done is false when the file changed
// under us: another file put in its place, or a write while we read.
func (w *walker) read(p string, info fs.FileInfo) (c cached, size int64, done bool, err error) {
	// O_NONBLOCK: a pipe swapped in for the file must not hang the walk.
	f, err := w.s.root.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return c, 0, false, nil // became a symlink
		}
		return c, 0, false, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return c, 0, false, err
	}
	if !os.SameFile(info, before) || !before.Mode().IsRegular() {
		return c, 0, false, nil
	}
	seen := time.Now().UnixNano()
	chunks, size, err := w.s.st.PutFile(f)
	if err != nil {
		return c, 0, false, fmt.Errorf("reading %s: %w", p, err)
	}
	after, err := f.Stat()
	if err != nil {
		return c, 0, false, err
	}
	k1, ok1 := statKey(before)
	k2, _ := statKey(after)
	if k1 != k2 || size != after.Size() {
		return c, 0, false, nil
	}
	c = cached{Key: k1, Seen: seen, Chunks: chunks}
	w.res.Read++
	if ok1 {
		w.keep(p, c, size)
	} else {
		w.res.Files++
		w.res.Bytes += size
	}
	return c, size, true, nil
}

// settled reports whether a cached entry was read long enough after its
// last change to be trusted. ctime counts as well as mtime: a process can
// set mtime back, not ctime.
func settled(c cached) bool {
	return max(c.Key.Mtime, c.Key.Ctime) < c.Seen-int64(racyWindow)
}

func (w *walker) keep(p string, c cached, size int64) {
	w.next[p] = c
	w.res.Files++
	w.res.Bytes += size
}

func (w *walker) stored(chunks []store.Hash) bool {
	for _, h := range chunks {
		if !w.s.st.Has(h) {
			return false
		}
	}
	return true
}
