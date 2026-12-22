package arkstore

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vasant18/ark/meta"
	"github.com/Vasant18/ark/node"
	"github.com/Vasant18/ark/repair"
)

const token = "a-cluster-token-for-tests"

type tnode struct {
	id     string
	dir    string
	ts     *httptest.Server
	h      atomic.Pointer[http.Handler]
	st     *node.Store
	cancel context.CancelFunc
}

// testCluster is one metadata replica and some storage nodes in this process,
// heartbeating, repairing and collecting as a real cluster does, with the timers
// turned down: a sweep happens within about a second.
type testCluster struct {
	t     *testing.T
	meta  *meta.Client
	srv   *meta.Server
	nodes []*tnode
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newTestCluster(t *testing.T, nodes int) *testCluster {
	t.Helper()
	return newTestClusterGC(t, nodes, time.Hour)
}

// newTestClusterGC collects every 200 ms, taking what no backup uses after grace.
func newTestClusterGC(t *testing.T, nodes int, grace time.Duration) *testCluster {
	t.Helper()
	c := &testCluster{t: t}
	var srv atomic.Pointer[meta.Server]
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := srv.Load(); s != nil {
			s.Handler().ServeHTTP(w, r)
			return
		}
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	t.Cleanup(ts.Close)
	priv, pub, err := meta.NewRaftKey()
	must(t, err)
	s, err := meta.Open(meta.Config{ID: 1, Peers: map[uint64]string{1: ts.URL}, Dir: t.TempDir(), Token: token, Key: priv,
		PeerKeys: map[uint64]ed25519.PublicKey{1: pub}, Tick: 20 * time.Millisecond,
		SuspectAfter: 500 * time.Millisecond, DeadAfter: 2 * time.Second, DetectEvery: 50 * time.Millisecond,
		Replicas: 3, RepairEvery: 100 * time.Millisecond, ListEvery: 200 * time.Millisecond, TaskTimeout: 3 * time.Second, TasksPerBeat: 64,
		GCEvery: 200 * time.Millisecond, Grace: grace})
	must(t, err)
	srv.Store(s)
	t.Cleanup(func() { s.Close() })
	c.srv = s
	c.meta = meta.NewClient([]string{ts.URL}, token)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := c.meta.Members(context.Background()); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the metadata never came up: %v", err)
		}
	}
	for i := range nodes {
		c.add(i)
	}
	return c
}

func (c *testCluster) add(i int) {
	c.t.Helper()
	n := &tnode{id: "n" + string(rune('0'+i)), dir: c.t.TempDir()}
	n.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := n.h.Load(); h != nil {
			(*h).ServeHTTP(w, r)
			return
		}
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	c.t.Cleanup(func() { c.kill(n); n.ts.Close() })
	st, err := node.Open(n.dir)
	must(c.t, err)
	srv, err := node.NewServer(st, token)
	must(c.t, err)
	srv.ID = n.id
	ctx, cancel := context.WithCancel(context.Background())
	w := repair.NewWorker(n.id, st, token)
	w.Timeout, w.Expire = 2*time.Second, time.Second
	n.st, n.cancel = st, cancel
	go w.Run(ctx, 4)
	go c.meta.Beat(ctx, n.id, st, w, 50*time.Millisecond)
	go srv.Scrub(ctx, time.Hour, 0)
	h := srv.Handler()
	n.h.Store(&h)
	must(c.t, c.meta.AddMember(context.Background(), n.id, n.ts.URL))
	c.nodes = append(c.nodes, n)
}

func (c *testCluster) kill(n *tnode) {
	if n.h.Swap(nil) == nil {
		return
	}
	n.ts.CloseClientConnections()
	n.cancel()
}

// config is a store's Config on this cluster.
func (c *testCluster) config(name string, lock time.Duration) Config {
	return Config{Meta: c.meta, Cluster: Nodes(c.meta, token), Name: name, Dir: c.t.TempDir(), Lock: lock}
}

// held says how many nodes hold the chunk h, by looking at their disks.
func (c *testCluster) held(h [32]byte) int {
	n := 0
	for _, x := range c.nodes {
		if x.h.Load() != nil && x.st.Has(h) {
			n++
		}
	}
	return n
}
