//go:build !unix

package vault

import "io/fs"

func brandFileIdentity(info fs.FileInfo) (dev uint64, ino uint64, ok bool) {
	return 0, 0, false
}
