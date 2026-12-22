package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// RecordKind says what a timeline record is about.
type RecordKind string

const (
	// Snapshot is a snapshot taken by hand, outside any agent run.
	Snapshot RecordKind = "snapshot"
	// Step is one tool call that could change the workspace.
	Step RecordKind = "step"
	// Drift is a change made outside the agent between two steps.
	Drift RecordKind = "drift"
	// Restore is the workspace being put back to an earlier state.
	Restore RecordKind = "restore"
	// Resume is a person letting the agent go on after an alarm.
	Resume RecordKind = "resume"
	// Undoing is an undo about to run: written before the call, so a crash
	// during it shows the undo may have run.
	Undoing RecordKind = "undoing"
	// Undo is an undo that ran, and what it did to the workspace.
	Undo RecordKind = "undo"
)

// Compensation is the call that takes back a step's effect outside the
// workspace, such as closing the ticket the step opened.
type Compensation struct {
	Tool  string          `json:"tool"`
	Input json.RawMessage `json:"input"`
}

// Act is what an alarm does to the run.
type Act string

const (
	Off   Act = "off"
	Log   Act = "log"   // recorded, nothing else
	Pause Act = "pause" // changes are refused until a person resumes the run
	Stop  Act = "stop"  // changes are refused and the run is ended
)

// Alarm is a detector rule that fired on a step.
type Alarm struct {
	Rule   string   `json:"rule"`
	Act    Act      `json:"act"`
	Detail string   `json:"detail"`
	Paths  []string `json:"paths,omitempty"`
}

