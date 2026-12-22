// Package arkstore keeps a Rewind store on an ARK cluster: its objects as ARK
// chunks, its timeline as ARK backups.
//
// Rewind's store is a set of named objects and a hash-chained timeline of records.
// ARK is chunks named by the SHA-256 of their bytes, and a catalog of backups,
// each a manifest of the chunks it uses. The two meet like this:
//
//   - An object is stored as the chunk named by the SHA-256 of the bytes Rewind
//     hands over. For an unencrypted store that is the object's own name; for an
//     encrypted one (named by an HMAC, so that the name tells nothing about the
//     content) the name differs, and the store keeps the name's address in the
//     manifests below.
//   - Every Append commits a backup in the store's set. Its manifest lists, as
//     files, each object put since the last one ("o/<name>" with the chunk that
//     holds it) and the record's line ("r/<seq>"). A chunk is kept by ARK's
//     collection only while a backup lists it, so an object is as safe as the
//     record that names it, and a set's lock (a compliance lock: it only grows)
//     keeps the timeline and everything it points to from being forgotten.
//   - Opening the store reads the set's manifests back: the objects' index, and
//     the lines, which are checked as a chain.
//
// One writer at a time, as with a store in a directory: another that appends in
// between is noticed before a record is committed, and a timeline that has forked
// is refused when it is opened. The stat cache stays on this machine, in Dir, out
// of the agent's reach, since a cache it could edit could make a snapshot skip a
// changed file.
package arkstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Vasant18/ark/chunk"
	"github.com/Vasant18/ark/client"
	"github.com/Vasant18/ark/manifest"
	"github.com/Vasant18/ark/meta"
	"github.com/Vasant18/ark/place"
	"github.com/Vasant18/rewind/store"
)

// Config says where the store is.
type Config struct {
	// Meta is the cluster's metadata, for the catalog.
	Meta *meta.Client
	// Cluster is a client for the storage nodes, asked afresh now and then since
	// the nodes' health changes; see Nodes for the usual one.
	Cluster func(ctx context.Context) (*client.Cluster, error)
	// Name names the store in the catalog: its backups are in the sets
	// "rewind/<Name>" and "rewind/<Name>/meta".
	Name string
	// Dir is where the stat cache is kept, on this machine.
	Dir string
	// Lock locks every record, and every object it names, against being forgotten
	// for this long (0: not locked). It only ever grows.
	Lock time.Duration
}

// Nodes is the usual Config.Cluster: the nodes the metadata lists, but for dead
// ones, since a dead node's address may be somebody else's and every call
// carries the cluster token; suspect nodes are read but not written to.
func Nodes(m *meta.Client, token string) func(context.Context) (*client.Cluster, error) {
	return func(ctx context.Context) (*client.Cluster, error) {
		all, err := m.Members(ctx)
		if err != nil {
			return nil, err
		}
		var ms []place.Member
		var avoid []string
		for _, x := range all {
			switch x.Health {
			case meta.Dead:
				continue
			case meta.Suspect:
				avoid = append(avoid, x.ID)
			}
			ms = append(ms, place.Member{ID: x.ID, URL: x.URL})
		}
		if len(ms) == 0 {
			return nil, errors.New("the metadata lists no live storage node")
		}
		c, err := client.NewCluster(ms, token, min(3, len(ms)), min(2, len(ms)))
		if err != nil {
			return nil, err
		}
		c.Avoid(avoid...)
		return c, nil
	}
}

const (
	callLimit = 60 * time.Second
	// Objects wait in memory for the record that names them; past this, they are
	// committed on their own, which also frees the memory.
	flushBytes   = 64 << 20
	flushObjects = 4000
	clusterTTL   = 20 * time.Second
)

// perManifest is how many objects one manifest lists: it is one chunk of at most
// 4 MiB, and an object takes about 250 bytes of it. A variable so a test can make
// it small.
var perManifest = 8000

