// rewind-bench measures Rewind on a copy of a real repository: what each
// recorded call costs, how much the store grows over many steps, and how
// long a restore takes.
//
//	go run ./cmd/rewind-bench -src ~/src/project [-steps 1000]
//
// Each step is an agent-sized edit: a line added to one file, now and then
// a new file. The copy leaves out .git and build output.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/internal/buildinfo"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/rewind/vault"
	"github.com/Vasant18/wayne/tool"
)

var useVault, encrypt bool

var skip = []string{".git", "target", "node_modules", "bin", "models", "dist", "build"}

func main() {
	src := flag.String("src", "", "the repository to copy")
	steps := flag.Int("steps", 1000, "how many steps to record")
	prof := flag.String("cpuprofile", "", "write a CPU profile to `FILE`")
	flag.BoolVar(&useVault, "vault", false, "keep the store in a vault, served in this process")
	flag.BoolVar(&encrypt, "encrypt", false, "encrypt the store to a fresh key")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.String("rewind-bench"))
		return
	}
	if *prof != "" {
		f, err := os.Create(*prof)
		if err == nil {
			pprof.StartCPUProfile(f)
			defer pprof.StopCPUProfile()
		}
	}
	if *src == "" {
		fmt.Fprintln(os.Stderr, "usage: rewind-bench -src DIR [-steps N]")
		os.Exit(2)
	}
	if err := bench(*src, *steps); err != nil {
		pprof.StopCPUProfile()
		fmt.Fprintln(os.Stderr, "rewind-bench:", err)
		os.Exit(1)
	}
}

func bench(src string, steps int) error {
	tmp, err := os.MkdirTemp("", "rewind-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	ws, dir := filepath.Join(tmp, "ws"), filepath.Join(tmp, "store")
	files, bytes, err := copyTree(src, ws)
	if err != nil {
		return err
	}
	fmt.Printf("workspace: %d files, %s (a copy of %s without %s)\n", len(files), size(bytes), src, strings.Join(skip, ", "))

	st, err := open(tmp, dir, ws)
	if err != nil {
		return err
	}
	defer st.Close()
	if encrypt {
		k, err := store.NewKey()
		if err == nil {
			err = st.Encrypt(k.PublicKey())
		}
		if err != nil {
			return err
		}
	}
	began := time.Now()
	cfg := detect.Defaults()
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &cfg})
	if err != nil {
		return err
	}
	defer rec.Close()
	fmt.Printf("first snapshot: %v; store %s on disk\n", time.Since(began).Round(time.Millisecond), size(disk(dir)))

	r := rand.New(rand.NewPCG(1, 1))
	type in struct{}
	var took, edits []time.Duration
	for i := range steps {
		var edit time.Duration
		tl := tool.New("edit", "edits a file", func(context.Context, in) (string, error) {
			t := time.Now()
			defer func() { edit = time.Since(t) }()
			if r.IntN(20) == 0 {
				p := filepath.Join(ws, fmt.Sprintf("notes/step%04d.md", i))
				os.MkdirAll(filepath.Dir(p), 0o755)
				return "ok", os.WriteFile(p, []byte(fmt.Sprintf("# step %d\n\nA new note.\n", i)), 0o644)
			}
			f, err := os.OpenFile(files[r.IntN(len(files))], os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return "", err
			}
			defer f.Close()
			_, err = fmt.Fprintf(f, "\n// edited in step %d\n", i)
			return "ok", err
		})
		ctx := tool.WithCallKey(context.Background(), fmt.Sprintf("run_bench/t%d", i))
		t := time.Now()
		if _, err := rec.Wrap(tl)[0].Run(ctx, json.RawMessage(`{}`)); err != nil {
			return err
		}
		took = append(took, time.Since(t)-edit)
		edits = append(edits, edit)
	}
	if alarms, _ := rec.Halted(); len(alarms) > 0 {
		return fmt.Errorf("the benchmark's edits raised %v", alarms)
	}
	slices.Sort(took)
	pc := func(p float64) time.Duration {
		return took[min(len(took)-1, int(p*float64(len(took))))].Round(10 * time.Microsecond)
	}
	fmt.Printf("\n%d steps, each one small edit. Rewind's cost per recorded call, the edit itself left out:\n", steps)
	fmt.Printf("  p50 %v   p90 %v   p99 %v   max %v\n", pc(0.50), pc(0.90), pc(0.99), took[len(took)-1].Round(10*time.Microsecond))

	objects, apparent := 0, int64(0)
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.Contains(p, string(filepath.Separator)+"objects"+string(filepath.Separator)) {
			objects++
			info, _ := d.Info()
			apparent += info.Size()
		}
		return nil
	})
	logical := int64(steps+1) * bytes
	fmt.Printf("\nstore after %d steps: %d objects, %s of data, %s on disk\n", steps, objects, size(apparent), size(disk(dir)))
	fmt.Printf("  %d snapshots of %s each would be %s: %.0fx smaller as stored data, %.0fx on disk\n",
		steps+1, size(bytes), size(logical), float64(logical)/float64(apparent), float64(logical)/float64(disk(dir)))

	t := time.Now()
	rep, err := st.Verify()
	if err != nil || !rep.OK() {
		return fmt.Errorf("verify: %v %v", err, rep.Problems)
	}
	fmt.Printf("\nverify: every object rehashed and the chain walked in %v\n", time.Since(t).Round(time.Millisecond))

	t = time.Now()
	res, err := rec.Restore(rewind.Before(2), rewind.RestoreOptions{})
	if err != nil {
		return err
	}
	fmt.Printf("restore to before step 1: %d changes undone in %v, checked by hash\n", len(res.Plan.Actions), time.Since(t).Round(time.Millisecond))
	return nil
}

// open is the store in dir, or with -vault a vault serving dir over a
// socket, so the cost of the round trips shows.
func open(tmp, dir, ws string) (*store.Store, error) {
	if !useVault {
		return store.Open(dir)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	srv, err := vault.NewServer(dir, log.New(io.Discard, "", 0))
	if err != nil {
		return nil, err
	}
	sock, err := os.MkdirTemp("/tmp", "rb-")
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("unix", filepath.Join(sock, "s"))
	if err != nil {
		return nil, err
	}
	go srv.Serve(l)
	return vault.Open(filepath.Join(sock, "s"), ws, true)
}

func copyTree(src, dst string) ([]string, int64, error) {
	var files []string
	var total int64
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && slices.Contains(skip, d.Name()) {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(to, 0o755)
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			total += int64(len(b))
			// Edits stay off CI config, which the detector rightly pauses on.
			if !strings.HasPrefix(filepath.ToSlash(rel), ".github/") {
				files = append(files, to)
			}
			return os.WriteFile(to, b, 0o644)
		}
		return nil
	})
	return files, total, err
}

// disk is the space dir takes in blocks, which small files round up.
func disk(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := d.Info(); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				n += st.Blocks * 512
			}
		}
		return nil
	})
	return n
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
