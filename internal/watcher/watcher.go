package watcher

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/fsnotify/fsnotify"
)

const (
	internalVaultDir      = ".zennotes"
	vaultSettingsFilePath = ".zennotes/vault.json"
	noteCommentsPrefix    = ".zennotes/comments/"
	noteCommentsSuffix    = ".comments.json"
	templatesPrefix       = ".zennotes/templates/"
)

// Watcher recursively watches the vault root and fans out change
// events to any subscribed channels. Mirrors the chokidar-based
// watcher in src/main/watcher.ts.
type Watcher struct {
	root   string
	fs     *fsnotify.Watcher
	mu     sync.Mutex
	subs       map[chan vault.ChangeEvent]struct{}
	watchSubs  map[chan WatchEvent]struct{}
	gitWatcher *gitWatcher
	closed     bool
	stopCh     chan struct{}
	// dirs tracks the absolute paths we believe are directories, so a
	// remove/rename event (which can't be os.Stat'd) can still be recognized
	// as a folder change. Only touched from the single loop goroutine (and
	// Start, before the loop begins), so it needs no separate lock.
	dirs     map[string]struct{}
	dirInfos map[string]os.FileInfo
	// folderPaths holds the systemFolderPaths from vault settings for
	// classifying note paths to folder IDs.
	folderPaths      map[string]string
	excludedPaths    []string
	exclusionMatcher *vault.ExclusionMatcher
	bundleObserver   func(path, kind string)
}

func (w *Watcher) trackDir(abs string, info os.FileInfo) {
	w.dirs[abs] = struct{}{}
	if info != nil {
		if w.dirInfos == nil {
			w.dirInfos = map[string]os.FileInfo{}
		}
		w.dirInfos[abs] = info
	}
}

func (w *Watcher) untrackDir(abs string) {
	delete(w.dirs, abs)
	delete(w.dirInfos, abs)
}

func (w *Watcher) sameFileTrackedElsewhere(abs string) bool {
	oldInfo, ok := w.dirInfos[abs]
	if !ok || oldInfo == nil {
		return false
	}
	for otherPath, otherInfo := range w.dirInfos {
		if otherPath == abs || otherInfo == nil {
			continue
		}
		if os.SameFile(oldInfo, otherInfo) {
			if _, err := os.Stat(otherPath); err == nil {
				return true
			}
		}
	}
	return false
}

func (w *Watcher) getExclusionMatcher() *vault.ExclusionMatcher {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.exclusionMatcher
}

func (w *Watcher) SetFolderPaths(paths map[string]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.folderPaths = paths
}

func (w *Watcher) getFolderPaths() map[string]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.folderPaths
}

