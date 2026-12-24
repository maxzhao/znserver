//go:build unix

package vault

import (
	"io/fs"
	"syscall"
)

func brandFileIdentity(info fs.FileInfo) (dev uint64, ino uint64, ok bool) {
	if stat, good := info.Sys().(*syscall.Stat_t); good {
		return uint64(stat.Dev), uint64(stat.Ino), true
	}
	return 0, 0, false
}