// Record is one line of the timeline.
type Record struct {
	Seq  int64      `json:"seq"`
	Prev Hash       `json:"prev,omitzero"` // hash of the line before; zero on the first
	Time time.Time  `json:"time"`
	Kind RecordKind `json:"kind"`
	// CallKey links a step to WAYNE's journal: runID/toolUseID.
	CallKey string `json:"call_key,omitempty"`
	Tool    string `json:"tool,omitempty"`
	// Input is the call's input, stored as an object: a whole written file
	// would otherwise make the line as big as the file.
	Input  Hash   `json:"input,omitzero"`
	Error  string `json:"error,omitempty"` // the call failed, which need not mean it changed nothing
	Before Hash   `json:"before,omitzero"` // root tree before; not set on Snapshot
	After  Hash   `json:"after"`           // root tree after
	// Changed counts paths between Before and After.
	Changed *Counts `json:"changed,omitempty"`
	// Exclude is the patterns that were left out of both snapshots, and
	// Skipped the paths that could not be recorded (pipes, sockets).
	Exclude []string `json:"exclude,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	// Alarms are the detector rules this step set off.
	Alarms []Alarm `json:"alarms,omitempty"`
	// Irreversible steps did something outside the workspace, such as
	// sending a message, that no restore can take back.
	Irreversible bool `json:"irreversible,omitempty"`
	// Undo, on a step, is the call that takes it back.
	Undo *Compensation `json:"undo,omitempty"`
	// Undoes, on an undo record, is the step it takes back.
	Undoes int64  `json:"undoes,omitempty"`
	Note   string `json:"note,omitempty"`
	// Sealed holds an encrypted store's private fields, sealed.
	Sealed []byte `json:"sealed,omitempty"`
}

func (e Record) check() error {
	switch e.Kind {
	case Snapshot:
		if !e.Before.IsZero() {
			return errors.New("a snapshot record has no before")
		}
	case Step, Drift, Restore, Resume, Undoing, Undo:
		if e.Before.IsZero() {
			return fmt.Errorf("a %s record needs a before", e.Kind)
		}
	default:
		return fmt.Errorf("record kind %q", e.Kind)
	}
	if e.After.IsZero() {
		return errors.New("a record needs an after")
	}
	switch undo := e.Kind == Undoing || e.Kind == Undo; {
	case undo && (e.Undoes < 1 || e.Undoes >= e.Seq):
		return fmt.Errorf("an %s record must name an earlier step", e.Kind)
	case !undo && e.Undoes != 0:
		return fmt.Errorf("a %s record undoes nothing", e.Kind)
	case e.Undo != nil && e.Kind != Step:
		return fmt.Errorf("only a step has an undo, not a %s record", e.Kind)
	}
	return nil
}

// The timeline is one record per line: the SHA-256 of the JSON, a space,
// the JSON. Each record holds the hash of the line before it, so the hash
// is at once the line's checksum, its name, and a link in the chain.
type timeline struct {
	mu      sync.Mutex
	f       *os.File
	records []Record
	hashes  []Hash
	err     error // after a failed write the file is suspect; stop appending
}

func openTimeline(path string) (*timeline, error) {
	_, statErr := os.Stat(path)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if os.IsNotExist(statErr) {
		if err := syncDir(filepath.Dir(path)); err != nil {
			f.Close()
			return nil, err
		}
	}
	r, err := readTimeline(f)
	if err == nil && r.torn {
		err = cutTo(f, r.good)
	}
	if err == nil {
		_, err = f.Seek(r.good, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("timeline: %w", err)
	}
	return &timeline{f: f, records: r.records, hashes: r.hashes}, nil
}

func cutTo(f *os.File, size int64) error {
	if err := f.Truncate(size); err != nil {
		return err
	}
	return f.Sync()
}

type timelineRead struct {
	records []Record
	hashes  []Hash
	good    int64 // bytes of intact records
	torn    bool  // the last line was cut short by a crash
}

// readTimeline reads every record and checks the chain. A bad last line is
// what a crash leaves, and is reported as torn. A bad line anywhere else,
// or a break in the chain, cannot come from a crash.
func readTimeline(r io.Reader) (timelineRead, error) {
	var t timelineRead
	br := bufio.NewReader(r)
	for n := 1; ; n++ {
		line, err := br.ReadBytes('\n')
		if err == io.EOF {
			t.torn = len(line) > 0
			return t, nil
		}
		if err != nil {
			return t, err
		}
		e, h, perr := parseLine(line)
		if perr != nil {
			if _, peek := br.Peek(1); peek == io.EOF {
				t.torn = true
				return t, nil
			}
			return t, fmt.Errorf("line %d is damaged and is not the last line: %w", n, perr)
		}
		var prev Hash
		if len(t.hashes) > 0 {
			prev = t.hashes[len(t.hashes)-1]
		}
		if e.Seq != int64(n) || e.Prev != prev {
			return t, fmt.Errorf("line %d breaks the chain: the timeline was edited", n)
		}
		t.records = append(t.records, e)
		t.hashes = append(t.hashes, h)
		t.good += int64(len(line))
	}
}

func parseLine(line []byte) (Record, Hash, error) {
	var e Record
	line = bytes.TrimSuffix(line, []byte("\n"))
	sum, body, ok := bytes.Cut(line, []byte(" "))
	if !ok {
		return e, Hash{}, errors.New("no hash")
	}
	h, err := ParseHash(string(sum))
	if err != nil {
		return e, h, err
	}
	if Sum(body) != h {
		return e, h, errors.New("hash mismatch")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return e, h, err
	}
	return e, h, e.check()
}

// Append adds e to the timeline and fsyncs it. Seq and Prev are set here,
// and Time if it is zero. Every object e names must already be stored: a
// timeline record is the last thing written, never ahead of its data.
func (s *files) Append(e Record) (Record, Hash, error) {
	for _, h := range []Hash{e.Before, e.After, e.Input} {
		if !h.IsZero() && !s.Has(h) {
			return e, Hash{}, fmt.Errorf("record refers to %s, which is not stored", h)
		}
	}
	// Every object written so far must be on disk before the line that
	// names it, so a record costs one barrier and one full sync however
	// many objects came before it.
	if err := fail("barrier"); err != nil {
		return e, Hash{}, err
	}
	if err := barrier(s.lock); err != nil {
		return e, Hash{}, err
	}
	return s.tl.append(e)
}

func (t *timeline) append(e Record) (Record, Hash, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err != nil {
		return e, Hash{}, t.err
	}
	e, line, h, err := nextLine(t.records, t.hashes, e)
	if err != nil {
		return e, Hash{}, err
	}
	if err := fail("timeline.write"); err != nil {
		t.f.Write(line[:len(line)/2])
		t.err = err
		return e, Hash{}, err
	}
	if _, err := t.f.Write(line); err != nil {
		t.err = fmt.Errorf("timeline write failed, refusing further appends: %w", err)
		return e, Hash{}, t.err
	}
	if err := fail("timeline.sync"); err != nil {
		t.err = err
		return e, Hash{}, err
	}
	// On macOS, File.Sync is F_FULLFSYNC: through the drive's cache too.
	if err := t.f.Sync(); err != nil {
		t.err = fmt.Errorf("timeline sync failed, refusing further appends: %w", err)
		return e, Hash{}, t.err
	}
	t.records = append(t.records, e)
	t.hashes = append(t.hashes, h)
	return e, h, nil
}

// nextLine makes the line for e as the record after those given: Seq and Prev are
// set, and Time if it is zero; e is checked; and the line is the hash, a space and
// the JSON. It adds nothing: the caller writes the line and keeps the record.
func nextLine(records []Record, hashes []Hash, e Record) (Record, []byte, Hash, error) {
	e.Seq = int64(len(records)) + 1
	e.Prev = Hash{}
	if len(hashes) > 0 {
		e.Prev = hashes[len(hashes)-1]
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC().Round(0)
	}
	if err := e.check(); err != nil {
		return e, nil, Hash{}, err
	}
	if e.Undoes != 0 && records[e.Undoes-1].Kind != Step {
		return e, nil, Hash{}, fmt.Errorf("record %d is a %s, and only a step can be undone", e.Undoes, records[e.Undoes-1].Kind)
	}
	// json.Marshal escapes newlines in strings, so a record is one line.
	body, err := json.Marshal(e)
	if err != nil {
		return e, nil, Hash{}, err
	}
	h := Sum(body)
	return e, fmt.Appendf(nil, "%s %s\n", h, body), h, nil
}

// Chain is a timeline's records and the links between them, held in memory,
// for a backend that keeps the lines somewhere other than a file: it makes the
// next line, and checks the lines it is given.
type Chain struct {
	records []Record
	hashes  []Hash
}

// Next is the line for e as the next record, with its Seq, Prev and Time set. It
// does not add it: call Add once the line is safely kept.
func (c *Chain) Next(e Record) (Record, []byte, Hash, error) {
	return nextLine(c.records, c.hashes, e)
}

// Add puts a record Next made onto the chain.
func (c *Chain) Add(e Record, h Hash) {
	c.records = append(c.records, e)
	c.hashes = append(c.hashes, h)
}

// Load reads lines, oldest first, into an empty chain: each must be intact, in
// its place and linked to the one before.
func (c *Chain) Load(lines [][]byte) error {
	if len(c.records) > 0 {
		return errors.New("the chain is not empty")
	}
	for n, line := range lines {
		e, h, err := ParseLine(line)
		if err != nil {
			return fmt.Errorf("record %d: %w", n+1, err)
		}
		var prev Hash
		if len(c.hashes) > 0 {
			prev = c.hashes[len(c.hashes)-1]
		}
		if e.Seq != int64(n+1) || e.Prev != prev {
			return fmt.Errorf("record %d breaks the chain: the timeline was edited", n+1)
		}
		c.Add(e, h)
	}
	return nil
}

// Records is the chain's records, oldest first.
func (c *Chain) Records() []Record { return slices.Clone(c.records) }

// Len is how many records there are.
func (c *Chain) Len() int { return len(c.records) }

// Head is the hash of the newest line, or zero on an empty chain.
func (c *Chain) Head() Hash {
	if len(c.hashes) == 0 {
		return Hash{}
	}
	return c.hashes[len(c.hashes)-1]
}

// ParseLine reads one line of a timeline: the hash, a space and the JSON,
// checking the hash and the record.
func ParseLine(line []byte) (Record, Hash, error) { return parseLine(line) }

func (t *timeline) close() error { return t.f.Close() }

// Records returns the whole timeline, oldest first.
func (s *files) Records() []Record {
	s.tl.mu.Lock()
	defer s.tl.mu.Unlock()
	return slices.Clone(s.tl.records)
}

// Head is the hash of the newest record, which vouches for every record
// before it. It is zero on an empty timeline.
func (s *files) Head() Hash {
	s.tl.mu.Lock()
	defer s.tl.mu.Unlock()
	if len(s.tl.hashes) == 0 {
		return Hash{}
	}
	return s.tl.hashes[len(s.tl.hashes)-1]
}