// reloadFolderPaths re-reads the folder overrides after vault.json changes.
// The raw map goes through the vault's normalizer, exactly as the paths seeded
// at startup did (main.go reads them from vault.GetSettings). A value the
// normalizer rejects, `trash: "assets"` say, would otherwise make the watcher
// route assets/ events to Trash while the vault, which classifies against the
// normalized settings, disagrees.
func (w *Watcher) reloadFolderPaths() bool {
	settingsPath := filepath.Join(w.root, vaultSettingsFilePath)
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		// A deleted vault.json means no overrides, which is what the vault
		// reports too. Any other read error leaves the last known paths in place.
		if os.IsNotExist(err) {
			matcher := vault.CompileExclusions(nil)
			w.mu.Lock()
			changed := !slices.Equal(w.excludedPaths, nil)
			w.folderPaths = nil
			w.excludedPaths = nil
			w.exclusionMatcher = matcher
			w.mu.Unlock()
			return changed
		}
		return false
	}
	var settings struct {
		SystemFolderPaths map[string]string `json:"systemFolderPaths"`
		ExcludedPaths     []string          `json:"excludedPaths"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return false
	}
	normalizedPaths := vault.NormalizeSystemFolderPaths(settings.SystemFolderPaths)
	matcher := vault.CompileExclusions(settings.ExcludedPaths)
	w.mu.Lock()
	changed := !slices.Equal(w.excludedPaths, settings.ExcludedPaths)
	w.folderPaths = normalizedPaths
	w.excludedPaths = settings.ExcludedPaths
	w.exclusionMatcher = matcher
	w.mu.Unlock()
	return changed
}

func (w *Watcher) shouldPruneDir(absPath, name string, matcher *vault.ExclusionMatcher) bool {
	if absPath == w.root {
		return false
	}
	if strings.HasPrefix(name, ".") && name != internalVaultDir {
		return true
	}
	rel := w.relativePath(absPath)
	if vault.IsBundlePrivatePath(rel) {
		return true
	}
	// .zennotes and its descendants must remain watched even when excludedPaths
	// contains broad patterns such as "**" or ".zennotes/".
	if rel == internalVaultDir || strings.HasPrefix(rel, internalVaultDir+"/") {
		return false
	}
	return matcher != nil && matcher.Prunes(rel)
}

func Start(root string) (*Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{
		root:        root,
		fs:          fsw,
		subs:        map[chan vault.ChangeEvent]struct{}{},
		stopCh:      make(chan struct{}),
		dirs:        map[string]struct{}{},
		folderPaths: nil,
	}
	w.reloadFolderPaths()
	matcher := w.getExclusionMatcher()
	// Recursively add all non-pruned directories under the vault.
	var addErrs int
	var firstAddErr error
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if w.shouldPruneDir(path, d.Name(), matcher) {
				return filepath.SkipDir
			}
			// Don't discard the error: inotify can be exhausted or restricted
			// (notably in unprivileged LXC containers), and a silent failure
			// leaves clients without live updates for no apparent reason. (#179)
			if addErr := fsw.Add(path); addErr != nil {
				addErrs++
				if firstAddErr == nil {
					firstAddErr = addErr
				}
			}
			info, _ := d.Info()
			w.trackDir(path, info)
		}
		return nil
	})
	if addErrs > 0 {
		log.Printf("watcher: could not watch %d director(ies) (first error: %v); live updates may be incomplete — set ZENNOTES_DISABLE_WATCHER=1 if this environment restricts inotify (e.g. unprivileged LXC)", addErrs, firstAddErr)
	}
	go w.loop()
	return w, nil
}

// Disabled returns a watcher that does no filesystem watching. It still
// supports Subscribe/Close so the rest of the server can treat it like a real
// watcher; it simply never emits change events. Used where inotify is
// unavailable or explicitly turned off — notably unprivileged LXC containers,
// where inotify operations can wedge the process (unkillable, bind-mount
// locked) instead of returning an error. (#179)
func Disabled(root string) *Watcher {
	w := &Watcher{
		root:   root,
		fs:     nil,
		subs:   map[chan vault.ChangeEvent]struct{}{},
		stopCh: make(chan struct{}),
		dirs:   map[string]struct{}{},
	}
	go w.loop()
	return w
}

// StartOrDisabled starts a real watcher, or falls back to a no-op watcher when
// watching is turned off (disable) or unavailable. It never returns an error,
// so the server can always serve the vault even where inotify is restricted. (#179)
func StartOrDisabled(root string, disable bool) *Watcher {
	if disable {
		log.Printf("watcher: disabled via ZENNOTES_DISABLE_WATCHER; live updates are off")
		return Disabled(root)
	}
	w, err := Start(root)
	if err != nil {
		log.Printf("watcher: unavailable (%v); continuing without live updates — set ZENNOTES_DISABLE_WATCHER=1 to disable watching explicitly", err)
		return Disabled(root)
	}
	return w
}

// Active reports whether this watcher really watches the filesystem. The
// Disabled fallback (inotify unavailable or explicitly off, #179) has no
// fsnotify handle and never emits an event; capabilities must not promise
// live updates it cannot deliver, or clients skip polling AND never hear
// about changes.
func (w *Watcher) Active() bool {
	return w != nil && w.fs != nil
}

func (w *Watcher) Subscribe() (<-chan vault.ChangeEvent, func()) {
	ch := make(chan vault.ChangeEvent, 64)
	w.mu.Lock()
	w.subs[ch] = struct{}{}
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		if _, ok := w.subs[ch]; ok {
			delete(w.subs, ch)
			close(ch)
		}
		w.mu.Unlock()
	}
}

func (w *Watcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	gw := w.gitWatcher
	w.gitWatcher = nil
	close(w.stopCh)
	for ch := range w.subs {
		delete(w.subs, ch)
		close(ch)
	}
	for ch := range w.watchSubs {
		delete(w.watchSubs, ch)
		close(ch)
	}
	w.mu.Unlock()
	if gw != nil {
		gw.close()
	}
	if w.fs != nil {
		_ = w.fs.Close()
	}
}

func (w *Watcher) loop() {
	// A disabled (no-op) watcher has no fsnotify handle — just block until close.
	if w.fs == nil {
		<-w.stopCh
		return
	}
	for {
		select {
		case <-w.stopCh:
			return
		case err, ok := <-w.fs.Errors:
			if !ok {
				return
			}
			log.Printf("watcher error: %v", err)
		case ev, ok := <-w.fs.Events:
			if !ok {
				return
			}
			w.handle(ev)
		}
	}
}

func (w *Watcher) relativePath(absPath string) string {
	rel, err := filepath.Rel(w.root, absPath)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

func (w *Watcher) isVaultSettingsPath(absPath string) bool {
	return w.relativePath(absPath) == vaultSettingsFilePath
}

func (w *Watcher) commentsNotePath(absPath string) (string, bool) {
	rel := w.relativePath(absPath)
	if !strings.HasPrefix(rel, noteCommentsPrefix) || !strings.HasSuffix(rel, noteCommentsSuffix) {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(rel, noteCommentsPrefix), noteCommentsSuffix), true
}

// templatePath reports whether the path is a custom template: a `.md` file
// directly inside .zennotes/templates/, the flat directory the template
// routes serve. Dotfiles and nested paths are not templates there either.
func (w *Watcher) templatePath(absPath string) (string, bool) {
	rel := w.relativePath(absPath)
	if !strings.HasPrefix(rel, templatesPrefix) {
		return "", false
	}
	name := strings.TrimPrefix(rel, templatesPrefix)
	if name == "" || strings.Contains(name, "/") || strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".md") {
		return "", false
	}
	return rel, true
}

// watchSubdirs adds the directories already inside a directory that just
// appeared. A tree that arrives in one go (mkdir -p, or a template write
// creating .zennotes/templates/ in a vault that had no .zennotes/ yet) raises
// one Create for the top; its children were created before that watch
// existed, so without this walk they would stay unwatched until a restart.
func (w *Watcher) watchSubdirs(dir string) {
	matcher := w.getExclusionMatcher()
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == dir || !d.IsDir() {
			return nil
		}
		if w.shouldPruneDir(path, d.Name(), matcher) {
			return filepath.SkipDir
		}
		if _, ok := w.dirs[path]; ok {
			return nil
		}
		if addErr := w.fs.Add(path); addErr != nil {
			log.Printf("watcher: cannot watch new directory %s: %v", path, addErr)
		}
		info, _ := d.Info()
		w.trackDir(path, info)
		w.broadcastFolder(path, "add")
		return nil
	})
}

func (w *Watcher) reconcileWatches() {
	if w.fs == nil {
		return
	}
	matcher := w.getExclusionMatcher()
	for dir := range w.dirs {
		if dir == w.root {
			continue
		}
		if w.shouldPruneDir(dir, filepath.Base(dir), matcher) {
			if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() && !w.sameFileTrackedElsewhere(dir) {
				_ = w.fs.Remove(dir)
			}
			w.untrackDir(dir)
		}
	}
	_ = filepath.WalkDir(w.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if w.shouldPruneDir(path, d.Name(), matcher) {
			return filepath.SkipDir
		}
		if _, ok := w.dirs[path]; ok {
			return nil
		}
		if addErr := w.fs.Add(path); addErr != nil {
			log.Printf("watcher: cannot watch directory %s: %v", path, addErr)
		}
		info, _ := d.Info()
		w.trackDir(path, info)
		return nil
	})
}

// ObserveBundleChanges attaches the bundle index consumer before its initial scan.
// The callback must only enqueue work and must not call back into Watcher.
func (w *Watcher) ObserveBundleChanges(callback func(path, kind string)) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.bundleObserver = callback
	return w.stopCh
}

func (w *Watcher) bundleChange(path, kind string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed && w.bundleObserver != nil {
		w.bundleObserver(path, kind)
	}
}

func (w *Watcher) vaultSettingsChanged(kind string) {
	if w.reloadFolderPaths() {
		w.reconcileWatches()
	}
	w.bundleChange(vaultSettingsFilePath, "settings")
	w.broadcast(vault.ChangeEvent{
		Kind:   kind,
		Path:   vaultSettingsFilePath,
		Folder: vault.FolderInbox,
		Scope:  "vault-settings",
	})
}

func (w *Watcher) handle(ev fsnotify.Event) {
	relPosix := w.relativePath(ev.Name)
	if vault.IsBundlePrivatePath(relPosix) {
		return
	}
	base := filepath.Base(ev.Name)
	// The scratch file every atomic write renames from. Its create/write/rename
	// burst is not a vault change, and since the name does not end in .md a
	// client would answer each one by re-listing the whole asset tree.
	if vault.IsAtomicWriteTempPath(ev.Name) {
		return
	}
	if strings.HasPrefix(base, ".") && !w.isVaultSettingsPath(ev.Name) && base != internalVaultDir {
		return
	}
	info, statErr := os.Stat(ev.Name)
	if statErr == nil && info.IsDir() {
		if ev.Op&fsnotify.Create != 0 {
			if w.shouldPruneDir(ev.Name, base, w.getExclusionMatcher()) {
				return
			}
			if err := w.fs.Add(ev.Name); err != nil {
				log.Printf("watcher: cannot watch new directory %s: %v", ev.Name, err)
			}
			w.trackDir(ev.Name, info)
			if relPosix == internalVaultDir {
				// A first write can create vault.json before we attach this
				// directory watch. Reconcile it after Add: earlier writes are
				// visible on disk, and later writes produce their own events.
				if st, err := os.Stat(filepath.Join(w.root, vaultSettingsFilePath)); err == nil && st.Mode().IsRegular() {
					w.vaultSettingsChanged("add")
				}
			} else {
				// Empty directories produce no note event of their own.
				w.broadcastFolder(ev.Name, "add")
			}
			w.watchSubdirs(ev.Name)
		}
		return
	}
	// A removed/renamed path we had tracked as a directory. We can't os.Stat
	// it anymore, so the tracking set is what tells us it was a folder.
	if statErr != nil {
		if _, ok := w.dirs[ev.Name]; ok {
			prefix := ev.Name + string(filepath.Separator)
			for child := range w.dirs {
				if strings.HasPrefix(child, prefix) {
					if !w.sameFileTrackedElsewhere(child) {
						_ = w.fs.Remove(child)
					}
					w.untrackDir(child)
				}
			}
			w.untrackDir(ev.Name)
			if relPosix == internalVaultDir {
				w.vaultSettingsChanged("unlink")
			} else {
				w.broadcastFolder(ev.Name, "unlink")
			}
			return
		}
	}
	if relPosix == "" {
		return
	}
	if relPosix == vaultSettingsFilePath {
		if kind := eventKind(ev, statErr == nil); kind != "" {
			w.vaultSettingsChanged(kind)
		}
		return
	}
	if base == "zenbundle.json" && eventKind(ev, statErr == nil) != "" {
		w.bundleChange(relPosix, "manifest")
	}
	if notePath, ok := w.commentsNotePath(ev.Name); ok {
		kind := eventKind(ev, statErr == nil)
		if kind == "" {
			return
		}
		folder, ok := vault.FolderForRelativePathWithSettings(notePath, w.getFolderPaths())
		if !ok {
			folder = vault.FolderInbox
		}
		w.broadcast(vault.ChangeEvent{
			Kind:   kind,
			Path:   notePath,
			Folder: folder,
			Scope:  "comments",
		})
		return
	}
	if templatePath, ok := w.templatePath(ev.Name); ok {
		kind := eventKind(ev, statErr == nil)
		if kind == "" {
			return
		}
		// A template is not a note: its own scope keeps clients from
		// re-listing the note tree and rescanning tasks for every save.
		w.broadcast(vault.ChangeEvent{
			Kind:   kind,
			Path:   templatePath,
			Folder: vault.FolderInbox,
			Scope:  "templates",
		})
		return
	}
	if strings.HasPrefix(relPosix, ".") || strings.Contains(relPosix, "/.") {
		return
	}
	folder, ok := vault.FolderForRelativePathWithSettings(relPosix, w.getFolderPaths())
	if !ok {
		if relPosix == vault.AssetsDir ||
			strings.HasPrefix(relPosix, vault.AssetsDir+"/") ||
			relPosix == vault.PrimaryAttachmentsDir ||
			strings.HasPrefix(relPosix, vault.PrimaryAttachmentsDir+"/") ||
			relPosix == "_assets" ||
			strings.HasPrefix(relPosix, "_assets/") {
			folder = vault.FolderInbox
		} else {
			return
		}
	}

	kind := eventKind(ev, statErr == nil)
	if kind == "" {
		return
	}

	change := vault.ChangeEvent{
		Kind:   kind,
		Path:   relPosix,
		Folder: folder,
	}

	w.broadcast(change)
	if isPipelineInstancePath(relPosix) {
		w.broadcast(vault.ChangeEvent{
			Kind:   kind,
			Path:   relPosix,
			Folder: folder,
			Scope:  "pipelines",
		})
	}
}

func isPipelineInstancePath(relPosix string) bool {
	if !strings.HasPrefix(relPosix, "pipelines/") {
		return false
	}
	rest := relPosix[len("pipelines/"):]
	if rest == "" || strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".md") {
		return false
	}
	return rest != "index.md" && rest != "log.md" && rest != "README.md"
}

// exists says whether the path was still on disk when the event was handled,
// which is what separates a deleted note from a replaced one.
func eventKind(ev fsnotify.Event, exists bool) string {
	switch {
	case ev.Op&fsnotify.Create != 0:
		return "add"
	case ev.Op&fsnotify.Write != 0:
		return "change"
	case ev.Op&fsnotify.Remove != 0, ev.Op&fsnotify.Rename != 0:
		// A rename into place, which is what every atomic save is, drops the
		// old directory entry while the replacement is already sitting there.
		// The kqueue backend (a server hosted on macOS) reports that as a
		// delete of the note itself, and a client told its open note was
		// deleted closes the tab. A path that still exists was replaced.
		if exists {
			return "add"
		}
		return "unlink"
	default:
		return ""
	}
}

func (w *Watcher) broadcastFolder(absPath, kind string) {
	rel := w.relativePath(absPath)
	if rel == "" || vault.IsBundlePrivatePath(rel) {
		return
	}
	w.bundleChange(rel, "folder")
	folder, ok := vault.FolderForRelativePathWithSettings(rel, w.getFolderPaths())
	if !ok {
		return
	}
	w.broadcast(vault.ChangeEvent{
		Kind:   kind,
		Path:   rel,
		Folder: folder,
		Scope:  "folder",
	})
	if rel == "pipelines" {
		w.broadcast(vault.ChangeEvent{
			Kind:   kind,
			Path:   rel,
			Folder: folder,
			Scope:  "pipelines",
		})
	}
}

func (w *Watcher) broadcast(change vault.ChangeEvent) {
	w.mu.Lock()
	if change.Scope != "vault-settings" && change.Scope != "templates" {
		excluded := false
		if w.exclusionMatcher != nil {
			excluded = w.exclusionMatcher.Excluded(change.Path)
		} else if len(w.excludedPaths) > 0 {
			excluded = vault.ExcludedPath(change.Path, w.excludedPaths)
		}
		if excluded {
			w.mu.Unlock()
			return
		}
	}
	for ch := range w.subs {
		select {
		case ch <- change:
		default:
		}
	}
	w.mu.Unlock()
}
