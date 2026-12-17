package store

import (
	"bytes"
	"crypto/hpke"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newKey(t *testing.T) hpke.PrivateKey {
	t.Helper()
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func encrypted(t *testing.T, dir string, recipients ...hpke.PrivateKey) *Store {
	t.Helper()
	s := open(t, dir)
	var pubs []hpke.PublicKey
	for _, k := range recipients {
		pubs = append(pubs, k.PublicKey())
	}
	if err := s.Encrypt(pubs...); err != nil {
		t.Fatal(err)
	}
	return s
}

// everything reads every file under dir, for searching.
func everything(t *testing.T, dir string) []byte {
	var all []byte
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			all = append(all, b...)
		}
		return nil
	})
	return all
}

func TestKeysRoundTripAsText(t *testing.T) {
	k := newKey(t)
	priv, err := EncodePrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	pub := EncodePublicKey(k.PublicKey())
	k2, err := DecodePrivateKey(priv)
	if err != nil || KeyID(k2.PublicKey()) != KeyID(k.PublicKey()) {
		t.Fatalf("private key round trip: %v", err)
	}
	p2, err := DecodePublicKey(pub)
	if err != nil || KeyID(p2) != KeyID(k.PublicKey()) {
		t.Fatalf("public key round trip: %v", err)
	}
	if _, err := DecodePublicKey(priv); err == nil {
		t.Fatal("a private key read as a public one")
	}
}