// Open opens the store, reading its catalog. It returns a store like any other:
// the recorder, the restore and the investigator cannot tell it is on a cluster.
func Open(ctx context.Context, cfg Config) (*store.Store, error) {
	if cfg.Meta == nil || cfg.Cluster == nil || cfg.Name == "" || cfg.Dir == "" {
		return nil, errors.New("arkstore: a store needs the cluster's metadata and nodes, a name and a directory")
	}
	if len(cfg.Name) > 80 || strings.ContainsFunc(cfg.Name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return nil, errors.New("arkstore: the name is up to 80 printable characters")
	}
	if err := os.MkdirAll(filepath.Join(cfg.Dir, "index"), 0o700); err != nil {
		return nil, err
	}
	b := &backend{cfg: cfg, set: "rewind/" + cfg.Name, metaSet: "rewind/" + cfg.Name + "/meta", index: map[store.Hash]obj{}}
	if cfg.Lock > 0 {
		for _, set := range []string{b.set, b.metaSet} {
			if err := cfg.Meta.SetPolicy(ctx, set, meta.Policy{Lock: cfg.Lock}); err != nil {
				return nil, fmt.Errorf("arkstore: locking %s: %w", set, err)
			}
		}
	}
	if err := b.load(ctx); err != nil {
		return nil, err
	}
	return &store.Store{Backend: b}, nil
}

type obj struct {
	addr chunk.Hash // the chunk that holds it; zero for an empty object
	size int64
}

type pend struct {
	name store.Hash
	obj  obj
	data []byte
}

type backend struct {
	cfg          Config
	set, metaSet string

	mu        sync.Mutex
	index     map[store.Hash]obj
	chain     store.Chain
	pending   []pend
	pendBytes int
	workspace string
	keys      []byte

	cl   *client.Cluster
	clAt time.Time
}

func (b *backend) Describe() string { return "ARK, set " + b.set }
func (b *backend) Local() string    { return "" }
func (b *backend) Close() error     { return nil }

func (b *backend) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), callLimit)
}

// cluster is a client for the nodes, remade when it is a little old.
func (b *backend) cluster(ctx context.Context) (*client.Cluster, error) {
	if b.cl != nil && time.Since(b.clAt) < clusterTTL {
		return b.cl, nil
	}
	cl, err := b.cfg.Cluster(ctx)
	if err != nil {
		return nil, err
	}
	b.cl, b.clAt = cl, time.Now()
	return cl, nil
}

// ---- reading the catalog

type loaded struct {
	objs  map[store.Hash]obj
	lines map[int64][]byte
	keys  []byte
	ws    string
}

func (b *backend) load(ctx context.Context) error {
	cl, err := b.cluster(ctx)
	if err != nil {
		return err
	}
	rec, err := b.cfg.Meta.Backups(ctx, b.set)
	if err != nil {
		return err
	}
	l := &loaded{objs: map[store.Hash]obj{}, lines: map[int64][]byte{}}
	if err := readManifests(ctx, cl, rec, l, false); err != nil {
		return err
	}
	mt, err := b.cfg.Meta.Backups(ctx, b.metaSet)
	if err != nil {
		return err
	}
	if err := readManifests(ctx, cl, mt, l, true); err != nil {
		return err
	}
	lines := make([][]byte, 0, len(l.lines))
	for seq := int64(1); seq <= int64(len(l.lines)); seq++ {
		line, ok := l.lines[seq]
		if !ok {
			return fmt.Errorf("arkstore: the timeline has records up to %d but not %d: it is not whole", slices.Max(keys(l.lines)), seq)
		}
		lines = append(lines, line)
	}
	if err := b.chain.Load(lines); err != nil {
		return fmt.Errorf("arkstore: the timeline in %s: %w", b.set, err)
	}
	b.index, b.keys, b.workspace = l.objs, l.keys, l.ws
	return nil
}

