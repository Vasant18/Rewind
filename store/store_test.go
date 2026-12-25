package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func random(seed uint64, n int) []byte {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)})
	r.Read(b)
	return b
}

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// flat stores files as one directory and returns its tree.
func flat(t *testing.T, s *Store, files map[string][]byte) Hash {
	t.Helper()
	var es []Entry
	for name, data := range files {
		chunks, size, err := s.PutFile(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		es = append(es, Entry{Name: name, Kind: File, Mode: 0o644, Size: size, Chunks: chunks})
	}
	h, err := s.PutTree(es)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func mustVerify(t *testing.T, dir string) Report {
	t.Helper()
	r, err := Verify(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !r.OK() {
		t.Fatalf("store does not verify: %q", r.Problems)
	}
	return r
}

func TestObjectsRoundTripOnceAndReadOnly(t *testing.T) {
	s := open(t, t.TempDir())
	h1, err := s.Put([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := s.Put([]byte("hello"))
	if h1 != h2 || h1 != Sum([]byte("hello")) {
		t.Fatal("same bytes, different names")
	}
	if b, err := s.Get(h1); err != nil || string(b) != "hello" {
		t.Fatalf("got %q, %v", b, err)
	}
	info, err := os.Stat(objectPath(s.Dir(), h1))
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("object mode %v, %v", info.Mode(), err)
	}
	if tmp, _ := os.ReadDir(filepath.Join(s.Dir(), tmpDir)); len(tmp) != 0 {
		t.Fatalf("temp files left: %d", len(tmp))
	}
}

func TestGetRefusesADamagedObject(t *testing.T) {
	s := open(t, t.TempDir())
	h, _ := s.Put([]byte("hello"))
	p := objectPath(s.Dir(), h)
	os.Chmod(p, 0o644)
	os.WriteFile(p, []byte("hellO"), 0o644)
	var ce *CorruptError
	if _, err := s.Get(h); !errors.As(err, &ce) || ce.Hash != h {
		t.Fatalf("got %v", err)
	}
}

func TestAFileRoundTripsThroughChunks(t *testing.T) {
	s := open(t, t.TempDir())
	for _, n := range []int{0, 1, MinChunk, MaxChunk + 1, 3 << 20} {
		data := random(uint64(n), n)
		chunks, size, err := s.PutFile(bytes.NewReader(data))
		if err != nil || size != int64(n) {
			t.Fatalf("%d bytes: size %d, %v", n, size, err)
		}
		var out bytes.Buffer
		if _, err := s.Copy(&out, chunks); err != nil || !bytes.Equal(out.Bytes(), data) {
			t.Fatalf("%d bytes did not round-trip: %v", n, err)
		}
	}
}

func TestChunksStayWithinBoundsAndNearTheAverage(t *testing.T) {
	data := random(1, 16<<20)
	var sizes []int
	Split(bytes.NewReader(data), func(c []byte) error { sizes = append(sizes, len(c)); return nil })
	total := 0
	for i, n := range sizes {
		total += n
		if n > MaxChunk || (n < MinChunk && i != len(sizes)-1) {
			t.Fatalf("chunk %d is %d bytes", i, n)
		}
	}
	if total != len(data) {
		t.Fatalf("chunks hold %d of %d bytes", total, len(data))
	}
	if avg := total / len(sizes); avg < 40<<10 || avg > 110<<10 {
		t.Fatalf("average chunk %d bytes", avg)
	}
}

func TestAnInsertAtTheStartChangesOnlyTheFirstChunk(t *testing.T) {
	data := random(2, 4<<20)
	before := map[Hash]bool{}
	Split(bytes.NewReader(data), func(c []byte) error { before[Sum(c)] = true; return nil })
	var after, shared int
	edited := append([]byte("ten bytes!"), data...)
	Split(bytes.NewReader(edited), func(c []byte) error {
		after++
		if before[Sum(c)] {
			shared++
		}
		return nil
	})
	if shared < after-1 {
		t.Fatalf("only %d of %d chunks survived a 10-byte insert", shared, after)
	}
}

// The gear table fixes every boundary; if it changed, nothing stored
// before would dedupe against anything stored after.
func TestBoundariesNeverChange(t *testing.T) {
	var sizes []int
	Split(bytes.NewReader(random(3, 1<<20)), func(c []byte) error { sizes = append(sizes, len(c)); return nil })
	want := []int{68303, 70205, 95833, 30060, 110795, 78700, 65879, 79431, 81338, 42293, 31466, 89986, 75746, 69503, 59038}
	if !slices.Equal(sizes, want) {
		t.Fatalf("boundaries moved: %v", sizes)
	}
}

func TestTreesRefuseNamesThatCouldEscape(t *testing.T) {
	file := func(name string) Entry { return Entry{Name: name, Kind: File, Mode: 0o644} }
	tree := Sum([]byte("x"))
	bad := map[string][]Entry{
		"empty name":      {file("")},
		"dot":             {file(".")},
		"dot dot":         {file("..")},
		"slash":           {file("a/b")},
		"NUL":             {file("a\x00b")},
		"not UTF-8":       {file("a\xffb")},
		"repeated":        {file("a"), file("a")},
		"setuid":          {{Name: "a", Kind: File, Mode: 0o4755}},
		"dir without":     {{Name: "a", Kind: Dir, Mode: 0o755}},
		"file with tree":  {{Name: "a", Kind: File, Mode: 0o644, Tree: tree}},
		"size, no chunks": {{Name: "a", Kind: File, Mode: 0o644, Size: 3}},
		"empty link":      {{Name: "a", Kind: Link, Mode: 0o777}},
		"unknown kind":    {{Name: "a", Kind: "fifo"}},
	}
	for what, es := range bad {
		if _, err := EncodeTree(es); err == nil {
			t.Errorf("%s: encoded", what)
		}
	}
	// A forged tree on disk is refused on the way in too.
	forged := append(append([]byte{}, treeHeader...), `[{"name":"../x","kind":"file","mode":420}]`...)
	if _, err := DecodeTree(forged); err == nil {
		t.Fatal("decoded a tree naming ../x")
	}
	unsorted := append(append([]byte{}, treeHeader...), `[{"name":"b","kind":"file","mode":420},{"name":"a","kind":"file","mode":420}]`...)
	if _, err := DecodeTree(unsorted); err == nil {
		t.Fatal("decoded an unsorted tree")
	}
}

func TestTreesRoundTripAndWalkInOrder(t *testing.T) {
	s := open(t, t.TempDir())
	sub := flat(t, s, map[string][]byte{"z.go": []byte("package z"), "a.go": nil})
	root, err := s.PutTree([]Entry{
		{Name: "src", Kind: Dir, Mode: 0o755, Tree: sub},
		{Name: "README", Kind: File, Mode: 0o644, Size: 2, Chunks: []Hash{mustPut(t, s, "hi")}},
		{Name: "latest", Kind: Link, Mode: 0o777, Target: "src/z.go"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	s.Walk(root, func(p string, e Entry) error { got = append(got, p+":"+string(e.Kind)); return nil })
	want := "README:file latest:link src:dir src/a.go:file src/z.go:file"
	if strings.Join(got, " ") != want {
		t.Fatalf("walk: %v", got)
	}
}

func mustPut(t *testing.T, s *Store, data string) Hash {
	h, err := s.Put([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestTheTimelineChainsAndSurvivesReopening(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	a := flat(t, s, map[string][]byte{"f": []byte("1")})
	b := flat(t, s, map[string][]byte{"f": []byte("2")})
	in := mustPut(t, s, `{"path":"f"}`)
	var hashes []Hash
	for _, r := range []Record{
		{Kind: Snapshot, After: a},
		{Kind: Step, CallKey: "run1/tu_1", Tool: "write_file", Input: in, Before: a, After: b, Changed: &Counts{Modified: 1}},
		{Kind: Restore, Before: b, After: a, Note: "back to 1"},
	} {
		got, h, err := s.Append(r)
		if err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, h)
		if got.Seq != int64(len(hashes)) {
			t.Fatalf("seq %d", got.Seq)
		}
	}
	head := s.Head()
	s.Close()

	s = open(t, dir)
	rs := s.Records()
	if len(rs) != 3 || s.Head() != head || head != hashes[2] {
		t.Fatalf("%d records, head %s", len(rs), s.Head())
	}
	if !rs[0].Prev.IsZero() || rs[1].Prev != hashes[0] || rs[2].Prev != hashes[1] {
		t.Fatal("chain not linked")
	}
	if rs[1].CallKey != "run1/tu_1" || rs[1].Input != in || *rs[1].Changed != (Counts{Modified: 1}) {
		t.Fatalf("step: %+v", rs[1])
	}
	if r := mustVerify(t, dir); r.Records != 3 || r.Head != head {
		t.Fatalf("verify: %+v", r)
	}
}

func TestAppendRefusesRecordsAheadOfTheirData(t *testing.T) {
	s := open(t, t.TempDir())
	a := flat(t, s, map[string][]byte{"f": []byte("1")})
	for what, r := range map[string]Record{
		"missing after":    {Kind: Snapshot, After: Sum([]byte("never stored"))},
		"missing before":   {Kind: Step, Before: Sum([]byte("never stored")), After: a},
		"missing input":    {Kind: Step, Before: a, After: a, Input: Sum([]byte("never stored"))},
		"step, no before":  {Kind: Step, After: a},
		"snapshot, before": {Kind: Snapshot, Before: a, After: a},
		"no after":         {Kind: Snapshot},
		"unknown kind":     {Kind: "oops", After: a},
		"undoes nothing":   {Kind: Undo, Before: a, After: a},
		"undoes itself":    {Kind: Undoing, Before: a, After: a, Undoes: 1},
		"undoes a later":   {Kind: Undo, Before: a, After: a, Undoes: 5},
		"a drift undoes":   {Kind: Drift, Before: a, After: a, Undoes: 1},
		"a drift's undo":   {Kind: Drift, Before: a, After: a, Undo: &Compensation{Tool: "t", Input: []byte(`{}`)}},
	} {
		if _, _, err := s.Append(r); err == nil {
			t.Errorf("%s: appended", what)
		}
	}
	if len(s.Records()) != 0 {
		t.Fatal("a refused record was kept")
	}
}

func TestOnlyAStepCanBeUndone(t *testing.T) {
	dir, lines := threeRecords(t)
	s := open(t, dir)
	a := s.Records()[0].After
	if _, _, err := s.Append(Record{Kind: Undo, Before: a, After: a, Undoes: 1}); err == nil || !strings.Contains(err.Error(), "only a step can be undone") {
		t.Fatalf("an undo of a snapshot: %v", err)
	}
	s.Close()
	// Written by hand, with the chain intact, it is still found.
	prev, _, _ := bytes.Cut(lines[2], []byte(" "))
	body := fmt.Appendf(nil, `{"seq":4,"prev":%q,"time":"2026-12-17T00:00:00Z","kind":"undo","before":%q,"after":%q,"undoes":1}`, prev, a, a)
	f, err := os.OpenFile(filepath.Join(dir, timelineFile), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "%s %s\n", Sum(body), body)
	f.Close()
	if r, _ := Verify(dir); r.OK() || !strings.Contains(strings.Join(r.Problems, ";"), "record 4 undoes record 1, which is a snapshot") {
		t.Fatalf("verify: %+v", r)
	}
}

func TestOnlyOneProcessHoldsAStore(t *testing.T) {
	dir := t.TempDir()
	open(t, dir)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second open: %v", err)
	}
}

func threeRecords(t *testing.T) (dir string, lines [][]byte) {
	dir = t.TempDir()
	s := open(t, dir)
	a := flat(t, s, map[string][]byte{"f": []byte("1")})
	for i := 0; i < 3; i++ {
		if _, _, err := s.Append(Record{Kind: Snapshot, After: a}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	b, _ := os.ReadFile(filepath.Join(dir, timelineFile))
	return dir, bytes.SplitAfter(b, []byte("\n"))[:3]
}

func TestATornLastLineIsCutOnOpen(t *testing.T) {
	for what, tail := range map[string]string{
		"no newline":         "3b1f half a reco",
		"bad hash, newline":  strings.Repeat("0", 64) + ` {"seq":4}` + "\n",
		"cut inside the hex": "9a",
	} {
		dir, lines := threeRecords(t)
		p := filepath.Join(dir, timelineFile)
		os.WriteFile(p, append(bytes.Join(lines, nil), tail...), 0o600)
		if r := mustVerify(t, dir); len(r.Notes) == 0 {
			t.Errorf("%s: verify said nothing about the torn line", what)
		}
		s := open(t, dir)
		if n := len(s.Records()); n != 3 {
			t.Fatalf("%s: %d records", what, n)
		}
		if b, _ := os.ReadFile(p); !bytes.Equal(b, bytes.Join(lines, nil)) {
			t.Fatalf("%s: the torn line was not cut", what)
		}
		s.Close()
	}
}

func TestADamagedOrEditedTimelineIsRefused(t *testing.T) {
	dir, lines := threeRecords(t)
	p := filepath.Join(dir, timelineFile)

	damaged := bytes.Clone(lines[1])
	damaged[70] ^= 1
	os.WriteFile(p, bytes.Join([][]byte{lines[0], damaged, lines[2]}, nil), 0o600)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "line 2 is damaged") {
		t.Fatalf("damaged: %v", err)
	}

	// An edit with a fresh hash passes the line's own check, but the next
	// line no longer points at it.
	e, _, _ := parseLine(lines[1])
	e.Note = "nothing to see"
	body, _ := json.Marshal(e)
	edited := []byte(Sum(body).String() + " " + string(body) + "\n")
	os.WriteFile(p, bytes.Join([][]byte{lines[0], edited, lines[2]}, nil), 0o600)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "line 3 breaks the chain") {
		t.Fatalf("edited: %v", err)
	}
	r, _ := Verify(dir)
	if r.OK() {
		t.Fatal("verify passed an edited timeline")
	}

	// Dropping a line from the middle breaks it too.
	os.WriteFile(p, bytes.Join([][]byte{lines[0], lines[2]}, nil), 0o600)
	if _, err := Open(dir); err == nil {
		t.Fatal("opened a timeline with a line removed")
	}
}

func TestVerifyFindsDamagedMissingAndStrayObjects(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	data := random(4, 300<<10)
	root := flat(t, s, map[string][]byte{"big": data, "small": []byte("x")})
	s.Append(Record{Kind: Snapshot, After: root})
	es, _ := s.GetTree(root)
	s.Close()
	mustVerify(t, dir)

	var big Entry
	for _, e := range es {
		if e.Name == "big" {
			big = e
		}
	}
	damaged, missing := objectPath(dir, big.Chunks[0]), objectPath(dir, big.Chunks[1])
	os.Chmod(damaged, 0o644)
	os.WriteFile(damaged, []byte("ransomed"), 0o644)
	os.Remove(missing)
	os.WriteFile(filepath.Join(dir, objectsDir, "zz"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, tmpDir, "obj-1"), nil, 0o644)

	r, err := Verify(dir)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(r.Problems, "\n")
	for _, want := range []string{big.Chunks[0].String()[2:] + ": object", "is missing", "does not belong"} {
		if !strings.Contains(all, want) {
			t.Errorf("no problem mentions %q:\n%s", want, all)
		}
	}
	if notes := strings.Join(r.Notes, "\n"); !strings.Contains(notes, "temp files") || !strings.Contains(notes, "writable") {
		t.Errorf("notes: %q", r.Notes)
	}
}

func TestVerifyChecksFileSizesAgainstChunks(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	c := mustPut(t, s, "four")
	root, _ := s.PutTree([]Entry{{Name: "f", Kind: File, Mode: 0o644, Size: 5, Chunks: []Hash{c}}})
	s.Append(Record{Kind: Snapshot, After: root})
	s.Close()
	if r, _ := Verify(dir); r.OK() {
		t.Fatal("a file whose size does not match its chunks verified")
	}
}

var errCrash = errors.New("crash")

// A run of writes like a recorded step: two files, a tree, a record, twice.
func record(s *Store, round int) error {
	var es []Entry
	for i, data := range [][]byte{random(uint64(10+round), 400<<10), []byte("small")} {
		chunks, size, err := s.PutFile(bytes.NewReader(data))
		if err != nil {
			return err
		}
		es = append(es, Entry{Name: string(rune('a' + i)), Kind: File, Mode: 0o644, Size: size, Chunks: chunks})
	}
	root, err := s.PutTree(es)
	if err != nil {
		return err
	}
	_, _, err = s.Append(Record{Kind: Snapshot, After: root})
	return err
}

func TestACrashAtAnyWriteLeavesAStoreThatVerifies(t *testing.T) {
	calls := 0
	failpoint = func(string) error { calls++; return nil }
	dir := t.TempDir()
	s := open(t, dir)
	for round := range 2 {
		if err := record(s, round); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	failpoint = nil
	t.Cleanup(func() { failpoint = nil })

	for k := 1; k <= calls; k++ {
		dir := t.TempDir()
		s := open(t, dir)
		n, at := 0, ""
		failpoint = func(op string) error {
			if n++; n == k {
				at = op
				return errCrash
			}
			return nil
		}
		var err error
		done := 0
		for ; done < 2; done++ {
			if err = record(s, done); err != nil {
				break
			}
		}
		failpoint = nil
		if !errors.Is(err, errCrash) {
			t.Fatalf("write %d: no crash: %v", k, err)
		}
		s.Close()

		s = open(t, dir)
		// A record fully written but not yet synced may or may not survive.
		if kept := len(s.Records()); kept != done && (at != "timeline.sync" || kept != done+1) {
			t.Fatalf("write %d (%s): %d records survived %d finished rounds", k, at, kept, done)
		}
		s.Close()
		mustVerify(t, dir)
		// The store still works after the crash.
		s = open(t, dir)
		if err := record(s, 2); err != nil {
			t.Fatalf("write %d (%s): after the crash: %v", k, at, err)
		}
		s.Close()
		mustVerify(t, dir)
	}
	t.Logf("crashed at each of %d writes", calls)
}

// A chain makes the same lines a timeline file does, and loads them back: the
// parts a backend that keeps the lines elsewhere is built from.
func TestAChainMakesAndChecksTheLines(t *testing.T) {
	var c Chain
	var lines [][]byte
	for i := 0; i < 4; i++ {
		e, line, h, err := c.Next(Record{Kind: Snapshot, After: Sum([]byte{byte(i)})})
		if err != nil {
			t.Fatal(err)
		}
		if e.Seq != int64(i+1) {
			t.Fatalf("seq %d", e.Seq)
		}
		c.Add(e, h)
		lines = append(lines, line)
	}
	if c.Len() != 4 || c.Head().IsZero() || len(c.Records()) != 4 {
		t.Fatalf("%d records, head %v", c.Len(), c.Head())
	}
	var back Chain
	if err := back.Load(lines); err != nil || back.Head() != c.Head() {
		t.Fatalf("%v", err)
	}
	if err := back.Load(lines); err == nil {
		t.Error("loaded into a chain that is not empty")
	}
	// A line out of its place, a line left out, a changed line.
	for name, bad := range map[string][][]byte{
		"a line left out":    {lines[0], lines[2], lines[3]},
		"lines out of order": {lines[1], lines[0], lines[2]},
		"a changed line":     {lines[0], append([]byte("0"), lines[1][1:]...)},
	} {
		var x Chain
		if err := x.Load(bad); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	if _, _, err := ParseLine([]byte("not a line\n")); err == nil {
		t.Error("parsed garbage")
	}
}

func TestTornSeesADamagedLastLineAndChangesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := s.PutTree(nil)
	for range 3 {
		if _, _, err := s.Append(Record{Kind: Snapshot, After: tree}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	if torn, err := Torn(dir); err != nil || torn {
		t.Fatalf("an intact timeline: torn %v, %v", torn, err)
	}
	path := filepath.Join(dir, "timeline")
	whole, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSuffix(string(whole), "\n"), "\n")

	// The last line half written: torn, and left as it is.
	half := strings.Join(lines[:2], "\n") + "\n" + lines[2][:len(lines[2])/2] + "\n"
	os.WriteFile(path, []byte(half), 0o600)
	if torn, err := Torn(dir); err != nil || !torn {
		t.Fatalf("a half-written last line: torn %v, %v", torn, err)
	}
	if now, _ := os.ReadFile(path); string(now) != half {
		t.Fatal("Torn changed the file")
	}

	// A damaged line that is not the last cannot be a crash: an error.
	broken := strings.Replace(lines[0], `"kind":"snapshot"`, `"kind":"restore"`, 1) + "\n" + strings.Join(lines[1:], "\n") + "\n"
	os.WriteFile(path, []byte(broken), 0o600)
	if _, err := Torn(dir); err == nil {
		t.Fatal("an edited first record was not reported")
	}

	// No store: an error, and none made.
	if _, err := Torn(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Fatal("no timeline, no error")
	}
}
