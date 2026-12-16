package store

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// A tree that decodes must be safe to restore, and must encode back to
// the same bytes: a second spelling of one tree would be a second name.
func FuzzDecodeTree(f *testing.F) {
	f.Add([]byte(`[{"name":"a","kind":"file","mode":420,"size":1,"chunks":["` + strings.Repeat("ab", 32) + `"]}]`))
	f.Add([]byte(`[{"name":"d","kind":"dir","mode":493,"tree":"` + strings.Repeat("cd", 32) + `"},{"name":"l","kind":"link","mode":511,"target":"../x"}]`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`[{"name":"..","kind":"file","mode":420}]`))
	f.Fuzz(func(t *testing.T, body []byte) {
		b := append(append([]byte{}, treeHeader...), body...)
		es, err := DecodeTree(b)
		if err != nil {
			return
		}
		for _, e := range es {
			if e.Name == "" || e.Name == "." || e.Name == ".." || strings.ContainsAny(e.Name, "/\x00") || !utf8.ValidString(e.Name) {
				t.Fatalf("accepted the name %q", e.Name)
			}
		}
		again, err := EncodeTree(es)
		if err != nil {
			t.Fatalf("a decoded tree does not encode: %v", err)
		}
		es2, err := DecodeTree(again)
		if err != nil || len(es2) != len(es) {
			t.Fatalf("does not round-trip: %v", err)
		}
		again2, _ := EncodeTree(es2)
		if !bytes.Equal(again, again2) {
			t.Fatal("encoding is not stable")
		}
	})
}

// No input may make the timeline reader panic, and no line it accepts
// may break the chain.
func FuzzReadTimeline(f *testing.F) {
	h := strings.Repeat("0", 64)
	f.Add([]byte(h + ` {"seq":1,"time":"2026-01-01T00:00:00Z","kind":"snapshot","after":"` + strings.Repeat("ab", 32) + `"}` + "\n"))
	f.Add([]byte("garbage\nmore garbage\n"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := readTimeline(bytes.NewReader(b))
		if err != nil {
			return
		}
		var prev Hash
		for i, e := range r.records {
			if e.Seq != int64(i+1) || e.Prev != prev {
				t.Fatalf("record %d breaks the chain but was accepted", i+1)
			}
			if e.check() != nil {
				t.Fatalf("record %d is invalid but was accepted", i+1)
			}
			prev = r.hashes[i]
		}
		if r.good > int64(len(b)) {
			t.Fatal("more intact bytes than were read")
		}
	})
}

// Changing any byte of a valid timeline must be caught: by the reader,
// or as a torn last line, never accepted as a different history.
func FuzzTamperedTimeline(f *testing.F) {
	f.Add(uint16(0), byte(1))
	f.Add(uint16(200), byte(0x20))
	f.Fuzz(func(t *testing.T, at uint16, flip byte) {
		if flip == 0 {
			return
		}
		b := validTimeline(t)
		i := int(at) % len(b)
		b[i] ^= flip
		r, err := readTimeline(bytes.NewReader(b))
		if err != nil {
			return
		}
		orig, _ := readTimeline(bytes.NewReader(validTimeline(t)))
		for k := range r.records {
			if r.hashes[k] != orig.hashes[k] {
				t.Fatalf("byte %d changed record %d and it was accepted", i, k+1)
			}
		}
		if !r.torn && len(r.records) != len(orig.records) {
			t.Fatalf("byte %d dropped records without notice", i)
		}
	})
}

var cachedTimeline []byte

func validTimeline(t *testing.T) []byte {
	if cachedTimeline == nil {
		dir := t.TempDir()
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := s.PutTree(nil)
		for range 3 {
			if _, _, err := s.Append(Record{Kind: Snapshot, After: a, Note: "a note"}); err != nil {
				t.Fatal(err)
			}
		}
		s.Close()
		cachedTimeline, _ = readFile(dir)
	}
	return bytes.Clone(cachedTimeline)
}

func readFile(dir string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, timelineFile)) }
