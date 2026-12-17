package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// An encrypted store keeps a random data key, sealed with HPKE to each of
// its recipients' public keys. The KEM is X-Wing: ML-KEM-768 and X25519
// together, so the data key stays safe as long as either does, against a
// quantum computer later as much as a classical one now. Only the sealed
// copies are kept.
//
// From the data key come four keys. Objects are named by HMAC-SHA256 of
// their content, not its plain SHA-256: a plain hash would let anyone
// holding the store test whether it holds a file they can guess. They are
// sealed with AES-256-GCM, the name bound in, and a nonce drawn from the
// name: the same content always seals the same way, so it dedupes, and a
// nonce never meets two different plaintexts. Records keep in the clear
// only what the chain and the checks for missing objects need; the rest is
// sealed. The stat cache is sealed too.

const keysVersion = 1

var (
	kem  = hpke.MLKEM768X25519()
	kdf  = hpke.HKDFSHA256()
	aead = hpke.AES256GCM()
)

// ErrLocked means an encrypted store was used before Unlock.
var ErrLocked = errors.New("the store is encrypted: unlock it with a private key that can open it")

type keyFile struct {
	Version    int          `json:"version"`
	KEM        uint16       `json:"kem"`
	KDF        uint16       `json:"kdf"`
	AEAD       uint16       `json:"aead"`
	Recipients []sealedCopy `json:"recipients"`
}

type sealedCopy struct {
	ID     string `json:"id"`     // which public key, so a private key finds its copy
	Sealed []byte `json:"sealed"` // HPKE: the encapsulated key, then the sealed data key
}

func keyInfo(id string) []byte { return []byte("rewind data key v1 " + id) }

// KeyID names a public key: the first bytes of its SHA-256.
func KeyID(pk hpke.PublicKey) string {
	sum := sha256.Sum256(pk.Bytes())
	return hex.EncodeToString(sum[:8])
}

// NewKey makes a key pair to encrypt stores to.
func NewKey() (hpke.PrivateKey, error) { return kem.GenerateKey() }

const (
	privatePrefix = "REWIND-SECRET-KEY-1-"
	publicPrefix  = "rewind-pub-1-"
)