func TestAnEncryptedStoreKeepsNothingReadable(t *testing.T) {
	dir := t.TempDir()
	s := encrypted(t, dir, newKey(t))
	secret := []byte("the quarterly numbers nobody may see")
	chunks, size, err := s.PutFile(bytes.NewReader(secret))
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.PutTree([]Entry{{Name: "board-minutes.md", Kind: File, Mode: 0o644, Size: size, Chunks: chunks}})
	if err != nil {
		t.Fatal(err)
	}
	in, _ := s.Put([]byte(`{"path":"board-minutes.md"}`))
	rec, _, err := s.Append(Record{Kind: Step, Tool: "write_file", CallKey: "run_secret/t1", Input: in, Before: root, After: root,
		Note: "a note about the merger", Alarms: []Alarm{{Rule: "secret", Act: Log, Detail: "a key", Paths: []string{"board-minutes.md"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Tool != "write_file" || rec.Seq != 1 {
		t.Fatalf("append gave back %+v", rec)
	}
	if err := s.SetIndex("abcd", []byte(`{"board-minutes.md":{}}`)); err != nil {
		t.Fatal(err)
	}
	all := everything(t, dir)
	for _, w := range []string{"quarterly numbers", "board-minutes", "write_file", "run_secret", "merger", "path"} {
		if bytes.Contains(all, []byte(w)) {
			t.Errorf("%q is readable on disk", w)
		}
	}
	// Named by a keyed hash, not the content's SHA-256.
	if chunks[0] == Sum(secret) {
		t.Fatal("the object is named by its plain hash")
	}
	got, err := s.Get(chunks[0])
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("got %q, %v", got, err)
	}
	if rs := s.Records(); rs[0].Tool != "write_file" || rs[0].Alarms[0].Paths[0] != "board-minutes.md" {
		t.Fatalf("records %+v", rs)
	}
	if b, _ := s.Index("abcd"); string(b) != `{"board-minutes.md":{}}` {
		t.Fatalf("index %q", b)
	}
}

// Without the key nobody can tell whether a store holds a file they
// guess; with it, the same content still stores once.
func TestNamesDependOnTheKey(t *testing.T) {
	data := []byte("a file someone might guess")
	a := encrypted(t, t.TempDir(), newKey(t))
	b := encrypted(t, t.TempDir(), newKey(t))
	ha, _ := a.Put(data)
	hb, _ := b.Put(data)
	if ha == hb {
		t.Fatal("two keys gave the same name")
	}
	again, _ := a.Put(data)
	if again != ha {
		t.Fatal("the same content under one key was named twice")
	}
}

func TestTamperingIsCaught(t *testing.T) {
	dir := t.TempDir()
	s := encrypted(t, dir, newKey(t))
	h1, _ := s.Put([]byte("first object"))
	h2, _ := s.Put([]byte("second object"))
	p1, p2 := objectPath(dir, h1), objectPath(dir, h2)

	// An object moved under another's name does not open.
	b1, _ := os.ReadFile(p1)
	os.Chmod(p2, 0o644)
	os.WriteFile(p2, b1, 0o644)
	var ce *CorruptError
	if _, err := s.Get(h2); !errors.As(err, &ce) {
		t.Fatalf("a swapped object opened: %v", err)
	}
	// A changed byte does not open either.
	b1[len(b1)-1] ^= 1
	os.Chmod(p1, 0o644)
	os.WriteFile(p1, b1, 0o644)
	if _, err := s.Get(h1); !errors.As(err, &ce) {
		t.Fatalf("a changed object opened: %v", err)
	}

	// A record's sealed part is bound to the record it was sealed for.
	root, _ := s.PutTree(nil)
	other, _ := s.PutTree([]Entry{{Name: "x", Kind: File, Mode: 0o644}})
	env, err := s.seal.sealRecord(Record{Kind: Step, Before: root, After: root, Tool: "a"})
	if err != nil {
		t.Fatal(err)
	}
	env.After = other
	if _, err := s.seal.openRecord(env); err == nil {
		t.Fatal("a sealed part opened on another record")
	}
}

func TestALockedStoreOnlyReadsItsEnvelope(t *testing.T) {
	dir := t.TempDir()
	k := newKey(t)
	s := encrypted(t, dir, k)
	root, _ := s.PutTree(nil)
	s.Append(Record{Kind: Snapshot, After: root, Note: "kept private"})
	s.Close()

	s = open(t, dir)
	if !s.Encrypted() {
		t.Fatal("not seen as encrypted")
	}
	if _, err := s.Put([]byte("x")); !errors.Is(err, ErrLocked) {
		t.Fatalf("put on a locked store: %v", err)
	}
	if _, err := s.Get(root); !errors.Is(err, ErrLocked) {
		t.Fatalf("get on a locked store: %v", err)
	}
	if rs := s.Records(); len(rs) != 1 || rs[0].Note != "" || rs[0].Sealed == nil {
		t.Fatalf("a locked store showed %+v", rs)
	}
	// Verify works without the key, as far as it can.
	r := mustVerify(t, dir)
	if r.Records != 1 {
		t.Fatalf("verify %+v", r)
	}
	if err := s.Unlock(newKey(t)); err == nil || !strings.Contains(err.Error(), "not encrypted to key") {
		t.Fatalf("unlocked with a stranger's key: %v", err)
	}
	if err := s.Unlock(k); err != nil {
		t.Fatal(err)
	}
	if rs := s.Records(); rs[0].Note != "kept private" {
		t.Fatalf("after unlock %+v", rs)
	}
	if r, err := s.Verify(); err != nil || !r.OK() {
		t.Fatalf("verify with the key: %+v %v", r, err)
	}
}

func TestAnyRecipientCanUnlock(t *testing.T) {
	dir := t.TempDir()
	mine, recovery := newKey(t), newKey(t)
	s := encrypted(t, dir, mine, recovery)
	h, _ := s.Put([]byte("shared"))
	s.Close()
	for _, k := range []hpke.PrivateKey{mine, recovery} {
		s := open(t, dir)
		if err := s.Unlock(k); err != nil {
			t.Fatal(err)
		}
		if b, err := s.Get(h); err != nil || string(b) != "shared" {
			t.Fatalf("got %q, %v", b, err)
		}
		s.Close()
	}
}

func TestOnlyAnEmptyStoreCanBeEncrypted(t *testing.T) {
	s := open(t, t.TempDir())
	s.Put([]byte("plaintext already"))
	if err := s.Encrypt(newKey(t).PublicKey()); err == nil {
		t.Fatal("encrypted a store holding plaintext")
	}
	e := encrypted(t, t.TempDir(), newKey(t))
	if err := e.Encrypt(newKey(t).PublicKey()); err == nil {
		t.Fatal("encrypted a store twice")
	}
}

func TestVerifyWithTheKeyOpensEverything(t *testing.T) {
	dir := t.TempDir()
	s := encrypted(t, dir, newKey(t))
	chunks, size, _ := s.PutFile(bytes.NewReader([]byte("content")))
	root, _ := s.PutTree([]Entry{{Name: "f", Kind: File, Mode: 0o644, Size: size, Chunks: chunks}})
	s.Append(Record{Kind: Snapshot, After: root})
	if r, err := s.Verify(); err != nil || !r.OK() {
		t.Fatalf("%+v %v", r, err)
	}
	p := objectPath(dir, chunks[0])
	b, _ := os.ReadFile(p)
	b[0] ^= 1
	os.Chmod(p, 0o644)
	os.WriteFile(p, b, 0o644)
	// Without the key the damage cannot be seen; with it, it is.
	if r, _ := Verify(dir); !r.OK() {
		t.Fatalf("the static verify claims to have opened it: %v", r.Problems)
	}
	if r, _ := s.Verify(); r.OK() {
		t.Fatal("verify with the key missed a damaged object")
	}
}
