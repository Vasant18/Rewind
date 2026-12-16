//go:build unix

package store

import (
	"os"
	"syscall"
)

// lock takes an exclusive advisory lock, released when the file is closed
// or the process dies. Two writers would each chain onto the same head.
func lock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// fsync is a plain fsync. On macOS it reaches the drive but not through the
// drive's own cache, unlike File.Sync; Append's barrier puts it on disk
// ahead of any record that refers to what was written.
func fsync(f *os.File) error { return syscall.Fsync(int(f.Fd())) }
