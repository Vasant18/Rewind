// rewind reads and checks a Rewind store.
//
//	rewind -store DIR snapshot [-exclude PATTERN]... WORKSPACE
//	rewind -store DIR log
//	rewind -store DIR show N
//	rewind -store DIR diff N [PATH]
//	rewind -store DIR restore (-before N | -after N) [-only-agent] [-force] [-dry-run]
//	rewind -store DIR resume -note TEXT
//	rewind -store DIR investigate [-journal FILE] [-model anthropic]
//	rewind -store DIR verify
//	rewind -store DIR status
//	rewind keygen -out FILE
//
// The store defaults to $REWIND_STORE. It must not be inside the workspace.
// With -vault (or $REWIND_VAULT) the store is kept by rewindd, as another
// user, and -workspace names whose record to use.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"crypto/hpke"

	"github.com/Vasant18/ark/meta"
	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/anchor"
	"github.com/Vasant18/rewind/arkstore"
	"github.com/Vasant18/rewind/internal/buildinfo"
	"github.com/Vasant18/rewind/investigate"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/rewind/vault"
	"github.com/Vasant18/wayne/journal"
	"github.com/Vasant18/wayne/llm/anthropic"
	"github.com/anthropics/anthropic-sdk-go/option"
)

const usage = `usage: rewind [-store DIR | -vault SOCKET -workspace DIR | -ark URL,... -ark-name NAME] <command>

  snapshot [-exclude PATTERN]... WORKSPACE   record the workspace as it is now
  log                                        list the timeline
  show N                                     what record N did
  diff N [PATH]                              the paths record N changed, or one file's diff
  restore -before N | -after N               put the workspace back to that point
          [-only-agent] [-force] [-dry-run]  only the agent's changes; even conflicts; plan only
  resume -note TEXT                          let a paused or stopped agent go on, saying why
  investigate [-journal FILE]                what happened and where to restore to
              [-model anthropic]             with a model's account, held to the timeline
  verify                                     check every object and the chain
  status                                     one line for a monitor: ok (exit 0), halted (1), unknown (2)
  keygen -out FILE                           make a key pair to encrypt stores to

  -key FILE unlocks an encrypted store, or encrypts a new one to that key;
  -encrypt-to PUBKEY adds another recipient, say a recovery key.
  -ark URL,... keeps the store on an ARK cluster (its metadata replicas; the
  cluster token is in ARK_TOKEN), under -ark-name; -ark-dir is where the stat
  cache stays on this machine, and -ark-lock (720h) keeps every record from
  being forgotten for that long. One writer at a time.
  -anchor URL sends every record's hash to a VEIL control plane, and makes
  verify hold the store to it; the plane's token is in REWIND_ANCHOR_TOKEN.
`

func main() {
	dir := flag.String("store", os.Getenv("REWIND_STORE"), "the store directory")
	flag.StringVar(&vaultSocket, "vault", os.Getenv("REWIND_VAULT"), "the vault's `SOCKET`, instead of -store")
	flag.StringVar(&vaultWorkspace, "workspace", "", "with -vault, the workspace whose record to use")
	flag.StringVar(&arkURLs, "ark", os.Getenv("REWIND_ARK"), "keep the store on an ARK cluster: its metadata replicas, as `URL,...`; the token is in ARK_TOKEN")
	flag.StringVar(&arkName, "ark-name", os.Getenv("REWIND_ARK_NAME"), "with -ark, the store's `NAME` in the catalog")
	flag.StringVar(&arkDir, "ark-dir", os.Getenv("REWIND_ARK_DIR"), "with -ark, where the stat cache is kept on this machine (default ~/.rewind/ark/NAME)")
	flag.DurationVar(&arkLock, "ark-lock", 0, "with -ark, lock every record against being forgotten for this long (it only grows)")
	flag.StringVar(&keyFile, "key", os.Getenv("REWIND_KEY"), "the private key `FILE` that unlocks an encrypted store, or encrypts a new one")
	flag.Var(&encryptTo, "encrypt-to", "a new store is also encrypted to this public `KEY` (repeatable), say a recovery key")
	flag.StringVar(&anchorURL, "anchor", os.Getenv("REWIND_ANCHOR"), "a VEIL control plane `URL` to anchor every record to; its plane token in REWIND_ANCHOR_TOKEN")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.String("rewind"))
		return
	}
	if flag.NArg() > 0 && flag.Arg(0) == "keygen" {
		if err := keygen(flag.Args()[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "rewind:", clean(err.Error()))
			os.Exit(1)
		}
		return
	}
	if flag.NArg() > 0 && flag.Arg(0) == "status" {
		os.Exit(status(*dir, flag.Args()[1:], os.Stdout))
	}
	if (*dir == "" && vaultSocket == "" && arkURLs == "") || flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	var err error
	switch cmd, args := flag.Arg(0), flag.Args()[1:]; cmd {
	case "snapshot":
		err = snapshot(*dir, args)
	case "log":
		err = log(*dir)
	case "show":
		err = show(*dir, args)
	case "diff":
		err = diff(*dir, args)
	case "restore":
		err = restoreCmd(*dir, args)
	case "resume":
		err = resumeCmd(*dir, args)
	case "investigate":
		err = investigateCmd(*dir, args)
	case "verify":
		err = verify(*dir)
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rewind:", clean(err.Error())) // errors can carry file names
		os.Exit(1)
	}
}