func keys[K comparable, V any](m map[K]V) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// readManifests reads each backup's manifest, a few at a time, into l.
func readManifests(ctx context.Context, cl *client.Cluster, bs []meta.Backup, l *loaded, metaSet bool) error {
	type got struct {
		m   manifest.Manifest
		err error
	}
	results := make([]got, len(bs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i, bk := range bs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			m, err := client.Open(ctx, cl, bk.ID)
			results[i] = got{m, err}
		}()
	}
	wg.Wait()
	var mu sync.Mutex // what the lines' readers fill in
	var lwg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	fail := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}
	for i, r := range results {
		if r.err != nil {
			return fmt.Errorf("arkstore: the manifest of backup %s: %w", bs[i].ID, r.err)
		}
		for _, e := range r.m.Entries {
			switch {
			case strings.HasPrefix(e.Path, "o/") && !metaSet:
				name, err := store.ParseHash(strings.TrimPrefix(e.Path, "o/"))
				if err != nil {
					return fmt.Errorf("arkstore: an object entry %q: %w", e.Path, err)
				}
				o := obj{size: e.Size}
				if len(e.Chunks) == 1 {
					o.addr = e.Chunks[0]
				}
				mu.Lock()
				if have, ok := l.objs[name]; ok && have != o {
					mu.Unlock()
					return fmt.Errorf("arkstore: object %s is listed twice, differently", name)
				}
				l.objs[name] = o
				mu.Unlock()
			case strings.HasPrefix(e.Path, "r/") && !metaSet && len(e.Chunks) == 1:
				seq, err := strconv.ParseInt(strings.TrimPrefix(e.Path, "r/"), 10, 64)
				if err != nil || seq < 1 {
					return fmt.Errorf("arkstore: a record entry %q", e.Path)
				}
				lwg.Add(1)
				go func() {
					defer lwg.Done()
					data, err := cl.Get(ctx, e.Chunks[0])
					if err != nil {
						fail(fmt.Errorf("arkstore: record %d: %w", seq, err))
						return
					}
					mu.Lock()
					defer mu.Unlock()
					if old, ok := l.lines[seq]; ok && string(old) != string(data) {
						fail(fmt.Errorf("arkstore: the timeline forked: two different records %d", seq))
						return
					}
					l.lines[seq] = data
				}()
			case e.Path == "keys" && metaSet && len(e.Chunks) == 1:
				data, err := cl.Get(ctx, e.Chunks[0])
				if err != nil {
					return fmt.Errorf("arkstore: the keys: %w", err)
				}
				if l.keys != nil && string(l.keys) != string(data) {
					return errors.New("arkstore: two different sets of keys")
				}
				l.keys = data
			case e.Path == "workspace" && metaSet && len(e.Chunks) == 1:
				data, err := cl.Get(ctx, e.Chunks[0])
				if err != nil {
					return fmt.Errorf("arkstore: the workspace: %w", err)
				}
				if l.ws != "" && l.ws != string(data) {
					return errors.New("arkstore: the store is bound to two workspaces")
				}
				l.ws = string(data)
			}
		}
	}
	lwg.Wait()
	return firstErr
}

// ---- objects

func (b *backend) Has(h store.Hash) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.index[h]
	return ok
}

func (b *backend) Size(h store.Hash) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.index[h]
	if !ok {
		return 0, fmt.Errorf("object %s: %w", h, fs.ErrNotExist)
	}
	return o.size, nil
}

// Put sends the object to the cluster, where it is held until a record names it. It
// is one chunk: at most chunk.Max bytes.
func (b *backend) Put(name store.Hash, data []byte) error {
	if len(data) > chunk.Max {
		return fmt.Errorf("arkstore: object %s is %d bytes, over the %d a chunk holds", name, len(data), chunk.Max)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.index[name]; ok {
		return nil
	}
	o := obj{size: int64(len(data))}
	if len(data) > 0 {
		o.addr = chunk.Sum(data)
		ctx, cancel := b.ctx()
		defer cancel()
		cl, err := b.cluster(ctx)
		if err != nil {
			return err
		}
		if err := cl.Put(ctx, o.addr, data); err != nil {
			return fmt.Errorf("arkstore: object %s: %w", name, err)
		}
	}
	b.pending = append(b.pending, pend{name: name, obj: o, data: slices.Clone(data)})
	b.pendBytes += len(data)
	b.index[name] = o
	if b.pendBytes >= flushBytes || len(b.pending) >= flushObjects {
		// Committed on their own, which frees the memory they are held in: they stay
		// listed if it fails, to be committed with the next record.
		fctx, fcancel := b.ctx()
		defer fcancel()
		if err := b.commit(fctx, b.pending, nil, 0); err != nil {
			return err
		}
		b.pending, b.pendBytes = nil, 0
	}
	return nil
}

func (b *backend) Get(name store.Hash) ([]byte, error) {
	b.mu.Lock()
	o, ok := b.index[name]
	b.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("object %s: %w", name, fs.ErrNotExist)
	}
	if o.size == 0 {
		return []byte{}, nil
	}
	ctx, cancel := b.ctx()
	defer cancel()
	b.mu.Lock()
	cl, err := b.cluster(ctx)
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	data, err := cl.Get(ctx, o.addr)
	if err != nil {
		return nil, fmt.Errorf("arkstore: object %s: %w", name, err)
	}
	if int64(len(data)) != o.size {
		return nil, fmt.Errorf("arkstore: object %s is %d bytes, the catalog says %d", name, len(data), o.size)
	}
	return data, nil
}

// ---- the timeline

func (b *backend) Records() []store.Record {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.chain.Records()
}

