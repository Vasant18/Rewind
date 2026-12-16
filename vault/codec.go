package vault

import (
	"bufio"
	"encoding/gob"
	"net/rpc"
	"time"
)

// codec is net/rpc's gob codec, taking one call at a time: the next request
// is not read until the last one is answered. net/rpc would otherwise read
// on while calls run, and a client could pile up decoded arguments faster
// than their budget is given back.
type codec struct {
	f    *frames
	dec  *gob.Decoder
	enc  *gob.Encoder
	w    *bufio.Writer
	turn chan struct{}
}

func newCodec(f *frames) *codec {
	w := bufio.NewWriter(f.Conn)
	c := &codec{f: f, dec: gob.NewDecoder(f), enc: gob.NewEncoder(w), w: w, turn: make(chan struct{}, 1)}
	c.turn <- struct{}{}
	return c
}

func (c *codec) ReadRequestHeader(r *rpc.Request) error {
	<-c.turn
	return c.dec.Decode(r)
}

func (c *codec) ReadRequestBody(body any) error { return c.dec.Decode(body) }

// WriteResponse answers a call. The call is over, so its budget goes back
// first; the answer must then be taken up in time, or the connection ends,
// so a client that never reads cannot leave the vault writing for ever.
func (c *codec) WriteResponse(r *rpc.Response, body any) error {
	defer func() { c.turn <- struct{}{} }()
	c.f.release()
	c.f.Conn.SetWriteDeadline(time.Now().Add(progress))
	err := c.enc.Encode(r)
	if err == nil {
		err = c.enc.Encode(body)
	}
	if err == nil {
		err = c.w.Flush()
	}
	if err != nil {
		c.f.Conn.Close()
		return err
	}
	c.f.Conn.SetWriteDeadline(time.Time{})
	return nil
}

func (c *codec) Close() error { return c.f.Conn.Close() }