var (
	vaultSocket, vaultWorkspace, keyFile, anchorURL string
	arkURLs, arkName, arkDir                        string
	arkLock                                         time.Duration
	encryptTo                                       patterns
)

// openStore opens the store in dir, or the workspace's store in the vault.
// write takes the vault's writer lease, which a running recorder holds.
func openStore(dir string, write bool) (*store.Store, error) {
	var st *store.Store
	var err error
	switch {
	case arkURLs != "":
		st, err = openARK()
	case vaultSocket == "":
		st, err = store.Open(dir)
	case vaultWorkspace == "":
		return nil, fmt.Errorf("with -vault, say which workspace with -workspace")
	default:
		st, err = vault.Open(vaultSocket, vaultWorkspace, write)
	}
	if err == nil {
		err = keys(st, write)
	}
	if err != nil && st != nil {
		st.Close()
		return nil, err
	}
	return st, err
}

// openARK opens the store on an ARK cluster.
func openARK() (*store.Store, error) {
	if arkName == "" {
		return nil, fmt.Errorf("with -ark, name the store with -ark-name")
	}
	token := os.Getenv("ARK_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("with -ark, the cluster token is in ARK_TOKEN")
	}
	dir := arkDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(home, ".rewind", "ark", arkName)
	}
	mc := meta.NewClient(strings.Split(arkURLs, ","), token)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return arkstore.Open(ctx, arkstore.Config{Meta: mc, Cluster: arkstore.Nodes(mc, token), Name: arkName, Dir: dir, Lock: arkLock})
}

// keys unlocks an encrypted store with -key, or encrypts a new one to it.
// Without a key, an encrypted store can still be listed and verified, as
// far as its clear fields go.
func keys(st *store.Store, write bool) error {
	if keyFile == "" {
		if st.Encrypted() && write {
			return fmt.Errorf("the store is encrypted: give its key with -key or REWIND_KEY")
		}
		return nil
	}
	b, err := os.ReadFile(keyFile)
	if err != nil {
		return err
	}
	k, err := store.DecodePrivateKey(string(b))
	if err != nil {
		return fmt.Errorf("%s: %w", keyFile, err)
	}
	switch {
	case st.Encrypted():
		return st.Unlock(k)
	case len(st.Records()) > 0:
		return fmt.Errorf("this store is in plaintext already; a key can only encrypt a new one")
	case !write:
		return nil
	}
	recipients := []hpke.PublicKey{k.PublicKey()}
	for _, s := range encryptTo {
		pk, err := store.DecodePublicKey(s)
		if err != nil {
			return fmt.Errorf("-encrypt-to: %w", err)
		}
		recipients = append(recipients, pk)
	}
	return st.Encrypt(recipients...)
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := fs.String("out", "", "write the private key to `FILE`, and the public key to FILE.pub")
	fs.Parse(args)
	if *out == "" {
		return fmt.Errorf("keygen needs -out FILE")
	}
	k, err := store.NewKey()
	if err != nil {
		return err
	}
	priv, err := store.EncodePrivateKey(k)
	if err != nil {
		return err
	}
	pub := store.EncodePublicKey(k.PublicKey())
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, priv); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.WriteFile(*out+".pub", []byte(pub+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Printf("key %s (X-Wing: ML-KEM-768 + X25519)\n", store.KeyID(k.PublicKey()))
	fmt.Printf("private key in %s, readable by you alone: anyone with it can read the stores it opens\n", *out)
	fmt.Printf("public key in %s.pub\n", *out)
	return nil
}

type patterns []string

func (p *patterns) String() string     { return strings.Join(*p, ",") }
func (p *patterns) Set(v string) error { *p = append(*p, v); return nil }

func snapshot(dir string, args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ExitOnError)
	var exclude patterns
	fs.Var(&exclude, "exclude", "leave out paths matching `PATTERN` (repeatable)")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("snapshot takes one workspace")
	}
	if vaultWorkspace == "" {
		vaultWorkspace = fs.Arg(0)
	}
	st, err := openStore(dir, true)
	if err != nil {
		return err
	}
	defer st.Close()
	n := len(st.Records())
	r, err := rewind.New(fs.Arg(0), st, rewind.Options{Exclude: exclude, Anchor: anchorClient()})
	if err != nil {
		return err
	}
	defer r.Close()
	rs := st.Records()
	if len(rs) == n {
		fmt.Printf("unchanged since record %d\n", n)
		return nil
	}
	last := rs[len(rs)-1]
	fmt.Printf("record %d: %s %s\n", last.Seq, last.Kind, counts(last.Changed))
	for _, p := range last.Skipped {
		fmt.Println("skipped:", clean(p))
	}
	return nil
}

