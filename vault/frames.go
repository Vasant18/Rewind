package vault

import (
	"fmt"
	"io"
	"net"
	"time"
)

// frames reads a gob stream and refuses any message longer than max before
// a byte of it is decoded: gob would otherwise allocate whatever length a
// client claims. Each gob message is a length, then that many bytes; a
// length under 128 is one byte, a longer one a byte holding minus the
// count of big-endian bytes that follow.
type frames struct {
	net.Conn
	max     uint64
	left    uint64 // bytes of the current message still to pass on
	pending []byte // the length just read, to pass on before the message
	err     error
	budget  *user     // whose bytes this connection's messages count against
	held    int64     // held from a message's length until its call is answered
	until   time.Time // the deadline between messages: hello, then none
}

// hello lifts the deadline for saying hello; between messages the
// connection may now wait for as long as its agent thinks.
func (f *frames) hello() {
	f.until = time.Time{}
	if f.left == 0 {
		f.Conn.SetReadDeadline(f.until)
	}
}

// release gives back what the connection's call held, once it has been
// answered, or when the connection ends.
func (f *frames) release() {
	if f.budget != nil {
		f.budget.give(f.held)
	}
	f.held = 0
}

// Read passes the stream on, message by message. A refused message ends
// the connection: net/rpc answers a bad body and reads on, and the rest of
// the stream would be read as lengths, out of step.
func (f *frames) Read(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	if len(f.pending) > 0 {
		n := copy(p, f.pending)
		f.pending = f.pending[n:]
		return n, nil
	}
	if f.left == 0 {
		if err := f.length(); err != nil {
			f.err = err
			f.Conn.Close()
			return 0, err
		}
		return f.Read(p)
	}
	if uint64(len(p)) > f.left {
		p = p[:f.left]
	}
	// A message started must keep arriving.
	f.Conn.SetReadDeadline(time.Now().Add(progress))
	n, err := f.Conn.Read(p)
	f.left -= uint64(n)
	if f.left == 0 {
		f.Conn.SetReadDeadline(f.until)
	}
	return n, err
}

func (f *frames) length() error {
	var b [1]byte
	if _, err := io.ReadFull(f.Conn, b[:]); err != nil {
		return err
	}
	f.pending = append(f.pending[:0], b[0])
	var n uint64
	if b[0] < 0x80 {
		n = uint64(b[0])
	} else {
		count := int(-int8(b[0]))
		if count < 1 || count > 8 {
			return fmt.Errorf("vault: malformed message length")
		}
		rest := make([]byte, count)
		if _, err := io.ReadFull(f.Conn, rest); err != nil {
			return err
		}
		for _, x := range rest {
			n = n<<8 | uint64(x)
		}
		f.pending = append(f.pending, rest...)
	}
	if n > f.max {
		return fmt.Errorf("vault: a message of %d bytes, more than the %d allowed", n, f.max)
	}
	// Large messages wait their turn within their user's budget, and are
	// counted until their call is answered: the decoded bytes live that
	// long. Small ones are not worth counting.
	if f.budget != nil && n >= 64<<10 {
		if !f.budget.take(int64(n), time.Now().Add(progress)) {
			return fmt.Errorf("vault: no room for a message of %d bytes within %v", n, progress)
		}
		f.held += int64(n)
	}
	f.left = n
	return nil
}
