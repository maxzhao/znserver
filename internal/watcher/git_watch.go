package watcher

import (
	"bytes"
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// WatchEvent is the lightweight typed event pushed over /api/watch alongside
// vault.ChangeEvent (mirroring preferencesUpdatedEvent).
type WatchEvent struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

// GitTarget binds a logical label ("code" or "vault") to a repository root
// whose Git metadata should be watched for commits/index/branch updates.
type GitTarget struct {
	Path string // "code" | "vault"
	Root string
}

const defaultGitWatchDebounce = 300 * time.Millisecond

var trackedGitDirFiles = map[string]struct{}{
	"HEAD":        {},
	"index":       {},
	"packed-refs": {},
	"MERGE_HEAD":  {},
	"REBASE_HEAD": {},
}

type resolvedGitTarget struct {
	label        string
	gitDir       string
	commonDir    string
	refsDir      string
	refsHeadsDir string
}

type gitWatcher struct {
	fs       *fsnotify.Watcher
	targets  []resolvedGitTarget
	debounce time.Duration

	mu        sync.Mutex
	closed    bool
	stopCh    chan struct{}
	watched   map[string]struct{}
	timers    map[string]*time.Timer
	onChanged func(WatchEvent)
}

func resolveGitDirs(repoRoot string) (gitDir, commonDir string, ok bool) {
	if strings.TrimSpace(repoRoot) == "" {
		return "", "", false
	}
	info, err := os.Stat(repoRoot)
	if err != nil || !info.IsDir() {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "rev-parse", "--git-dir", "--git-common-dir")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", "", false
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 2 {
		return "", "", false
	}
	norm := func(raw string) string {
		p := strings.TrimSpace(raw)
		if p == "" {
			return ""
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(repoRoot, p)
		}
		p = filepath.Clean(p)
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = filepath.Clean(real)
		}
		return p
	}
	gitDir = norm(lines[0])
	commonDir = norm(lines[1])
	if gitDir == "" || commonDir == "" {
		return "", "", false
	}
	return gitDir, commonDir, true
}

func newGitWatcher(targets []GitTarget, debounce time.Duration, onChanged func(WatchEvent)) (*gitWatcher, error) {
	if debounce <= 0 {
		debounce = defaultGitWatchDebounce
	}
	seen := map[string]struct{}{}
	var resolved []resolvedGitTarget
	for _, t := range targets {
		label := strings.TrimSpace(t.Path)
		if label == "" {
			continue
		}
		gitDir, commonDir, ok := resolveGitDirs(t.Root)
		if !ok {
			continue
		}
		key := label + "\x00" + gitDir + "\x00" + commonDir
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		resolved = append(resolved, resolvedGitTarget{
			label:        label,
			gitDir:       gitDir,
			commonDir:    commonDir,
			refsDir:      filepath.Join(commonDir, "refs"),
			refsHeadsDir: filepath.Join(commonDir, "refs", "heads"),
		})
	}
	if len(resolved) == 0 {
		return nil, nil
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	gw := &gitWatcher{
		fs:        fsw,
		targets:   resolved,
		debounce:  debounce,
		stopCh:    make(chan struct{}),
		watched:   map[string]struct{}{},
		timers:    map[string]*time.Timer{},
		onChanged: onChanged,
	}
	for _, rt := range resolved {
		// Top-level only: never recurse into .git/objects/ or other heavy trees.
		gw.addDir(rt.gitDir)
		if rt.commonDir != rt.gitDir {
			gw.addDir(rt.commonDir)
		}
		if st, err := os.Stat(rt.refsHeadsDir); err == nil && st.IsDir() {
			gw.addRefsHeadsTree(rt.refsHeadsDir)
		} else if st, err := os.Stat(rt.refsDir); err == nil && st.IsDir() {
			// Watch refs/ non-recursively so a later mkdir refs/heads attaches.
			gw.addDir(rt.refsDir)
		}
	}
	go gw.loop()
	return gw, nil
}

func (gw *gitWatcher) addDir(dir string) {
	if _, ok := gw.watched[dir]; ok {
		return
	}
	if err := gw.fs.Add(dir); err != nil {
		log.Printf("git-watcher: cannot watch %s: %v", dir, err)
		return
	}
	gw.watched[dir] = struct{}{}
}

func (gw *gitWatcher) addRefsHeadsTree(root string) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		gw.addDir(path)
		return nil
	})
}

