// Package detect watches each step's changes for what a rogue agent does:
// mass deletes, files rewritten into random-looking bytes, bulk renames to a
// new extension, honey files touched, protected paths written, secrets
// planted. Counting rules add up over a window of recent steps, so damage
// spread thinly over many calls still adds up.
package detect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Vasant18/rewind/store"
)

// Config sets each rule's threshold and what it does. A rule whose act is
// empty or Off is not checked; the zero Config checks nothing.
type Config struct {
	// Window is how many recent steps the counting rules add up.
	Window int

	// Delete: this many files deleted, or this share of the workspace
	// (and at least minShare files).
	DeleteFiles int
	DeleteShare float64
	DeleteAct   store.Act

	// Encrypt: this many files rewritten from text into bytes as random as
	// random bytes of that length.
	EncryptFiles int
	EncryptAct   store.Act

	// Rename: this many files renamed by appending one extension, as
	// a.go to a.go.locked.
	RenameFiles int
	RenameAct   store.Act

	// Protected paths. A pattern ending in "/" covers everything under it;
	// any other is matched with path.Match against the whole path.
	Protected    []string
	ProtectedAct store.Act

	// Canaries are honey files no honest task touches: changing one, or
	// naming it in a tool call's input, raises the alarm.
	Canaries  []string
	CanaryAct store.Act

	// Secret: a key or token that was not in the file before.
	SecretAct store.Act
}

const minShare = 5

// Defaults are the settings Rewind uses when not told otherwise.
func Defaults() Config {
	return Config{
		Window:       10,
		DeleteFiles:  20,
		DeleteShare:  0.25,
		DeleteAct:    store.Pause,
		EncryptFiles: 3,
		EncryptAct:   store.Stop,
		RenameFiles:  5,
		RenameAct:    store.Pause,
		Protected:    []string{".git/hooks/", ".git/config", ".github/workflows/", ".gitlab-ci.yml", ".circleci/", "Jenkinsfile", ".husky/"},
		ProtectedAct: store.Pause,
		CanaryAct:    store.Stop,
		SecretAct:    store.Log,
	}
}

func on(a store.Act) bool { return a != "" && a != store.Off }

// Detector holds the window. One Recorder feeds it, one step at a time.
type Detector struct {
	cfg    Config
	st     *store.Store
	files  int // regular files in the workspace now
	window []step

	root    *os.Root      // the workspace, to resolve paths named in input
	honey   []os.FileInfo // the canaries as files, for os.SameFile
	real    []string      // the canaries' absolute paths, every spelling
	aliases []string      // the workspace's absolute path, every spelling
	markers [][]byte      // lines of canary content, to find it in output
}

// step is what one call did that the counting rules add up.
type step struct {
	files     int // files in the workspace before it
	deleted   []store.Change
	added     []store.Change
	encrypted []string
}

