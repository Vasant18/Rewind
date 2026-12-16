//go:build !darwin && !linux

package snap

import "io/fs"

// Without a ctime the cache cannot be trusted, so every file is reread.
func statKey(fs.FileInfo) (key, bool) { return key{}, false }
