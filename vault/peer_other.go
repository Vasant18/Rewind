//go:build !linux && !darwin

package vault

import (
	"errors"
	"net"
)

// peerOf needs the kernel's word on who connected; without it, nobody may.
func peerOf(net.Conn) (peer, error) {
	return peer{}, errors.New("this system cannot tell who is on the other end of a socket")
}
