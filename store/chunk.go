package store

import (
	"errors"
	"io"
	"math/bits"
)

// Chunk sizes. Boundaries come from the content (FastCDC), so an insert
// near the start of a file moves one boundary, not every one after it.
const (
	MinChunk = 16 << 10
	AvgChunk = 64 << 10
	MaxChunk = 256 << 10
)

// gear is a fixed table of random words, from splitmix64. Changing it
// changes every boundary, so it must never change.
var gear = func() (g [256]uint64) {
	x := uint64(0x5265776966646e21)
	for i := range g {
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
		z = (z ^ z>>27) * 0x94d049bb133111eb
		g[i] = z ^ z>>31
	}
	return g
}()

// Before the average size a boundary needs more matching bits, after it
// fewer, which pulls chunk sizes towards the average. The masks take the
// high bits, which depend on the last 64 bytes.
var (
	avgBits = bits.Len(AvgChunk) - 1
	maskS   = ^uint64(0) << (64 - (avgBits + 2))
	maskL   = ^uint64(0) << (64 - (avgBits - 2))
)

// cut returns the length of the first chunk of b.
func cut(b []byte) int {
	n := len(b)
	if n <= MinChunk {
		return n
	}
	n = min(n, MaxChunk)
	normal := min(n, AvgChunk)
	var fp uint64
	i := MinChunk
	for ; i < normal; i++ {
		fp = fp<<1 + gear[b[i]]
		if fp&maskS == 0 {
			return i + 1
		}
	}
	for ; i < n; i++ {
		fp = fp<<1 + gear[b[i]]
		if fp&maskL == 0 {
			return i + 1
		}
	}
	return n
}

// Split reads r to the end and calls fn with each chunk. The slice is only
// valid during the call.
func Split(r io.Reader, fn func(chunk []byte) error) error {
	buf := make([]byte, MaxChunk)
	n, eof := 0, false
	for {
		if !eof {
			m, err := io.ReadFull(r, buf[n:])
			n += m
			switch {
			case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
				eof = true
			case err != nil:
				return err
			}
		}
		if n == 0 {
			return nil
		}
		c := cut(buf[:n])
		if err := fn(buf[:c]); err != nil {
			return err
		}
		n = copy(buf, buf[c:n])
	}
}