func (b *backend) Head() store.Hash {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.chain.Head()
}

// Append commits the record, and with it every object put since the last: one
// backup in the set, or several if there are very many objects. The record is the
// last thing committed, never ahead of its data.
func (b *backend) Append(e store.Record) (store.Record, store.Hash, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, h := range []store.Hash{e.Before, e.After, e.Input} {
		if !h.IsZero() {
			if _, ok := b.index[h]; !ok {
				return e, store.Hash{}, fmt.Errorf("record refers to %s, which is not stored", h)
			}
		}
	}
	e, line, h, err := b.chain.Next(e)
	if err != nil {
		return e, store.Hash{}, err
	}
	ctx, cancel := b.ctx()
	defer cancel()
	// Another writer that appended in between would fork the timeline: look before
	// committing (not a lock: the cluster has none to give, so one writer at a time).
	bs, err := b.cfg.Meta.Backups(ctx, b.set)
	if err != nil {
		return e, store.Hash{}, err
	}
	for _, bk := range bs {
		if bk.Files >= int(e.Seq) {
			return e, store.Hash{}, fmt.Errorf("arkstore: record %d is already in the catalog: another writer is appending to this store", e.Seq)
		}
	}
	if err := b.commit(ctx, b.pending, line, e.Seq); err != nil {
		return e, store.Hash{}, err
	}
	b.pending, b.pendBytes = nil, 0
	b.chain.Add(e, h)
	return e, h, nil
}

// commit puts the objects' manifests, and the record's line if there is one, in the
// catalog. A commit the cluster's collection overlapped is refused and made again
// from the data held here.
func (b *backend) commit(ctx context.Context, objs []pend, line []byte, seq int64) error {
	if len(objs) == 0 && line == nil {
		return nil
	}
	parts := [][]pend{}
	for len(objs) > perManifest {
		parts, objs = append(parts, objs[:perManifest]), objs[perManifest:]
	}
	parts = append(parts, objs)
	for i, part := range parts {
		last := i == len(parts)-1
		var entries []manifest.Entry
		var data = map[chunk.Hash][]byte{}
		var total int64
		for _, p := range part {
			en := manifest.Entry{Path: "o/" + p.name.String(), Kind: manifest.File, Mode: 0o400, Size: p.obj.size}
			if p.obj.size > 0 {
				en.Chunks = []chunk.Hash{p.obj.addr}
				data[p.obj.addr] = p.data
			}
			entries = append(entries, en)
			total += p.obj.size
		}
		files := 0
		if last && line != nil {
			lh := chunk.Sum(line)
			entries = append(entries, manifest.Entry{Path: fmt.Sprintf("r/%012d", seq), Kind: manifest.File, Mode: 0o400, Size: int64(len(line)), Chunks: []chunk.Hash{lh}})
			data[lh] = line
			files = int(seq)
		}
		if err := b.record(ctx, b.set, entries, data, files, total); err != nil {
			return err
		}
	}
	return nil
}

// record stores a manifest of entries and commits it in set. It starts again, with
// the data re-sent, if a sweep of the cluster's collection overlapped it.
func (b *backend) record(ctx context.Context, set string, entries []manifest.Entry, data map[chunk.Hash][]byte, files int, total int64) error {
	// The directory entries the manifest needs for its paths.
	entries = withDirs(entries)
	raw, err := manifest.Encode(manifest.Manifest{Entries: entries})
	if err != nil {
		return err
	}
	id := chunk.Sum(raw)
	for attempt := 0; attempt < 5; attempt++ {
		cl, err := b.cluster(ctx)
		if err != nil {
			return err
		}
		var se meta.Began
		wait := 100 * time.Millisecond
		for {
			if se, err = b.cfg.Meta.Begin(ctx); !errors.Is(err, meta.ErrSweeping) {
				break
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
			wait = min(2*wait, 2*time.Second)
		}
		if err != nil {
			return err
		}
		// Sent again inside the session, if the cluster no longer has it: a sweep
		// since the object was first put may have taken it, and only what is put
		// after Begin is safe from the sweep this commit might overlap.
		for h, d := range data {
			if have, err := cl.Has(ctx, h); err == nil && have {
				continue
			}
			if err := cl.Put(ctx, h, d); err != nil {
				return fmt.Errorf("arkstore: %w", err)
			}
		}
		if err := cl.Put(ctx, id, raw); err != nil {
			return fmt.Errorf("arkstore: the manifest: %w", err)
		}
		err = b.cfg.Meta.RecordBackup(ctx, meta.Backup{Set: set, ID: id, Files: files, Bytes: total}, se.Session)
		if !errors.Is(err, meta.ErrSwept) {
			if err != nil {
				return fmt.Errorf("arkstore: stored as %s but not recorded in the catalog: %w", id, err)
			}
			return nil
		}
	}
	return errors.New("arkstore: the cluster's collection kept overlapping the commit")
}

// withDirs adds the directories the entries' paths are in, which a manifest lists too.
func withDirs(entries []manifest.Entry) []manifest.Entry {
	have := map[string]bool{}
	for _, e := range entries {
		have[e.Path] = true
	}
	out := slices.Clone(entries)
	for _, e := range entries {
		for d := parentOf(e.Path); d != ""; d = parentOf(d) {
			if !have[d] {
				have[d] = true
				out = append(out, manifest.Entry{Path: d, Kind: manifest.Dir, Mode: 0o500})
			}
		}
	}
	return out
}

func parentOf(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	return p[:i]
}

// ---- keys, workspace, stat cache

func (b *backend) Keys() ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.keys), nil
}

