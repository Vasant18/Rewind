package store

import (
	"os"
	"syscall"
)

// fBarrierFsync is F_BARRIERFSYNC from <sys/fcntl.h>.
const fBarrierFsync = 85

// barrier makes every write already fsynced reach the drive before any
// write after it. Objects are fsynced on their way in, which on macOS
// reaches the drive but not through its cache; ordering them ahead of the
// timeline line is enough, and costs less than flushing the cache twice.
func barrier(f *os.File) error {
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), fBarrierFsync, 0); e != 0 {
		return f.Sync() // a filesystem without barriers: flush instead
	}
	return nil
}
