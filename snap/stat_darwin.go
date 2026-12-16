package snap

import (
	"io/fs"
	"syscall"
)

func statKey(info fs.FileInfo) (key, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return key{}, false
	}
	return key{
		Size:  info.Size(),
		Mtime: st.Mtimespec.Nano(),
		Ctime: st.Ctimespec.Nano(),
		Ino:   st.Ino,
		Dev:   uint64(st.Dev),
	}, true
}