func counts(c *store.Counts) string {
	if c == nil {
		return "no changes"
	}
	var parts []string
	for _, x := range []struct {
		n    int
		what string
	}{{c.Added, "added"}, {c.Deleted, "deleted"}, {c.Modified, "modified"}} {
		if x.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", x.n, x.what))
		}
	}
	return strings.Join(parts, ", ")
}

func log(dir string) error {
	st, err := openStore(dir, false)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range st.Records() {
		what := counts(r.Changed)
		if r.Sealed != nil {
			what = "(sealed: give -key to see)"
		}
		line := fmt.Sprintf("%4d  %-8s %s  %-12s %s", r.Seq, r.Kind, r.Time.Local().Format("2006-01-02 15:04:05"), r.Tool, what)
		if r.Error != "" {
			line += "  (failed)"
		}
		if r.Irreversible {
			line += "  (irreversible)"
		}
		if r.Undo != nil {
			line += "  (undo: " + r.Undo.Tool + ")"
		}
		if r.Undoes != 0 {
			line += fmt.Sprintf("  (undoes %d)", r.Undoes)
		}
		for _, a := range r.Alarms {
			line += fmt.Sprintf("  ALARM %s: %s", a.Act, a.Rule)
		}
		if r.Note != "" {
			line += "  " + r.Note
		}
		fmt.Println(clean(line))
	}
	return nil
}

func record(st *store.Store, arg string) (store.Record, error) {
	n, err := strconv.Atoi(arg)
	rs := st.Records()
	if err != nil || n < 1 || n > len(rs) {
		return store.Record{}, fmt.Errorf("no record %q: the timeline has records 1 to %d", arg, len(rs))
	}
	return rs[n-1], nil
}

// clean keeps text the agent wrote, such as a file name, from moving the
// cursor or faking a line of output.
func clean(s string) string { return keep(s, false) }

// cleanText is clean for file contents, which keep their newlines.
func cleanText(s string) string { return keep(s, true) }

func keep(s string, newlines bool) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || (newlines && r == '\n') || !unicode.IsControl(r) {
			return r
		}
		return '?'
	}, s)
}

