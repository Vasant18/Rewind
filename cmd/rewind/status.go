package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/store"
)

// status prints one line for a program to read and returns what to exit with:
//
//	ok records=N verified=V                                    0: the run may go on
//	halted alarm=N rule=R act=A alarms=K records=N verified=V  1: an alarm paused or stopped it
//	unknown: WHY                                               2: it cannot tell
//
// V says what was checked: "chain" (the hash chain and every object) or
// "chain+anchors" (and the history held to the control plane's copy of it, when
// -anchor is given). A cut tail leaves the chain intact, so only the anchors
// can see it: a monitor that expects anchors should alert on verified=chain.
//
// Anything that stops it from seeing the alarms or trusting them is "unknown",
// never "ok": no store, no records, an encrypted store without its key, a vault
// with no workspace named, a store it cannot read, a record that does not
// verify, one that disagrees with its anchors. It records nothing and makes no
// store.
func status(dir string, args []string, w io.Writer) int {
	if len(args) != 0 {
		return unknown(w, "status takes no arguments")
	}
	st, err := openForStatus(dir)
	if err != nil {
		return unknown(w, err.Error())
	}
	defer st.Close()
	// Before it believes what the record says, it checks the record: the
	// chain and every object, as verify does, and the control plane's anchors
	// when one is configured. A history that was edited, cut or replaced is
	// unknown, never ok.
	rep, err := st.Verify()
	if err != nil {
		return unknown(w, "the record could not be verified: "+err.Error())
	}
	if !rep.OK() {
		return unknown(w, fmt.Sprintf("the record does not verify (%d problems, the first: %s): it may have been tampered with", len(rep.Problems), rep.Problems[0]))
	}
	verified := "chain"
	if anchorURL != "" {
		problems, err := checkAnchors(st)
		if err != nil {
			return unknown(w, "the anchors could not be checked: "+err.Error())
		}
		if len(problems) > 0 {
			return unknown(w, fmt.Sprintf("the record disagrees with its anchors (%d problems, the first: %s): it was rewritten, cut or replaced", len(problems), problems[0]))
		}
		verified = "chain+anchors"
	}
	c, err := rewind.Check(st)
	switch {
	case errors.Is(err, rewind.ErrSealed):
		return unknown(w, "the store is encrypted and no key was given (-key or REWIND_KEY), so its alarms cannot be seen")
	case errors.Is(err, rewind.ErrNoRecords):
		return unknown(w, "the store has no records: nothing has been recorded here, or this is not the right store")
	case err != nil:
		return unknown(w, err.Error())
	}
	if len(c.Halted) > 0 {
		h := c.Halted[0]
		fmt.Fprintf(w, "halted alarm=%d rule=%s act=%s alarms=%d records=%d verified=%s\n", h.Seq, token(h.Rule), token(string(h.Act)), len(c.Halted), c.Records, verified)
		return 1
	}
	fmt.Fprintf(w, "ok records=%d verified=%s\n", c.Records, verified)
	return 0
}

func unknown(w io.Writer, why string) int {
	fmt.Fprintf(w, "unknown: %s\n", strings.Join(strings.Fields(clean(why)), " "))
	return 2
}

// token makes a value safe to print as one word.
func token(s string) string {
	s = strings.Join(strings.Fields(clean(s)), "_")
	if s == "" {
		return "-"
	}
	return s
}

// openForStatus opens the store to read, and never makes one: a directory
// that holds no store is an error, and so is a vault workspace nobody named.
func openForStatus(dir string) (*store.Store, error) {
	switch {
	case arkURLs != "":
	case vaultSocket != "":
		if vaultWorkspace == "" {
			return nil, errors.New("with -vault, say which workspace with -workspace")
		}
	case dir == "":
		return nil, errors.New("say which store: -store DIR, -vault SOCKET with -workspace DIR, or -ark URL,... with -ark-name NAME")
	case !store.Exists(dir):
		return nil, fmt.Errorf("there is no store at %s", dir)
	default:
		// Opening a directory store cuts off a last record that does not check,
		// as crash recovery. That is the record an attacker would edit to hide
		// an alarm, and a status check must not destroy it: look first.
		torn, err := store.Torn(dir)
		if err != nil {
			return nil, fmt.Errorf("the timeline cannot be read: %w", err)
		}
		if torn {
			return nil, errors.New("the newest record is incomplete or damaged: a crash leaves that, and so does an edit that hides an alarm; nothing was changed here (opening the store to record would cut it off)")
		}
	}
	st, err := openStore(dir, false)
	if err != nil {
		return nil, err
	}
	return st, nil
}