// EncodePrivateKey and EncodePublicKey turn keys into text for files and
// flags.
func EncodePrivateKey(k hpke.PrivateKey) (string, error) {
	b, err := k.Bytes()
	if err != nil {
		return "", err
	}
	return privatePrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func EncodePublicKey(k hpke.PublicKey) string {
	return publicPrefix + base64.RawURLEncoding.EncodeToString(k.Bytes())
}

// DecodePrivateKey and DecodePublicKey read them back.
func DecodePrivateKey(s string) (hpke.PrivateKey, error) {
	b, err := decodeKey(s, privatePrefix)
	if err != nil {
		return nil, err
	}
	return kem.NewPrivateKey(b)
}

func DecodePublicKey(s string) (hpke.PublicKey, error) {
	b, err := decodeKey(s, publicPrefix)
	if err != nil {
		return nil, err
	}
	return kem.NewPublicKey(b)
}

func decodeKey(s, prefix string) ([]byte, error) {
	body, ok := strings.CutPrefix(strings.TrimSpace(s), prefix)
	if !ok {
		return nil, fmt.Errorf("not a rewind key: want it to start %q", prefix)
	}
	return base64.RawURLEncoding.DecodeString(body)
}

// Encrypted reports whether the store's contents are sealed.
func (s *Store) Encrypted() bool {
	b, err := s.Keys()
	return err == nil && len(b) > 0
}

// locked refuses to work on an encrypted store not yet unlocked.
func (s *Store) locked() error {
	if s.seal == nil && s.Encrypted() {
		return ErrLocked
	}
	return nil
}

// Encrypt makes a new, empty store encrypted, its data key sealed to each
// recipient. Any one of their private keys can then unlock it.
func (s *Store) Encrypt(recipients ...hpke.PublicKey) error {
	if len(recipients) == 0 {
		return errors.New("encrypt to at least one public key")
	}
	dataKey := make([]byte, 32)
	rand.Read(dataKey)
	kf := keyFile{Version: keysVersion, KEM: kem.ID(), KDF: kdf.ID(), AEAD: aead.ID()}
	for _, pk := range recipients {
		if pk.KEM().ID() != kem.ID() {
			return errors.New("a recipient key is not an X-Wing (ML-KEM-768 + X25519) key")
		}
		id := KeyID(pk)
		sealed, err := hpke.Seal(pk, kdf, aead, keyInfo(id), dataKey)
		if err != nil {
			return err
		}
		kf.Recipients = append(kf.Recipients, sealedCopy{ID: id, Sealed: sealed})
	}
	b, err := json.Marshal(kf)
	if err != nil {
		return err
	}
	if err := s.SetKeys(b); err != nil {
		return err
	}
	return s.install(dataKey)
}

// Unlock opens an encrypted store with a private key it was encrypted to.
func (s *Store) Unlock(k hpke.PrivateKey) error {
	b, err := s.Keys()
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return errors.New("the store is not encrypted")
	}
	var kf keyFile
	if err := json.Unmarshal(b, &kf); err != nil {
		return fmt.Errorf("the store's keys: %w", err)
	}
	if kf.Version != keysVersion || kf.KEM != kem.ID() || kf.KDF != kdf.ID() || kf.AEAD != aead.ID() {
		return fmt.Errorf("the store's keys are of a kind this rewind does not know: version %d, suite %d/%d/%d", kf.Version, kf.KEM, kf.KDF, kf.AEAD)
	}
	id := KeyID(k.PublicKey())
	for _, c := range kf.Recipients {
		if c.ID != id {
			continue
		}
		dataKey, err := hpke.Open(k, kdf, aead, keyInfo(id), c.Sealed)
		if err != nil {
			return fmt.Errorf("the store's data key would not open with this key: %w", err)
		}
		return s.install(dataKey)
	}
	return fmt.Errorf("the store was not encrypted to key %s", id)
}

func (s *Store) install(dataKey []byte) error {
	sl, err := newSealer(dataKey)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.seal, s.opened = sl, nil
	s.mu.Unlock()
	return nil
}

type sealer struct {
	nameKey, nonceKey []byte
	obj, rec, idx     cipher.AEAD
}

func newSealer(dataKey []byte) (*sealer, error) {
	derive := func(purpose string) ([]byte, error) {
		return hkdf.Key(sha256.New, dataKey, nil, "rewind "+purpose, 32)
	}
	aes256 := func(purpose string) (cipher.AEAD, error) {
		k, err := derive(purpose)
		if err != nil {
			return nil, err
		}
		b, err := aes.NewCipher(k)
		if err != nil {
			return nil, err
		}
		return cipher.NewGCM(b)
	}
	var s sealer
	var err error
	if s.nameKey, err = derive("object names"); err != nil {
		return nil, err
	}
	if s.nonceKey, err = derive("object nonces"); err != nil {
		return nil, err
	}
	if s.obj, err = aes256("objects"); err != nil {
		return nil, err
	}
	if s.rec, err = aes256("records"); err != nil {
		return nil, err
	}
	if s.idx, err = aes256("stat cache"); err != nil {
		return nil, err
	}
	return &s, nil
}

