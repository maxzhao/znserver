//go:build unix

package schedule

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var (
	lockMapMu sync.Mutex
	pathLocks = map[string]*sync.Mutex{}
)

func processMutexForPath(path string) *sync.Mutex {
	lockMapMu.Lock()
	defer lockMapMu.Unlock()
	mu, ok := pathLocks[path]
	if !ok {
		mu = &sync.Mutex{}
		pathLocks[path] = mu
	}
	return mu
}

// ScheduleDir returns <dataDir>/schedule and optionally creates it with 0700 mode.
// It uses os.Lstat to reject symlinks and non-directory paths.
func ScheduleDir(dataDir string, create bool) (string, error) {
	dir := filepath.Join(dataDir, "schedule")
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("schedule directory must not be a symlink: %s", dir)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("schedule path must be a directory: %s", dir)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat schedule dir: %w", err)
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("create schedule dir: %w", err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return "", fmt.Errorf("lstat schedule dir: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("schedule directory must be a real directory: %s", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", fmt.Errorf("chmod schedule dir: %w", err)
		}
	}
	return dir, nil
}

// WithScheduleLock acquires an intra-process mutex plus OS advisory flock on
// <dataDir>/schedule/global-bookings.lock matching abilities/schedule-admin/scripts/lib/bookings.py.
func WithScheduleLock(dataDir string, fn func() error) error {
	sdir, err := ScheduleDir(dataDir, true)
	if err != nil {
		return err
	}
	lockFile := filepath.Join(sdir, "global-bookings.lock")
	if info, lerr := os.Lstat(lockFile); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("schedule lock file must not be a symlink: %s", lockFile)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("schedule lock file must be a regular file: %s", lockFile)
		}
	} else if !os.IsNotExist(lerr) {
		return fmt.Errorf("lstat schedule lock: %w", lerr)
	}

	mu := processMutexForPath(lockFile)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("open schedule lock: %w", err)
	}
	defer f.Close()
	if st, serr := f.Stat(); serr != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("schedule lock file must be a regular file: %s", lockFile)
	}
	_ = f.Chmod(0o600)

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire schedule flock: %w", err)
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()

	return fn()
}
