package httpserver

import (
	"golang.org/x/sys/windows"
	"os"
)

const bundleNoFollow = 0

func bundleLock(f *os.File) error {
	var offset windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &offset)
}

func bundleSyncDir(_ *os.Root) error {
	return nil
}