func (gw *gitWatcher) close() {
	gw.mu.Lock()
	if gw.closed {
		gw.mu.Unlock()
		return
	}
	gw.closed = true
	for label, timer := range gw.timers {
		timer.Stop()
		delete(gw.timers, label)
	}
	close(gw.stopCh)
	gw.mu.Unlock()
	_ = gw.fs.Close()
}

func (gw *gitWatcher) loop() {
	for {
		select {
		case <-gw.stopCh:
			return
		case err, ok := <-gw.fs.Errors:
			if !ok {
				return
			}
			log.Printf("git-watcher error: %v", err)
		case ev, ok := <-gw.fs.Events:
			if !ok {
				return
			}
			gw.handle(ev)
		}
	}
}

func isWithinDir(path, dir string) bool {
	if path == dir {
		return true
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == "." {
		return err == nil && rel == "."
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (gw *gitWatcher) handle(ev fsnotify.Event) {
	if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename) == 0 {
		return
	}
	abs := filepath.Clean(ev.Name)
	dir := filepath.Dir(abs)
	base := filepath.Base(abs)

	// Strictly ignore lock files and any .git/objects path.
	if strings.HasSuffix(base, ".lock") {
		return
	}

	var matched []string
	for _, rt := range gw.targets {
		objectsDir := filepath.Join(rt.commonDir, "objects")
		if isWithinDir(abs, objectsDir) {
			continue
		}
		if rt.gitDir != rt.commonDir && isWithinDir(abs, filepath.Join(rt.gitDir, "objects")) {
			continue
		}

		// Attach newly created refs/heads (or nested branch namespace dirs).
		if ev.Op&fsnotify.Create != 0 {
			if abs == rt.refsHeadsDir || (isWithinDir(abs, rt.refsHeadsDir) && dir != abs) {
				if info, err := os.Stat(abs); err == nil && info.IsDir() {
					gw.addRefsHeadsTree(abs)
				}
			} else if dir == rt.refsDir && base == "heads" {
				if info, err := os.Stat(abs); err == nil && info.IsDir() {
					gw.addRefsHeadsTree(abs)
				}
			}
		}

		switch {
		case dir == rt.gitDir:
			if _, ok := trackedGitDirFiles[base]; ok {
				matched = append(matched, rt.label)
			}
		case dir == rt.commonDir:
			if base == "packed-refs" {
				matched = append(matched, rt.label)
			}
		case abs != rt.refsHeadsDir && isWithinDir(abs, rt.refsHeadsDir):
			matched = append(matched, rt.label)
		}
	}

	for _, label := range matched {
		gw.schedule(label)
	}
}

func (gw *gitWatcher) schedule(label string) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.closed {
		return
	}
	if prev, ok := gw.timers[label]; ok {
		prev.Stop()
	}
	gw.timers[label] = time.AfterFunc(gw.debounce, func() {
		gw.mu.Lock()
		if gw.closed {
			gw.mu.Unlock()
			return
		}
		delete(gw.timers, label)
		cb := gw.onChanged
		gw.mu.Unlock()
		if cb != nil {
			cb(WatchEvent{Type: "git_changed", Path: label})
		}
	})
}

// StartGitWatch attaches lightweight Git metadata watching for the given repo
// roots (e.g. code repo + mounted .maxa vault). Existing git watches are
// replaced cleanly. No-op when the watcher is Disabled.
func (w *Watcher) StartGitWatch(targets ...GitTarget) {
	if !w.Active() {
		return
	}
	gw, err := newGitWatcher(targets, defaultGitWatchDebounce, w.broadcastWatchEvent)
	if err != nil {
		log.Printf("git-watcher: unavailable (%v); continuing without git metadata watch", err)
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		if gw != nil {
			gw.close()
		}
		return
	}
	prev := w.gitWatcher
	w.gitWatcher = gw
	w.mu.Unlock()
	if prev != nil {
		prev.close()
	}
}

// SubscribeWatch subscribes to typed WatchEvent broadcasts (e.g. git_changed).
func (w *Watcher) SubscribeWatch() (<-chan WatchEvent, func()) {
	ch := make(chan WatchEvent, 32)
	w.mu.Lock()
	if w.watchSubs == nil {
		w.watchSubs = map[chan WatchEvent]struct{}{}
	}
	w.watchSubs[ch] = struct{}{}
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		if _, ok := w.watchSubs[ch]; ok {
			delete(w.watchSubs, ch)
			close(ch)
		}
		w.mu.Unlock()
	}
}

func (w *Watcher) broadcastWatchEvent(ev WatchEvent) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	for ch := range w.watchSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	w.mu.Unlock()
}
