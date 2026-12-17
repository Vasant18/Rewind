// Package anchor keeps a copy of a store's hash chain somewhere the store
// cannot reach: VEIL's control plane. A timeline's chain shows an edit, but
// someone who can write the store can rewrite every record from the edit
// on, or cut the last records off, or swap the store for another, and the
// chain they leave is whole. A copy of each record's hash, kept elsewhere
// as it is written, shows all three.
package anchor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Vasant18/rewind/store"
)

var (
	// ErrRewritten means the control plane holds another hash for a
	// record: the history it belongs to was rewritten.
	ErrRewritten = errors.New("the anchor holds another hash for this record")
	// ErrNotYours means another plane anchors this store.
	ErrNotYours = errors.New("another plane anchors this store")
)

// Anchor is one record's hash, as the control plane keeps it.
type Anchor struct {
	Record store.Hash `json:"record"` // the store: its first record's hash
	Seq    int64      `json:"seq"`
	Head   store.Hash `json:"head"`
	Name   string     `json:"name"` // the workspace, hashed
	TsMs   int64      `json:"ts_ms,omitempty"`
}

// Name is what a workspace's anchors are filed under: a hash of its path,
// so the control plane learns nothing of the path itself.
func Name(workspace string) string {
	sum := sha256.Sum256([]byte(workspace))
	return hex.EncodeToString(sum[:16])
}

// Client talks to a VEIL control plane as a plane, with the plane's token.
type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

// New is a client for the control plane at url.
func New(url, token string) *Client {
	return &Client{URL: strings.TrimRight(url, "/"), Token: token, HTTP: &http.Client{Timeout: 5 * time.Second}}
}

// Send keeps one record's hash.
func (c *Client) Send(ctx context.Context, a Anchor) error {
	body, err := json.Marshal(a)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPost, "/v1/plane/anchor", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		return nil
	case http.StatusConflict:
		return fmt.Errorf("%w: %s", ErrRewritten, message(resp))
	case http.StatusForbidden:
		return fmt.Errorf("%w: %s", ErrNotYours, message(resp))
	}
	return fmt.Errorf("anchor: %s: %s", resp.Status, message(resp))
}

// Anchors lists what the control plane keeps for a store.
func (c *Client) Anchors(ctx context.Context, record store.Hash) ([]Anchor, error) {
	return c.list(ctx, "record="+record.String())
}

// Histories lists, for a workspace, every store the control plane keeps
// anchors of, each by its newest.
func (c *Client) Histories(ctx context.Context, workspace string) ([]Anchor, error) {
	return c.list(ctx, "workspace="+url.QueryEscape(Name(workspace)))
}

func (c *Client) list(ctx context.Context, query string) ([]Anchor, error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/plane/anchors?"+query, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anchor: %s: %s", resp.Status, message(resp))
	}
	var as []Anchor
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&as)
	return as, err
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anchor: %w", err)
	}
	return resp, nil
}

func message(resp *http.Response) string {
	var e struct {
		Error string `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(b))
}

// Chain is the hash of each of a store's records, by number: a record's
// hash is the next record's Prev, and the newest one's is the head.
func Chain(st *store.Store) []store.Hash {
	rs := st.Records()
	out := make([]store.Hash, len(rs))
	for i := range rs {
		if i+1 < len(rs) {
			out[i] = rs[i+1].Prev
		} else {
			out[i] = st.Head()
		}
	}
	return out
}

// Check holds a store's chain to its anchors and to the other histories
// kept for its workspace, and says what does not match.
func Check(chain []store.Hash, anchors, histories []Anchor) []string {
	var problems []string
	last := int64(0)
	for _, a := range anchors {
		last = max(last, a.Seq)
		switch {
		case a.Seq > int64(len(chain)):
		case chain[a.Seq-1] != a.Head:
			problems = append(problems, fmt.Sprintf("record %d is not the record that was anchored: the history was rewritten from there", a.Seq))
		}
	}
	if last > int64(len(chain)) {
		problems = append(problems, fmt.Sprintf("records up to %d were anchored, but the store has %d: records were removed from the end", last, len(chain)))
	}
	for _, h := range histories {
		if len(chain) == 0 || h.Record != chain[0] {
			problems = append(problems, fmt.Sprintf("another history of this workspace was anchored, %d records long, starting %s: the store may have been replaced", h.Seq, h.Record.String()[:12]))
		}
	}
	return problems
}