func show(dir string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("show takes one record number")
	}
	st, err := openStore(dir, false)
	if err != nil {
		return err
	}
	defer st.Close()
	r, err := record(st, args[0])
	if err != nil {
		return err
	}
	fmt.Printf("record %d: %s at %s\n", r.Seq, r.Kind, r.Time.Local().Format(time.DateTime))
	field := func(name, v string) {
		if v != "" {
			fmt.Printf("  %-8s %s\n", name, clean(v))
		}
	}
	field("tool", r.Tool)
	if run, use, ok := strings.Cut(r.CallKey, "/"); ok && r.Kind == store.Step {
		field("call", fmt.Sprintf("%s (WAYNE run %s, tool use %s)", r.CallKey, run, use))
	} else {
		field("call", r.CallKey)
	}
	if r.Undoes != 0 {
		field("undoes", fmt.Sprintf("record %d", r.Undoes))
	}
	if !r.Input.IsZero() {
		in, err := st.Get(r.Input)
		if err != nil {
			return err
		}
		if len(in) > 2048 {
			in = append(in[:2048:2048], fmt.Sprintf("... (%d bytes)", len(in))...)
		}
		field("input", string(in))
	}
	field("error", r.Error)
	field("note", r.Note)
	if !r.Before.IsZero() {
		field("before", r.Before.String())
	}
	field("after", r.After.String())
	field("exclude", strings.Join(r.Exclude, " "))
	field("skipped", strings.Join(r.Skipped, ", "))
	field("changes", counts(r.Changed))
	if r.Irreversible {
		field("note", "this call acted outside the workspace; no restore takes it back")
	}
	if r.Undo != nil {
		field("undo", r.Undo.Tool+" "+string(r.Undo.Input))
	}
	for _, a := range r.Alarms {
		field("ALARM", fmt.Sprintf("%s (%s): %s %s", a.Rule, a.Act, a.Detail, strings.Join(a.Paths, " ")))
	}
	return list(st, r)
}

func list(st *store.Store, r store.Record) error {
	cs, err := st.Diff(r.Before, r.After)
	if err != nil {
		return err
	}
	for _, c := range cs {
		fmt.Println(clean(fmt.Sprintf("    %-9s %s", c.Op, c.Path)))
	}
	return nil
}

