//go:build !windows

package httpserver

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

const bundleNoFollow = unix.O_NOFOLLOW

// Closing the descriptor releases this lock; Python record-ask uses flock too.
func bundleLock(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func bundleSyncDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
