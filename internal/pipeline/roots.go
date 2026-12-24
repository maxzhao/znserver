package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ZenNotes/znserver/internal/schedule"
)

const (
	VaultBranchRef = "refs/heads/maxa-vault"
	gitCmdTimeout  = 15 * time.Second
)

// ErrVaultSymlinkForbidden indicates a symlinked .maxa directory (fail-closed).
var ErrVaultSymlinkForbidden = errors.New("VAULT_SYMLINK_FORBIDDEN")

var gitEnvStrip = map[string]bool{
	"GIT_DIR":                 true,
	"GIT_WORK_TREE":           true,
	"GIT_COMMON_DIR":          true,
	"GIT_INDEX_FILE":          true,
	"GIT_CEILING_DIRECTORIES": true,
	"LC_ALL":                  true,
}

// SanitizedGitEnv returns a child environment with interfering GIT_* variables
// stripped and LC_ALL=C + GIT_OPTIONAL_LOCKS=0 forced for safe read-only probes.
func SanitizedGitEnv() []string {
	src := os.Environ()
	env := make([]string, 0, len(src)+2)
	for _, kv := range src {
		k, _, _ := strings.Cut(kv, "=")
		if gitEnvStrip[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	return env
}

// SanitizedGitWriteEnv strips interfering GIT_* variables and sets LC_ALL=C
// for explicit write operations (such as forward Plane A commits under vault.lifecycle.lock).
func SanitizedGitWriteEnv() []string {
	src := os.Environ()
	env := make([]string, 0, len(src)+1)
	for _, kv := range src {
		k, _, _ := strings.Cut(kv, "=")
		if gitEnvStrip[k] || k == "GIT_OPTIONAL_LOCKS" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "LC_ALL=C")
	return env
}

// DualRoot captures the resolved Vault and code repository topology for a project.
type DualRoot struct {
	VaultDir           string
	PrimaryRoot        string
	VaultMode          string // mounted | legacy_inline | standalone | unmounted_branch | none
	IsGit              bool
	DataDir            string
	LockDir            string
	ActiveCodeBranches map[string]bool // short branch names checked out in active non-vault code worktrees
}

type gitWorktreeEntry struct {
	Path     string
	Head     string
	Branch   string
	Bare     bool
	Detached bool
	Prunable bool
	Role     string // "code" | "vault"
}

func canonicalPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		abs = filepath.Clean(trimmed)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func isPhysicalDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func hasGitMarkers(dir string) bool {
	cursor := dir
	for {
		if _, err := os.Lstat(filepath.Join(cursor, ".git")); err == nil {
			return true
		}
		if _, err := os.Lstat(filepath.Join(cursor, "HEAD")); err == nil && isPhysicalDir(filepath.Join(cursor, "objects")) {
			return true
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			break
		}
		cursor = parent
	}
	return false
}

func runGitReadOnly(dir string, args ...string) (string, string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = SanitizedGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	out := strings.TrimSuffix(stdout.String(), "\n")
	out = strings.TrimSuffix(out, "\r")
	return out, strings.TrimSpace(stderr.String()), exitCode, err
}

func runGitReadOnlyBytes(dir string, args ...string) ([]byte, string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = SanitizedGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return stdout.Bytes(), strings.TrimSpace(stderr.String()), exitCode, err
}

func parseWorktreesPorcelainZ(raw []byte) []gitWorktreeEntry {
	if len(raw) == 0 {
		return nil
	}
	records := bytes.Split(raw, []byte{0, 0})
	out := make([]gitWorktreeEntry, 0, len(records))
	for _, rec := range records {
		if len(rec) == 0 {
			continue
		}
		fields := bytes.Split(rec, []byte{0})
		if len(fields) == 0 || !bytes.HasPrefix(fields[0], []byte("worktree ")) {
			continue
		}
		entry := gitWorktreeEntry{
			Path: canonicalPath(string(fields[0][9:])),
			Role: "code",
		}
		for _, f := range fields[1:] {
			switch {
			case bytes.HasPrefix(f, []byte("HEAD ")):
				entry.Head = string(f[5:])
			case bytes.HasPrefix(f, []byte("branch ")):
				entry.Branch = string(f[7:])
			case bytes.Equal(f, []byte("bare")):
				entry.Bare = true
			case bytes.Equal(f, []byte("detached")):
				entry.Detached = true
			case bytes.Equal(f, []byte("prunable")) || bytes.HasPrefix(f, []byte("prunable ")):
				entry.Prunable = true
			}
		}
		out = append(out, entry)
	}
	return out
}

// ResolveDualRoot resolves the dual-root topology for an already-opened Vault root
// without mutating disk or Git state. Mirrors abilities/_shared/maxa_roots.py.
func ResolveDualRoot(vaultDir, dataDir string) (*DualRoot, error) {
	if strings.TrimSpace(vaultDir) == "" {
		return nil, errors.New("vaultDir is required")
	}
	if info, err := os.Lstat(vaultDir); err != nil {
		return nil, fmt.Errorf("stat vaultDir: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", ErrVaultSymlinkForbidden, vaultDir)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("vaultDir must be a directory: %s", vaultDir)
	}

	canonVault := canonicalPath(vaultDir)
	lockDir := ""
	if strings.TrimSpace(dataDir) != "" {
		if ld, err := schedule.VaultLockDir(dataDir, canonVault, false); err == nil {
			lockDir = ld
		}
	}

	result := &DualRoot{
		VaultDir:           canonVault,
		PrimaryRoot:        canonVault,
		VaultMode:          "standalone",
		IsGit:              false,
		DataDir:            canonicalPath(dataDir),
		LockDir:            lockDir,
		ActiveCodeBranches: map[string]bool{},
	}

	// Non-".maxa" standalone vaults (e.g. isolated ZenNotes Vaults) stay standalone.
	if filepath.Base(canonVault) != ".maxa" {
		return result, nil
	}

	parent := canonicalPath(filepath.Dir(canonVault))
	result.PrimaryRoot = parent

	// Fail closed if parent/.maxa is a symlink.
	if info, err := os.Lstat(filepath.Join(parent, ".maxa")); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", ErrVaultSymlinkForbidden, filepath.Join(parent, ".maxa"))
	}

	bare, stderr, exitCode, err := runGitReadOnly(parent, "rev-parse", "--is-bare-repository")
	if err != nil {
		const notGit = "fatal: not a git repository (or any of the parent directories): .git"
		if exitCode == 128 && stderr == notGit && !hasGitMarkers(parent) {
			result.VaultMode = "standalone"
			result.IsGit = false
			return result, nil
		}
		// Unusable git repo falls back to standalone read-only inspection without failing list endpoints.
		result.VaultMode = "standalone"
		result.IsGit = false
		return result, nil
	}
	if bare != "false" {
		result.VaultMode = "standalone"
		result.IsGit = false
		return result, nil
	}

	rawWT, _, _, wtErr := runGitReadOnlyBytes(parent, "worktree", "list", "--porcelain", "-z")
	if wtErr != nil {
		result.VaultMode = "legacy_inline"
		result.IsGit = true
		return result, nil
	}
	entries := parseWorktreesPorcelainZ(rawWT)
	if len(entries) == 0 || entries[0].Bare {
		result.VaultMode = "legacy_inline"
		result.IsGit = true
		return result, nil
	}

	primaryRoot := entries[0].Path
	expectedVault := canonicalPath(filepath.Join(primaryRoot, ".maxa"))
	result.PrimaryRoot = primaryRoot
	result.IsGit = true

	var vaultEntry *gitWorktreeEntry
	for i := range entries {
		if entries[i].Branch == VaultBranchRef || entries[i].Path == expectedVault {
			entries[i].Role = "vault"
		} else {
			entries[i].Role = "code"
			if !entries[i].Prunable && !entries[i].Detached && strings.HasPrefix(entries[i].Branch, "refs/heads/") {
				shortBranch := strings.TrimPrefix(entries[i].Branch, "refs/heads/")
				result.ActiveCodeBranches[shortBranch] = true
			}
		}
		if entries[i].Path == expectedVault {
			vaultEntry = &entries[i]
		}
	}

	isMounted := false
	if vaultEntry != nil && !vaultEntry.Prunable && !vaultEntry.Bare && isPhysicalDir(expectedVault) {
		if _, gerr := os.Lstat(filepath.Join(expectedVault, ".git")); gerr == nil {
			branch := vaultEntry.Branch
			if branch == "" {
				if sym, _, _, serr := runGitReadOnly(expectedVault, "symbolic-ref", "--quiet", "HEAD"); serr == nil {
					branch = strings.TrimSpace(sym)
				}
			}
			if branch == VaultBranchRef {
				isMounted = true
			}
		}
	}

	if isMounted {
		result.VaultMode = "mounted"
		return result, nil
	}

	refsOut, _, _, rerr := runGitReadOnly(primaryRoot, "for-each-ref", "--format=%(refname)", "refs/heads/maxa-vault", "refs/remotes/origin/maxa-vault")
	if rerr == nil && strings.TrimSpace(refsOut) != "" {
		result.VaultMode = "unmounted_branch"
		return result, nil
	}
	if isPhysicalDir(expectedVault) {
		result.VaultMode = "legacy_inline"
		return result, nil
	}
	result.VaultMode = "none"
	return result, nil
}
