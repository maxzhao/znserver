package watcher

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "initial commit")
	return dir
}

func TestGitWatcherEmitsOnCommitAndIgnoresObjects(t *testing.T) {
	repo := initTempGitRepo(t)
	gitDir, commonDir, ok := resolveGitDirs(repo)
	if !ok {
		t.Fatal("resolveGitDirs failed for temp git repo")
	}
	if gitDir != commonDir {
		t.Fatalf("expected normal repo gitDir == commonDir, got %q vs %q", gitDir, commonDir)
	}

	events := make(chan WatchEvent, 16)
	gw, err := newGitWatcher([]GitTarget{{Path: "code", Root: repo}}, 80*time.Millisecond, func(ev WatchEvent) {
		events <- ev
	})
	if err != nil {
		t.Fatal(err)
	}
	if gw == nil {
		t.Fatal("expected active gitWatcher")
	}
	defer gw.close()

	// Ensure .git/objects is never registered with fsnotify.
	objDir := filepath.Join(commonDir, "objects")
	if _, watched := gw.watched[objDir]; watched {
		t.Fatalf(".git/objects must never be watched: %v", gw.watched)
	}

	// Writing inside .git/objects must not emit any git_changed event.
	looseDir := filepath.Join(objDir, "ab")
	if err := os.MkdirAll(looseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(looseDir, "cdef0123456789"), []byte("noise"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		t.Fatalf("unexpected event for .git/objects write: %+v", ev)
	case <-time.After(220 * time.Millisecond):
	}

	// A real git commit must emit {Type: "git_changed", Path: "code"} inside debounce window.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("updated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "README.md")
	runGit(t, repo, "commit", "-m", "second commit")

	select {
	case ev := <-events:
		if ev.Type != "git_changed" || ev.Path != "code" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("timed out waiting for git_changed event after commit")
	}
}

func TestGitWatcherSupportsLinkedWorktree(t *testing.T) {
	mainRepo := initTempGitRepo(t)
	wtParent := t.TempDir()
	wtDir := filepath.Join(wtParent, "linked-vault")
	runGit(t, mainRepo, "worktree", "add", "-b", "maxa-vault", wtDir)

	gitDir, commonDir, ok := resolveGitDirs(wtDir)
	if !ok {
		t.Fatal("resolveGitDirs failed for linked worktree")
	}
	if gitDir == commonDir {
		t.Fatalf("expected linked worktree gitDir != commonDir, both were %q", gitDir)
	}

	w, err := Start(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	ch, unsub := w.SubscribeWatch()
	defer unsub()
	w.StartGitWatch(GitTarget{Path: "vault", Root: wtDir})

	if err := os.WriteFile(filepath.Join(wtDir, "note.md"), []byte("# Vault note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, wtDir, "add", "note.md")
	runGit(t, wtDir, "commit", "-m", "vault commit")

	select {
	case ev := <-ch:
		if ev.Type != "git_changed" || ev.Path != "vault" {
			t.Fatalf("unexpected worktree event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for git_changed event from linked worktree commit")
	}
}
