//go:build !darwin

package store

import "os"

// barrier makes every write already fsynced durable before any write after
// it. Elsewhere fsync itself goes through the drive's cache, so the
// objects' own fsyncs have done it; one more costs little and covers
// filesystems that differ.
func barrier(f *os.File) error { return f.Sync() }
