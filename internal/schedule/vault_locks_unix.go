//go:build unix

package schedule

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// DefaultVaultLockTimeout matches abilities/_shared/maxa_locks.py DEFAULT_TIMEOUT_SEC.
const DefaultVaultLockTimeout = 10 * time.Second

const (
	VaultLifecycleLockName = "vault.lifecycle.lock"
	TasksStateLockName     = "tasks.state.lock"
)

// ErrLockTimeout is returned when an external advisory lock cannot be acquired before deadline.
var ErrLockTimeout = errors.New("LOCK_TIMEOUT")

func validateLockSegment(value, label string) (string, error) {
	if value == "" || strings.ContainsAny(value, "/\\\x00") || value == "." || value == ".." {
		return "", fmt.Errorf("invalid lock %s: %q", label, value)
	}
	return value, nil
}

// TasksTagLockName returns the canonical per-tag lock filename under <lock_dir>.
func TasksTagLockName(tag string) (string, error) {
	seg, err := validateLockSegment(tag, "tag")
	if err != nil {
		return "", err
	}
	return "tasks." + seg + ".lock", nil
}

// PipelineLockName returns the canonical per-pipeline lock filename under <lock_dir>.
func PipelineLockName(slug string) (string, error) {
	seg, err := validateLockSegment(slug, "pipeline slug")
	if err != nil {
		return "", err
	}
	return "pipelines." + seg + ".lock", nil
}

func normalizeLockName(name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
		return "", fmt.Errorf("invalid lock name: %q", name)
	}
	rawParts := strings.Split(name, "/")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if p == "" {
			continue
		}
		if p == "." || p == ".." {
			return "", fmt.Errorf("path traversal forbidden in lock name: %q", name)
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("empty lock name")
	}
	return strings.Join(parts, "/"), nil
}

// ComputeVaultSHA24 returns the first 24 hex chars of SHA-256 over canonical vaultDir bytes,
// matching abilities/_shared/maxa_roots.py compute_vault_sha24.
func ComputeVaultSHA24(vaultDir string) string {
	canon := canonicalDir(vaultDir)
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:])[:24]
}

// VaultLockDir returns <dataDir>/locks/<sha24> and optionally creates it with 0700 mode.
func VaultLockDir(dataDir, vaultDir string, create bool) (string, error) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(vaultDir) == "" {
		return "", errors.New("dataDir and vaultDir are required for vault lock directory")
	}
	locksRoot := filepath.Join(canonicalDir(dataDir), "locks")
	dir := filepath.Join(locksRoot, ComputeVaultSHA24(vaultDir))
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("vault lock directory must not be a symlink: %s", dir)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("vault lock path must be a directory: %s", dir)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat vault lock dir: %w", err)
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("create vault lock dir: %w", err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return "", fmt.Errorf("lstat vault lock dir: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("vault lock directory must be a real directory: %s", dir)
		}
		_ = os.Chmod(locksRoot, 0o700)
		_ = os.Chmod(dir, 0o700)
	}
	return dir, nil
}

// WithVaultLock acquires one external advisory flock under <dataDir>/locks/<vault_sha24>/.
func WithVaultLock(dataDir, vaultDir, lockName string, timeout time.Duration, fn func() error) error {
	return WithVaultLocks(dataDir, vaultDir, []string{lockName}, timeout, fn)
}

// WithVaultLocks acquires one or more external advisory locks in strict ASCII byte order
// (matching abilities/_shared/maxa_locks.py acquire_many) to prevent AB-BA deadlocks.
func WithVaultLocks(dataDir, vaultDir string, lockNames []string, timeout time.Duration, fn func() error) error {
	if len(lockNames) == 0 {
		return errors.New("at least one lock name is required")
	}
	seen := make(map[string]bool, len(lockNames))
	ordered := make([]string, 0, len(lockNames))
	for _, raw := range lockNames {
		clean, err := normalizeLockName(raw)
		if err != nil {
			return err
		}
		if !seen[clean] {
			seen[clean] = true
			ordered = append(ordered, clean)
		}
	}
	sort.Strings(ordered)

	lockDir, err := VaultLockDir(dataDir, vaultDir, true)
	if err != nil {
		return err
	}

	nonblocking := timeout <= 0
	deadline := time.Now().Add(timeout)

	type held struct {
		path string
		file *os.File
	}
	acquired := make([]held, 0, len(ordered))
	releaseAll := func() {
		for i := len(acquired) - 1; i >= 0; i-- {
			_ = syscall.Flock(int(acquired[i].file.Fd()), syscall.LOCK_UN)
			_ = acquired[i].file.Close()
			processMutexForPath(acquired[i].path).Unlock()
		}
	}

	for _, name := range ordered {
		lockFile := filepath.Join(lockDir, filepath.FromSlash(name))
		parentDir := filepath.Dir(lockFile)
		if parentDir != lockDir {
			if err := os.MkdirAll(parentDir, 0o700); err != nil {
				releaseAll()
				return fmt.Errorf("create lock parent dir: %w", err)
			}
			_ = os.Chmod(parentDir, 0o700)
		}
		if info, lerr := os.Lstat(lockFile); lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				releaseAll()
				return fmt.Errorf("vault lock file must be a regular non-symlink file: %s", lockFile)
			}
		} else if !os.IsNotExist(lerr) {
			releaseAll()
			return fmt.Errorf("lstat vault lock: %w", lerr)
		}

		mu := processMutexForPath(lockFile)
		mu.Lock()

		f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			mu.Unlock()
			releaseAll()
			return fmt.Errorf("open vault lock %s: %w", name, err)
		}
		if st, serr := f.Stat(); serr != nil || !st.Mode().IsRegular() {
			_ = f.Close()
			mu.Unlock()
			releaseAll()
			return fmt.Errorf("vault lock file must be regular: %s", lockFile)
		}
		_ = f.Chmod(0o600)

		for {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				break
			}
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				if nonblocking || !time.Now().Before(deadline) {
					_ = f.Close()
					mu.Unlock()
					releaseAll()
					return fmt.Errorf("%w: timed out acquiring %s (%s)", ErrLockTimeout, name, lockFile)
				}
				rem := time.Until(deadline)
				sleep := 10 * time.Millisecond
				if rem < sleep {
					sleep = rem
				}
				if sleep < time.Millisecond {
					sleep = time.Millisecond
				}
				time.Sleep(sleep)
				continue
			}
			_ = f.Close()
			mu.Unlock()
			releaseAll()
			return fmt.Errorf("acquire vault flock %s: %w", name, err)
		}

		acquired = append(acquired, held{path: lockFile, file: f})
	}

	defer releaseAll()
	return fn()
}