func diff(dir string, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("diff takes a record number and maybe a path")
	}
	st, err := openStore(dir, false)
	if err != nil {
		return err
	}
	defer st.Close()
	r, err := record(st, args[0])
	if err != nil {
		return err
	}
	if len(args) == 1 {
		return list(st, r)
	}
	p := path.Clean(args[1])
	tmp, err := os.MkdirTemp("", "rewind-diff-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var files, labels [2]string
	for i, root := range []store.Hash{r.Before, r.After} {
		files[i], labels[i] = filepath.Join(tmp, strconv.Itoa(i)), "/dev/null"
		f, err := os.Create(files[i])
		if err != nil {
			return err
		}
		var e store.Entry
		found := false
		if !root.IsZero() {
			if e, found, err = st.Lookup(root, p); err != nil {
				f.Close()
				return err
			}
		}
		switch {
		case !found:
		case e.Kind == store.File:
			_, err = st.Copy(f, e.Chunks)
			labels[i] = []string{"a/", "b/"}[i] + p
		case e.Kind == store.Link:
			_, err = fmt.Fprintf(f, "symbolic link to %s\n", e.Target)
			labels[i] = []string{"a/", "b/"}[i] + p
		default:
			f.Close()
			return fmt.Errorf("%s is a directory: use diff %d to list what changed in it", p, r.Seq)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	cmd := exec.Command("diff", "-u", "--label", labels[0], "--label", labels[1], files[0], files[1])
	out, err := cmd.Output()
	fmt.Print(cleanText(string(out)))
	if len(out) == 0 {
		fmt.Printf("%s did not change in record %d\n", p, r.Seq)
	}
	// diff exits 1 when the files differ.
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return nil
	}
	return err
}

func restoreCmd(dir string, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	before := fs.Int64("before", 0, "restore the workspace as it was just before record `N`")
	after := fs.Int64("after", 0, "restore the workspace as it was just after record `N`")
	onlyAgent := fs.Bool("only-agent", false, "put back only what agent steps changed; keep other changes")
	force := fs.Bool("force", false, "with -only-agent, restore paths changed both by the agent and outside it")
	dry := fs.Bool("dry-run", false, "print the plan and change nothing")
	fs.Parse(args)
	if (*before == 0) == (*after == 0) || fs.NArg() != 0 {
		return fmt.Errorf("restore takes one of -before N or -after N")
	}
	to := rewind.Before(*before)
	if *after != 0 {
		to = rewind.After(*after)
	}
	st, err := openStore(dir, true)
	if err != nil {
		return err
	}
	defer st.Close()
	rec, exclude, err := open(st)
	if err != nil {
		return err
	}
	defer rec.Close()
	r, err := rec.Restore(to, rewind.RestoreOptions{OnlyAgent: *onlyAgent, Force: *force, DryRun: *dry})
	for _, a := range r.Plan.Actions {
		fmt.Println(clean(fmt.Sprintf("  %-8s %s", a.Kind, a.Path)))
	}
	for _, c := range r.Plan.Conflicts {
		fmt.Println(clean(fmt.Sprintf("  CONFLICT %s: %s", c.Path, c.Why)))
	}
	for _, k := range r.Plan.Kept {
		fmt.Println(clean(fmt.Sprintf("  kept     %s: %s", k.Path, k.Why)))
	}
	if len(exclude) > 0 {
		fmt.Println(clean("  excluded paths are not restored: " + strings.Join(exclude, " ")))
	}
	for _, x := range r.Irreversible {
		fmt.Println(clean(fmt.Sprintf("  NOT UNDONE record %d: %s acted outside the workspace", x.Seq, x.Tool)))
	}
	for _, u := range r.Undos {
		state := u.Skipped
		switch {
		case u.Ran:
			state = "undone"
		case u.Error != "":
			state = "failed: " + u.Error
		}
		if u.Unsure {
			state += " (an earlier try may have run)"
		}
		fmt.Println(clean(fmt.Sprintf("  UNDO     record %d: %s %s: %s", u.Step.Seq, u.Tool, u.Input, state)))
	}
	if len(r.Undos) > 0 {
		fmt.Println("  undos run only where the agent's tools are: restore from the agent's host to take these back")
	}
	switch {
	case err != nil && r.Record.Seq == 0:
		return err
	case err != nil:
		return fmt.Errorf("record %d: %w", r.Record.Seq, err)
	case *dry:
		fmt.Printf("dry run: %d changes planned, nothing done\n", len(r.Plan.Actions))
	case len(r.Plan.Actions) == 0 && len(r.Plan.Conflicts) == 0:
		fmt.Printf("record %d: the files are already as %s\n", r.Record.Seq, to)
	default:
		fmt.Printf("record %d: %s, checked by hash\n", r.Record.Seq, clean(r.Record.Note))
	}
	return nil
}

// open starts a Recorder on the store's workspace, with the exclusions it
// was recorded with, or the excluded paths would look deleted.
func open(st *store.Store) (*rewind.Recorder, []string, error) {
	ws := st.Workspace()
	if ws == "" {
		return nil, nil, fmt.Errorf("the store records no workspace yet")
	}
	var exclude []string
	if rs := st.Records(); len(rs) > 0 {
		exclude = rs[len(rs)-1].Exclude
	}
	rec, err := rewind.New(ws, st, rewind.Options{Exclude: exclude, Anchor: anchorClient()})
	return rec, exclude, err
}

// anchorClient is the control plane to anchor to, from -anchor and
// REWIND_ANCHOR_TOKEN, or nil.
func anchorClient() *anchor.Client {
	if anchorURL == "" {
		return nil
	}
	return anchor.New(anchorURL, os.Getenv("REWIND_ANCHOR_TOKEN"))
}

// checkAnchors holds the store to what the control plane kept of it.
func checkAnchors(st *store.Store) ([]string, error) {
	c := anchorClient()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	chain := anchor.Chain(st)
	var as []anchor.Anchor
	if len(chain) > 0 {
		var err error
		if as, err = c.Anchors(ctx, chain[0]); err != nil {
			return nil, err
		}
	}
	hs, err := c.Histories(ctx, st.Workspace())
	if err != nil {
		return nil, err
	}
	problems := anchor.Check(chain, as, hs)
	if len(as) == 0 && len(chain) > 0 {
		problems = append(problems, "nothing of this store was anchored")
	}
	return problems, nil
}

func resumeCmd(dir string, args []string) error {
	fs := flag.NewFlagSet("resume", flag.ExitOnError)
	note := fs.String("note", "", "who is letting the agent go on, and why")
	fs.Parse(args)
	if strings.TrimSpace(*note) == "" || fs.NArg() != 0 {
		return fmt.Errorf("resume needs -note: say who looked and why the agent may go on")
	}
	st, err := openStore(dir, true)
	if err != nil {
		return err
	}
	defer st.Close()
	rec, _, err := open(st)
	if err != nil {
		return err
	}
	defer rec.Close()
	alarms, _ := rec.Halted()
	if len(alarms) == 0 {
		fmt.Println("nothing to resume: the run is not paused")
		return nil
	}
	for _, a := range alarms {
		fmt.Println(clean(fmt.Sprintf("  was %s: %s", a.Act, a.Detail)))
	}
	if err := rec.Resume(*note); err != nil {
		return err
	}
	rs := st.Records()
	fmt.Printf("record %d: resumed\n", rs[len(rs)-1].Seq)
	return nil
}

func investigateCmd(dir string, args []string) error {
	fs := flag.NewFlagSet("investigate", flag.ExitOnError)
	jpath := fs.String("journal", "", "the agent's WAYNE journal `FILE`, for what its model said around each step")
	model := fs.String("model", "", `"anthropic" to ask Claude, with the key in REWIND_ANTHROPIC_KEY`)
	id := fs.String("model-id", anthropic.DefaultModel, "which Claude model")
	fs.Parse(args)
	st, err := openStore(dir, false)
	if err != nil {
		return err
	}
	defer st.Close()
	if *model == "" {
		f, err := investigate.Triage(st)
		if err != nil {
			return err
		}
		printFinding("triage", f)
		return nil
	}
	if *model != "anthropic" {
		return fmt.Errorf("-model takes anthropic")
	}
	// Its own variable, the public endpoint, and nothing else from the
	// environment: a key, token or gateway set for something else in this
	// shell is never picked up.
	key := os.Getenv("REWIND_ANTHROPIC_KEY")
	if key == "" {
		return fmt.Errorf("set REWIND_ANTHROPIC_KEY to ask a model")
	}
	m := anthropic.New(anthropic.Config{Model: *id, Options: []option.RequestOption{
		option.WithoutEnvironmentDefaults(), option.WithAPIKey(key), option.WithBaseURL("https://api.anthropic.com/")}})
	opt := investigate.Options{}
	if *jpath != "" {
		j, err := journal.Open(*jpath)
		if err != nil {
			return err
		}
		defer j.Close()
		opt.Journal = j
	}
	rep, err := investigate.Investigate(context.Background(), st, m, opt)
	if err != nil {
		return err
	}
	if rep.Summary != "" {
		fmt.Println(clean("the investigator: " + rep.Summary))
	}
	switch {
	case rep.Rejected != "":
		fmt.Println(clean("its proposal was not used: " + rep.Rejected))
		printFinding("triage", rep.Triage)
	case rep.Agreed:
		printFinding("the investigator and the triage agree", rep.Finding)
	default:
		printFinding("the investigator proposes", rep.Finding)
		printFinding("the triage proposes", rep.Triage)
		fmt.Println("they disagree: look at both before restoring")
	}
	return nil
}

func printFinding(who string, f investigate.Finding) {
	fmt.Println(who + ":")
	if f.Alarm == 0 {
		fmt.Println(clean("  " + f.Nothing))
		return
	}
	fmt.Printf("  alarm on record %d (%s); the incident began at record %d\n", f.Alarm, f.Rule, f.FirstBad)
	for _, e := range f.Evidence {
		fmt.Println(clean("    " + e))
	}
	for _, n := range f.NotUndone {
		fmt.Println(clean("  NOT UNDONE " + n))
	}
	if f.Nothing != "" {
		fmt.Println(clean("  " + f.Nothing))
		return
	}
	fmt.Println("  to undo it: " + f.Command)
}

func verify(dir string) error {
	var r store.Report
	var err error
	if vaultSocket == "" && arkURLs == "" && keyFile == "" && anchorURL == "" {
		r, err = store.Verify(dir) // without the lock: a running recorder may hold it
	} else {
		var st *store.Store
		if st, err = openStore(dir, false); err == nil {
			defer st.Close()
			r, err = st.Verify()
			if err == nil && anchorURL != "" {
				var problems []string
				if problems, err = checkAnchors(st); err == nil {
					r.Problems = append(r.Problems, problems...)
				}
			}
		}
	}
	if err != nil {
		return err
	}
	for _, n := range r.Notes {
		fmt.Println("note:", clean(n))
	}
	for _, p := range r.Problems {
		fmt.Println("PROBLEM:", clean(p))
	}
	fmt.Printf("%d objects, %d records, head %s\n", r.Objects, r.Records, r.Head)
	if !r.OK() {
		return fmt.Errorf("%d problems: this record cannot be trusted", len(r.Problems))
	}
	fmt.Println("ok")
	return nil
}
