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
//	ok records=N                                       0: the run may go on
//	halted alarm=N rule=R act=A alarms=K records=N     1: an alarm paused or stopped it
//	unknown: WHY                                       2: it cannot tell
//
// Anything that stops it from seeing the alarms is "unknown", never "ok": no
// store, no records, an encrypted store without its key, a vault with no
// workspace named, a store it cannot read. It records nothing and makes no store.
func status(dir string, args []string, w io.Writer) int {
	if len(args) != 0 {
		return unknown(w, "status takes no arguments")
	}
	st, err := openForStatus(dir)
	if err != nil {
		return unknown(w, err.Error())
	}
	defer st.Close()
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
		fmt.Fprintf(w, "halted alarm=%d rule=%s act=%s alarms=%d records=%d\n", h.Seq, token(h.Rule), token(string(h.Act)), len(c.Halted), c.Records)
		return 1
	}
	fmt.Fprintf(w, "ok records=%d\n", c.Records)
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
	}
	st, err := openStore(dir, false)
	if err != nil {
		return nil, err
	}
	return st, nil
}
