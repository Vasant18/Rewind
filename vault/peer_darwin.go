package vault

import (
	"errors"
	"net"
	"syscall"
	"unsafe"
)

// From <sys/un.h> and <sys/ucred.h>.
const (
	solLocal      = 0
	localPeerCred = 0x001
	localPeerPID  = 0x002
)

type xucred struct {
	version uint32
	uid     uint32
	ngroups int16
	groups  [16]uint32
}

// peerOf is who is on the other end of a Unix socket, as the kernel says.
func peerOf(c net.Conn) (peer, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return peer{}, errors.New("not a Unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return peer{}, err
	}
	var p peer
	var serr error
	if err := raw.Control(func(fd uintptr) {
		var x xucred
		n := uint32(unsafe.Sizeof(x))
		if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerCred, uintptr(unsafe.Pointer(&x)), uintptr(unsafe.Pointer(&n)), 0); e != 0 {
			serr = e
			return
		}
		if x.version != 0 {
			serr = errors.New("unknown xucred version")
			return
		}
		var pid int32
		n = uint32(unsafe.Sizeof(pid))
		if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerPID, uintptr(unsafe.Pointer(&pid)), uintptr(unsafe.Pointer(&n)), 0); e == 0 {
			p.pid = pid
		}
		p.uid = x.uid
	}); err != nil {
		return peer{}, err
	}
	return p, serr
}