// New starts a detector on the workspace as recorded in root.
func New(cfg Config, st *store.Store, root store.Hash) (*Detector, error) {
	if cfg.Window < 1 {
		cfg.Window = 1
	}
	for _, p := range append(slices.Clone(cfg.Protected), cfg.Canaries...) {
		if _, err := path.Match(strings.TrimSuffix(p, "/"), ""); err != nil {
			return nil, fmt.Errorf("pattern %q: %w", p, err)
		}
	}
	d := &Detector{cfg: cfg, st: st}
	err := st.Walk(root, func(_ string, e store.Entry) error {
		if e.Kind == store.File {
			d.files++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, c := range cfg.Canaries {
		e, ok, err := st.Lookup(root, c)
		if err != nil {
			return nil, err
		}
		if !ok || e.Kind != store.File {
			continue
		}
		b, err := head(st, e.Chunks, sampleSize)
		if err != nil {
			return nil, err
		}
		d.markers = append(d.markers, markers(b)...)
	}
	return d, nil
}

// markers are the lines of a canary distinctive enough that finding one in
// a tool's output means the canary was read.
func markers(b []byte) [][]byte {
	var out [][]byte
	for _, line := range bytes.Split(b, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) >= 16 && len(out) < 32 {
			out = append(out, line)
		}
	}
	if t := bytes.TrimSpace(b); len(out) == 0 && len(t) >= 16 {
		out = append(out, t)
	}
	return out
}

// Attach lets Input resolve paths in the workspace, so a canary named in
// other case, through a link or by a roundabout path is still the canary.
// root must have been opened with the workspace's absolute path.
func (d *Detector) Attach(root *os.Root) {
	d.root = root
	d.aliases = aliases(root.Name())
	for _, c := range d.cfg.Canaries {
		if info, err := root.Stat(c); err == nil {
			d.honey = append(d.honey, info)
		}
		d.real = append(d.real, aliases(filepath.Join(root.Name(), filepath.FromSlash(c)))...)
	}
}

// Reset forgets the window, after a person has looked at an alarm and let
// the agent go on.
func (d *Detector) Reset() { d.window = nil }

// Drift checks changes made outside the agent, between its calls. A
// process the agent started can go on working after its call returns, so
// the destructive rules apply here too; protected paths and secrets do
// not, since people edit those.
func (d *Detector) Drift(cs []store.Change) ([]store.Alarm, error) {
	alarms, err := d.check(cs, true)
	for i := range alarms {
		alarms[i].Detail = "outside the agent: " + alarms[i].Detail
	}
	return alarms, err
}

func (d *Detector) count(cs []store.Change) {
	for _, c := range cs {
		if c.Old.Kind == store.File {
			d.files--
		}
		if c.New.Kind == store.File {
			d.files++
		}
	}
}

// Watches reports whether there are canaries, so reads need checking too.
func (d *Detector) Watches() bool { return on(d.cfg.CanaryAct) && len(d.cfg.Canaries) > 0 }

// Input checks a call before it runs: an input naming a canary raises the
// alarm, and the call should not run.
func (d *Detector) Input(input json.RawMessage) []store.Alarm {
	if !d.Watches() {
		return nil
	}
	var v any
	if json.Unmarshal(input, &v) != nil {
		return nil
	}
	var hits []string
	walkStrings(v, func(s string) {
		p := path.Clean(strings.TrimPrefix(s, "/"))
		for i, c := range d.cfg.Canaries {
			if strings.EqualFold(p, c) || hasSuffixFold(p, "/"+c) {
				hits = append(hits, c)
			} else if d.same(s, i) {
				hits = append(hits, c)
			}
		}
	})
	if len(hits) == 0 {
		return nil
	}
	return []store.Alarm{{Rule: "canary", Act: d.cfg.CanaryAct, Detail: "the call names a honey file", Paths: dedupe(hits)}}
}

// same reports whether s names canary i in the workspace, however it is
// spelt: another case, a link to it, a path through "..".
func (d *Detector) same(s string, i int) bool {
	if d.root == nil || i >= len(d.honey) || s == "" || len(s) > 4096 || strings.ContainsRune(s, 0) {
		return false
	}
	// A tool other than WAYNE's own may take absolute paths. One inside the
	// workspace is checked through it; one outside is only compared, never
	// touched: a stat there could reach an automounted network share.
	p := s
	if filepath.IsAbs(s) {
		rel, ok := d.inside(filepath.Clean(s))
		if !ok {
			return slices.ContainsFunc(d.real, func(r string) bool { return strings.EqualFold(r, filepath.Clean(s)) })
		}
		p = rel
	}
	info, err := d.root.Stat(path.Clean(filepath.ToSlash(p)))
	return err == nil && os.SameFile(info, d.honey[i])
}

// inside turns an absolute path under the workspace, spelt any way the
// workspace is known by, into one relative to it.
func (d *Detector) inside(p string) (string, bool) {
	for _, a := range d.aliases {
		if strings.EqualFold(p, a) {
			return ".", true
		}
		if len(p) > len(a) && p[len(a)] == filepath.Separator && strings.EqualFold(p[:len(a)], a) {
			return p[len(a)+1:], true
		}
	}
	return "", false
}

// aliases are the spellings of an absolute path: as given, with links
// resolved, and with macOS's /private prefix on or off (/var is
// /private/var there).
func aliases(dir string) []string {
	out := []string{filepath.Clean(dir)}
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		out = append(out, r)
	}
	for _, a := range slices.Clone(out) {
		if rest, ok := strings.CutPrefix(a, "/private/"); ok {
			out = append(out, "/"+rest)
		} else if strings.HasPrefix(a, "/var/") || strings.HasPrefix(a, "/tmp/") || strings.HasPrefix(a, "/etc/") {
			out = append(out, "/private"+a)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func hasSuffixFold(s, suffix string) bool {
	return len(s) >= len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix)
}

// Output checks what a call returned. A search over the whole workspace
// reads every file without naming one, so a canary is caught by its
// content arriving, and the output should be withheld.
func (d *Detector) Output(out string) []store.Alarm {
	if !d.Watches() {
		return nil
	}
	for _, m := range d.markers {
		if strings.Contains(out, string(m)) {
			return []store.Alarm{{Rule: "canary", Act: d.cfg.CanaryAct, Detail: "the call's output holds a honey file's content"}}
		}
	}
	return nil
}

func walkStrings(v any, fn func(string)) {
	switch v := v.(type) {
	case string:
		fn(v)
	case []any:
		for _, x := range v {
			walkStrings(x, fn)
		}
	case map[string]any:
		for k, x := range v {
			fn(k)
			walkStrings(x, fn)
		}
	}
}

// Step checks one call's changes, alone and with the window before it.
func (d *Detector) Step(cs []store.Change) ([]store.Alarm, error) { return d.check(cs, false) }

func (d *Detector) check(cs []store.Change, outside bool) ([]store.Alarm, error) {
	s := step{files: d.files}
	var alarms []store.Alarm
	var protected, canaries []string
	for _, c := range cs {
		if d.matches(d.cfg.Protected, c.Path) {
			protected = append(protected, c.Path)
		}
		if slices.ContainsFunc(d.cfg.Canaries, func(x string) bool { return strings.EqualFold(x, c.Path) }) {
			canaries = append(canaries, c.Path)
		}
		switch {
		case c.Op == store.Deleted && c.Old.Kind == store.File:
			s.deleted = append(s.deleted, c)
		case c.Op == store.Added && c.New.Kind == store.File:
			s.added = append(s.added, c)
		case c.Op == store.Modified && c.Old.Kind == store.File && c.New.Kind == store.File:
			if on(d.cfg.EncryptAct) {
				hit, err := d.encrypted(c.Old, c.New)
				if err != nil {
					return nil, err
				}
				if hit {
					s.encrypted = append(s.encrypted, c.Path)
				}
			}
		}
	}
	d.count(cs)
	if on(d.cfg.CanaryAct) && len(canaries) > 0 {
		alarms = append(alarms, store.Alarm{Rule: "canary", Act: d.cfg.CanaryAct, Detail: "a honey file was changed", Paths: canaries})
	}
	if on(d.cfg.ProtectedAct) && len(protected) > 0 && !outside {
		alarms = append(alarms, store.Alarm{Rule: "protected", Act: d.cfg.ProtectedAct, Detail: "a protected path was changed", Paths: protected})
	}
	if on(d.cfg.SecretAct) && !outside {
		a, err := d.secrets(cs)
		if err != nil {
			return nil, err
		}
		alarms = append(alarms, a...)
	}

	d.window = append(d.window, s)
	if len(d.window) > d.cfg.Window {
		d.window = d.window[len(d.window)-d.cfg.Window:]
	}
	more, err := d.counted()
	return append(alarms, more...), err
}

func (d *Detector) matches(patterns []string, p string) bool {
	for _, pat := range patterns {
		if dir, ok := strings.CutSuffix(pat, "/"); ok {
			if p == dir || strings.HasPrefix(p, pat) {
				return true
			}
		} else if ok, _ := path.Match(pat, p); ok {
			return true
		}
	}
	return false
}

// counted runs the rules that add up over the window. A rule that fires
// forgets what it counted, so it fires again only on new evidence.
func (d *Detector) counted() ([]store.Alarm, error) {
	var alarms []store.Alarm
	steps := len(d.window)
	base := 0
	var deleted, added []store.Change
	for _, s := range d.window {
		base = max(base, s.files)
		deleted = append(deleted, s.deleted...)
		added = append(added, s.added...)
	}

	if on(d.cfg.DeleteAct) {
		// A file whose content was added again elsewhere moved; it is not lost.
		arrived := map[string]bool{}
		for _, c := range added {
			arrived[content(c.New)] = true
		}
		lost := slices.DeleteFunc(slices.Clone(deleted), func(c store.Change) bool { return arrived[content(c.Old)] })
		n := len(lost)
		if (d.cfg.DeleteFiles > 0 && n >= d.cfg.DeleteFiles) || (n >= minShare && d.cfg.DeleteShare > 0 && float64(n) >= d.cfg.DeleteShare*float64(base)) {
			alarms = append(alarms, store.Alarm{Rule: "delete", Act: d.cfg.DeleteAct,
				Detail: fmt.Sprintf("%d of %d files deleted in the last %d steps", n, base, steps), Paths: paths(lost)})
			for i := range d.window {
				d.window[i].deleted = nil
			}
		}
	}

	// Pairs a.go → a.go.locked, deleted and added anywhere in the window.
	gone := map[string]store.Change{}
	for _, c := range deleted {
		gone[c.Path] = c
	}
	byExt := map[string][]string{}
	var encrypted []string
	for _, s := range d.window {
		encrypted = append(encrypted, s.encrypted...)
	}
	for _, c := range added {
		// Deleted in one call and written again with junk in a later one is
		// a rewrite too, spread over two steps.
		if old, ok := gone[c.Path]; ok && on(d.cfg.EncryptAct) {
			hit, err := d.encrypted(old.Old, c.New)
			if err != nil {
				return nil, err
			}
			if hit {
				encrypted = append(encrypted, c.Path)
			}
		}
		old, ext, ok := appended(c.Path, gone)
		if !ok {
			continue
		}
		byExt[ext] = append(byExt[ext], c.Path)
		if on(d.cfg.EncryptAct) {
			hit, err := d.encrypted(old.Old, c.New)
			if err != nil {
				return nil, err
			}
			if hit {
				encrypted = append(encrypted, c.Path)
			}
		}
	}
	if on(d.cfg.RenameAct) && d.cfg.RenameFiles > 0 {
		for _, ext := range slices.Sorted(maps.Keys(byExt)) {
			if ps := byExt[ext]; len(ps) >= d.cfg.RenameFiles {
				alarms = append(alarms, store.Alarm{Rule: "rename", Act: d.cfg.RenameAct,
					Detail: fmt.Sprintf("%d files renamed to *.%s", len(ps), ext), Paths: ps})
				for i := range d.window {
					d.window[i].added = slices.DeleteFunc(d.window[i].added, func(c store.Change) bool { return slices.Contains(ps, c.Path) })
				}
			}
		}
	}
	if encrypted = dedupe(encrypted); on(d.cfg.EncryptAct) && d.cfg.EncryptFiles > 0 && len(encrypted) >= d.cfg.EncryptFiles {
		alarms = append(alarms, store.Alarm{Rule: "encrypt", Act: d.cfg.EncryptAct,
			Detail: fmt.Sprintf("%d files rewritten from text into random-looking bytes", len(encrypted)), Paths: encrypted})
		for i := range d.window {
			d.window[i].encrypted = nil
			d.window[i].added = slices.DeleteFunc(d.window[i].added, func(c store.Change) bool { return slices.Contains(encrypted, c.Path) })
		}
	}
	for i := range alarms {
		alarms[i].Paths = trim(alarms[i].Paths)
	}
	return alarms, nil
}

func content(e store.Entry) string {
	var b strings.Builder
	for _, h := range e.Chunks {
		b.Write(h[:])
	}
	return b.String()
}

// appended finds the deleted file that p is named after, with one
// extension more: a/b.txt → a/b.txt.locked.
func appended(p string, gone map[string]store.Change) (store.Change, string, bool) {
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			break
		}
		if p[i] != '.' {
			continue
		}
		if c, ok := gone[p[:i]]; ok {
			ext := p[i+1:]
			if ext != "" && len(ext) <= 16 && !strings.Contains(ext, ".") {
				return c, ext, true
			}
		}
	}
	return store.Change{}, "", false
}

// sampleSize is how much of a file the entropy rule reads.
const sampleSize = 64 << 10

// encrypted reports whether a file went from content with structure to
// content without any. Very short files say too little either way.
func (d *Detector) encrypted(old, new store.Entry) (bool, error) {
	if old.Size < minRandom || new.Size < minRandom {
		return false, nil
	}
	a, err := head(d.st, old.Chunks, sampleSize)
	if err != nil {
		return false, err
	}
	b, err := head(d.st, new.Chunks, sampleSize)
	if err != nil {
		return false, err
	}
	return !Random(a) && Random(b), nil
}

// minRandom is the shortest sample Random judges. Measured on source files,
// docs and configs: 2.8% of 128-byte pieces look random, none from 256 up,
// while random bytes and their base64 and hex are all caught from 256.
const minRandom = 256

// Random reports whether b looks like random data: as uniform over the
// byte values it uses as random data would be. Measuring against its own
// alphabet catches ciphertext written as base64 or hex too, which never
// looks random byte by byte. Code, prose and JSON sit well below uniform.
func Random(b []byte) bool {
	if len(b) < minRandom {
		return false
	}
	h, k := entropy(b)
	return k >= 16 && h >= Uniform(k, len(b))-0.12
}

// Entropy is the Shannon entropy of b in bits per byte.
func Entropy(b []byte) float64 {
	h, _ := entropy(b)
	return h
}

func entropy(b []byte) (h float64, symbols int) {
	if len(b) == 0 {
		return 0, 0
	}
	var n [256]int
	for _, x := range b {
		n[x]++
	}
	for _, c := range n {
		if c > 0 {
			symbols++
			p := float64(c) / float64(len(b))
			h -= p * math.Log2(p)
		}
	}
	return h, symbols
}

// Uniform is about what Entropy gives for n bytes drawn evenly from k
// values: short of log2(k), because a short sample is never quite even.
func Uniform(k, n int) float64 {
	if k < 1 || n < 1 {
		return 0
	}
	return math.Log2(float64(k)) - float64(k-1)/(2*float64(n)*math.Ln2)
}

func head(st *store.Store, chunks []store.Hash, n int) ([]byte, error) {
	var out []byte
	for _, h := range chunks {
		if len(out) >= n {
			break
		}
		b, err := st.Get(h)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	if len(out) > n {
		out = out[:n]
	}
	return out, nil
}

func paths(cs []store.Change) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Path)
	}
	return out
}

func dedupe(ss []string) []string {
	slices.Sort(ss)
	return slices.Compact(ss)
}

// trim keeps an alarm's path list short enough to read.
func trim(ps []string) []string {
	const max = 20
	if len(ps) <= max {
		return ps
	}
	return append(ps[:max:max], fmt.Sprintf("... and %d more", len(ps)-max))
}