// SetKeys makes the store encrypted. Only an empty store can be, and only once.
func (b *backend) SetKeys(k []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.chain.Len() > 0 || len(b.index) > 0 {
		return errors.New("only an empty store can be encrypted: this one has records or objects")
	}
	if b.keys != nil {
		return errors.New("the store is already encrypted")
	}
	if err := b.putMeta("keys", k); err != nil {
		return err
	}
	b.keys = slices.Clone(k)
	return nil
}

// Bind ties the store to one workspace on first use, and refuses any other after.
func (b *backend) Bind(workspace string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.workspace != "" {
		if b.workspace != workspace {
			return fmt.Errorf("the store %s records %s, not %s", b.set, b.workspace, workspace)
		}
		return nil
	}
	if err := b.putMeta("workspace", []byte(workspace)); err != nil {
		return err
	}
	b.workspace = workspace
	return nil
}

func (b *backend) Workspace() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.workspace
}

func (b *backend) putMeta(path string, data []byte) error {
	ctx, cancel := b.ctx()
	defer cancel()
	entries := []manifest.Entry{{Path: path, Kind: manifest.File, Mode: 0o400, Size: int64(len(data)), Chunks: []chunk.Hash{chunk.Sum(data)}}}
	return b.record(ctx, b.metaSet, entries, map[chunk.Hash][]byte{chunk.Sum(data): data}, 0, int64(len(data)))
}

func indexKey(key string) error {
	if len(key) == 0 || len(key) > 64 || strings.Trim(key, "0123456789abcdef") != "" {
		return fmt.Errorf("index key %q: want up to 64 lowercase hex characters", key)
	}
	return nil
}

// Index is the stat cache, kept on this machine.
func (b *backend) Index(key string) ([]byte, error) {
	if err := indexKey(key); err != nil {
		return nil, err
	}
	d, err := os.ReadFile(filepath.Join(b.cfg.Dir, "index", key+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return d, err
}

func (b *backend) SetIndex(key string, d []byte) error {
	if err := indexKey(key); err != nil {
		return err
	}
	dir := filepath.Join(b.cfg.Dir, "index")
	tmp, err := os.CreateTemp(dir, key+"-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(d)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, key+".json"))
}

// ---- verify

// Verify reads every object back from the cluster (which checks each copy against
// its hash) and checks every record's objects are in the catalog. The chain was
// checked when the store was opened.
func (b *backend) Verify() (store.Report, error) {
	b.mu.Lock()
	recs := b.chain.Records()
	head := b.chain.Head()
	names := make([]store.Hash, 0, len(b.index))
	for n := range b.index {
		names = append(names, n)
	}
	b.mu.Unlock()
	rep := store.Report{Objects: len(names), Records: len(recs), Head: head}
	problem := func(format string, a ...any) {
		if len(rep.Problems) < 50 {
			rep.Problems = append(rep.Problems, fmt.Sprintf(format, a...))
		}
	}
	for _, r := range recs {
		for _, h := range []store.Hash{r.Before, r.After, r.Input} {
			if !h.IsZero() && !b.Has(h) {
				problem("record %d refers to %s, which is not in the catalog", r.Seq, h)
			}
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, n := range names {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := b.Get(n); err != nil {
				mu.Lock()
				problem("object %s: %v", n, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	slices.Sort(rep.Problems)
	return rep, nil
}