func mac(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func (s *sealer) name(data []byte) Hash { return Hash(mac(s.nameKey, data)) }

func (s *sealer) object(name Hash, data []byte) []byte {
	nonce := mac(s.nonceKey, name[:])[:s.obj.NonceSize()]
	return s.obj.Seal(nil, nonce, data, name[:])
}

// open unseals an object and checks it is the one its name says.
func (s *sealer) open(name Hash, raw []byte) ([]byte, error) {
	nonce := mac(s.nonceKey, name[:])[:s.obj.NonceSize()]
	data, err := s.obj.Open(nil, nonce, raw, name[:])
	if err != nil || s.name(data) != name {
		return nil, &CorruptError{name}
	}
	return data, nil
}

// sealRandom seals with a random nonce, kept in front: for records and the
// stat cache, which are not named by their content.
func sealRandom(a cipher.AEAD, data, ad []byte) []byte {
	nonce := make([]byte, a.NonceSize(), a.NonceSize()+len(data)+a.Overhead())
	rand.Read(nonce)
	return a.Seal(nonce, nonce, data, ad)
}

func openRandom(a cipher.AEAD, raw, ad []byte) ([]byte, error) {
	if len(raw) < a.NonceSize() {
		return nil, errors.New("too short to be sealed")
	}
	return a.Open(nil, raw[:a.NonceSize()], raw[a.NonceSize():], ad)
}

// private is what a sealed record keeps out of the clear.
type private struct {
	CallKey      string        `json:"call_key,omitempty"`
	Tool         string        `json:"tool,omitempty"`
	Error        string        `json:"error,omitempty"`
	Changed      *Counts       `json:"changed,omitempty"`
	Exclude      []string      `json:"exclude,omitempty"`
	Skipped      []string      `json:"skipped,omitempty"`
	Alarms       []Alarm       `json:"alarms,omitempty"`
	Irreversible bool          `json:"irreversible,omitempty"`
	Undo         *Compensation `json:"undo,omitempty"`
	Note         string        `json:"note,omitempty"`
}

// recordAD binds a record's sealed part to the fields kept in the clear,
// so it cannot be moved onto another record.
func recordAD(e Record) []byte {
	ad := fmt.Appendf(nil, "rewind record|%s|%s|%x|%x|%x", e.Kind, e.Time.UTC().Format(time.RFC3339Nano), e.Before, e.After, e.Input)
	if e.Undoes != 0 {
		ad = fmt.Appendf(ad, "|undoes %d", e.Undoes)
	}
	return ad
}

// sealRecord moves a record's private fields into its sealed part.
func (s *sealer) sealRecord(e Record) (Record, error) {
	p := private{e.CallKey, e.Tool, e.Error, e.Changed, e.Exclude, e.Skipped, e.Alarms, e.Irreversible, e.Undo, e.Note}
	b, err := json.Marshal(p)
	if err != nil {
		return e, err
	}
	env := Record{Seq: e.Seq, Prev: e.Prev, Time: e.Time, Kind: e.Kind, Input: e.Input, Before: e.Before, After: e.After, Undoes: e.Undoes}
	env.Sealed = sealRandom(s.rec, b, recordAD(env))
	return env, nil
}

// openRecord puts a record's private fields back.
func (s *sealer) openRecord(env Record) (Record, error) {
	if env.Sealed == nil {
		return env, nil
	}
	b, err := openRandom(s.rec, env.Sealed, recordAD(env))
	if err != nil {
		return env, fmt.Errorf("record %d: its sealed part does not open: %w", env.Seq, err)
	}
	var p private
	if err := json.Unmarshal(b, &p); err != nil {
		return env, err
	}
	e := env
	e.CallKey, e.Tool, e.Error, e.Changed = p.CallKey, p.Tool, p.Error, p.Changed
	e.Exclude, e.Skipped, e.Alarms, e.Irreversible, e.Undo, e.Note = p.Exclude, p.Skipped, p.Alarms, p.Irreversible, p.Undo, p.Note
	e.Sealed = nil
	return e, nil
}

// Append adds a record. In an encrypted store its private fields are
// sealed first, so the backend, and anyone who can read the store, sees
// only the fields the chain needs.
func (s *Store) Append(e Record) (Record, Hash, error) {
	if s.seal == nil {
		if err := s.locked(); err != nil {
			return e, Hash{}, err
		}
		return s.Backend.Append(e)
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC().Round(0)
	}
	// The backend sees only the envelope, without the undo.
	if e.Undo != nil && e.Kind != Step {
		return e, Hash{}, fmt.Errorf("only a step has an undo, not a %s record", e.Kind)
	}
	env, err := s.seal.sealRecord(e)
	if err != nil {
		return e, Hash{}, err
	}
	out, h, err := s.Backend.Append(env)
	if err != nil {
		return e, h, err
	}
	full, err := s.seal.openRecord(out)
	return full, h, err
}

// Records returns the whole timeline, oldest first, sealed parts opened.
// Locked, an encrypted store's records come back with only their clear
// fields.
func (s *Store) Records() []Record {
	rs := s.Backend.Records()
	if s.seal == nil {
		return rs
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.opened) < len(rs) {
		r, err := s.seal.openRecord(rs[len(s.opened)])
		if err != nil {
			r.Note = "the sealed part of this record does not open: " + err.Error()
		}
		s.opened = append(s.opened, r)
	}
	return append([]Record(nil), s.opened[:len(rs)]...)
}

// Index reads a stat cache, unsealing it. One that does not open is no
// cache at all: it costs a full read, never a missed change.
func (s *Store) Index(key string) ([]byte, error) {
	b, err := s.Backend.Index(key)
	if err != nil || b == nil || s.seal == nil {
		return b, err
	}
	if b, err = openRandom(s.seal.idx, b, []byte("rewind stat cache "+key)); err != nil {
		return nil, nil
	}
	return b, nil
}

// SetIndex saves a stat cache, sealed in an encrypted store.
func (s *Store) SetIndex(key string, b []byte) error {
	if s.seal != nil {
		b = sealRandom(s.seal.idx, b, []byte("rewind stat cache "+key))
	} else if err := s.locked(); err != nil {
		return err
	}
	return s.Backend.SetIndex(key, b)
}

// Verify checks the store. The backend checks the chain and that every
// object a record names is there; an encrypted store, unlocked, then has
// every record's sealed part and every object it reaches opened and
// checked against its name.
func (s *Store) Verify() (Report, error) {
	r, err := s.Backend.Verify()
	if err != nil {
		return r, err
	}
	if s.seal == nil {
		return r, nil // the backend has said what a check without the key can
	}
	r.Notes = slices.DeleteFunc(r.Notes, func(n string) bool { return strings.HasPrefix(n, "encrypted:") })
	seen, sizes := map[Hash]bool{}, map[Hash]int64{}
	var tree func(h Hash, what string)
	tree = func(h Hash, what string) {
		if seen[h] {
			return
		}
		seen[h] = true
		es, err := s.GetTree(h)
		if err != nil {
			r.problem("%s: tree %s: %v", what, h, err)
			return
		}
		for _, e := range es {
			switch e.Kind {
			case Dir:
				tree(e.Tree, what)
			case File:
				var size int64
				whole := true
				for _, c := range e.Chunks {
					n, ok := sizes[c]
					if !ok {
						b, err := s.Get(c)
						if err != nil {
							r.problem("%s: chunk %s: %v", what, c, err)
							whole = false
							continue
						}
						n = int64(len(b))
						sizes[c] = n
					}
					size += n
				}
				if whole && size != e.Size {
					r.problem("%s: file %q is %d bytes in its tree but its chunks hold %d", what, e.Name, e.Size, size)
				}
			}
		}
	}
	for _, env := range s.Backend.Records() {
		what := fmt.Sprintf("record %d", env.Seq)
		if _, err := s.seal.openRecord(env); err != nil {
			r.problem("%s: %v", what, err)
		}
		for _, h := range []Hash{env.Before, env.After} {
			if !h.IsZero() {
				tree(h, what)
			}
		}
		if !env.Input.IsZero() {
			if _, err := s.Get(env.Input); err != nil {
				r.problem("%s: input: %v", what, err)
			}
		}
	}
	return r, nil
}
