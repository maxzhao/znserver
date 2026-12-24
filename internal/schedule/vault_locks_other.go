//go:build !unix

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
	"time"
)

const DefaultVaultLockTimeout = 10 * time.Second

const (
	VaultLifecycleLockName = "vault.lifecycle.lock"
	TasksStateLockName     = "tasks.state.lock"
)

var ErrLockTimeout = errors.New("LOCK_TIMEOUT")

func validateLockSegment(value, label string) (string, error) {
	if value == "" || strings.ContainsAny(value, "/\\\x00") || value == "." || value == ".." {
		return "", fmt.Errorf("invalid lock %s: %q", label, value)
	}
	return value, nil
}

func TasksTagLockName(tag string) (string, error) {
	seg, err := validateLockSegment(tag, "tag")
	if err != nil {
		return "", err
	}
	return "tasks." + seg + ".lock", nil
}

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

func ComputeVaultSHA24(vaultDir string) string {
	canon := canonicalDir(vaultDir)
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:])[:24]
}

func VaultLockDir(dataDir, vaultDir string, create bool) (string, error) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(vaultDir) == "" {
		return "", errors.New("dataDir and vaultDir are required for vault lock directory")
	}
	dir := filepath.Join(canonicalDir(dataDir), "locks", ComputeVaultSHA24(vaultDir))
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("vault lock directory must be a real directory: %s", dir)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat vault lock dir: %w", err)
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("create vault lock dir: %w", err)
		}
	}
	return dir, nil
}

func WithVaultLock(dataDir, vaultDir, lockName string, timeout time.Duration, fn func() error) error {
	return WithVaultLocks(dataDir, vaultDir, []string{lockName}, timeout, fn)
}

func WithVaultLocks(dataDir, vaultDir string, lockNames []string, _ time.Duration, fn func() error) error {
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
	lockedPaths := make([]string, 0, len(ordered))
	for _, name := range ordered {
		p := filepath.Join(lockDir, filepath.FromSlash(name))
		processMutexForPath(p).Lock()
		lockedPaths = append(lockedPaths, p)
	}
	defer func() {
		for i := len(lockedPaths) - 1; i >= 0; i-- {
			processMutexForPath(lockedPaths[i]).Unlock()
		}
	}()
	return fn()
}
