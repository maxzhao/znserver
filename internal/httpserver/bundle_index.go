package httpserver

import (
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/ZenNotes/znserver/internal/watcher"
)

type bundleIndexEntry struct {
	Manifest string `json:"manifest"`
	Title    any    `json:"title"`
	Entry    any    `json:"entry"`
	Valid    bool   `json:"valid"`
	Error    any    `json:"error"`
}
type bundleIndex struct {
	v       *vault.Vault
	mu      sync.RWMutex
	status  string
	entries []bundleIndexEntry
	// Candidates include excluded paths so a visibility change needs no new scan.
	candidates map[string]bundleIndexEntry
	pendingMu  sync.Mutex
	pending    map[string]string
	wake       chan struct{}
}

func startBundleIndex(v *vault.Vault, w *watcher.Watcher) *bundleIndex {
	if v == nil {
		return nil
	}
	x := &bundleIndex{v: v, status: "loading", entries: []bundleIndexEntry{}, candidates: make(map[string]bundleIndexEntry), pending: make(map[string]string), wake: make(chan struct{}, 1)}
	var done <-chan struct{}
	if w != nil {
		done = w.ObserveBundleChanges(x.enqueue)
	}
	go x.run(done)
	return x
}
func (x *bundleIndex) enqueue(p, kind string) {
	if kind != "settings" && !bundlePath(p) {
		return
	}
	x.pendingMu.Lock()
	x.pending[p] = kind
	x.pendingMu.Unlock()
	select {
	case x.wake <- struct{}{}:
	default:
	}
}
func (x *bundleIndex) collect(dir string) error {
	root := x.v.Root()
	start := filepath.Join(root, filepath.FromSlash(dir))
	return filepath.WalkDir(start, func(abs string, d fs.DirEntry, e error) error {
		if e != nil {
			if errors.Is(e, os.ErrNotExist) {
				return nil
			}
			return e
		}
		rel, e := filepath.Rel(root, abs)
		if e != nil {
			return e
		}
		rel = filepath.ToSlash(rel)
		if rel != "." && !bundlePath(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && d.Name() == bundleName {
			x.candidates[rel] = bundleIndexEntry{}
		}
		return nil
	})
}
func (x *bundleIndex) recheck(id string) {
	b, code := loadBundle(x.v, id, true)
	e := bundleIndexEntry{}
	if b != nil {
		e = bundleIndexEntry{Manifest: id, Title: b.Doc["title"], Entry: b.Doc["entry"], Valid: true}
	} else if code != "" {
		e = bundleIndexEntry{Manifest: id, Error: code}
	}
	x.candidates[id] = e
}
func (x *bundleIndex) publish(err error) {
	out := make([]bundleIndexEntry, 0, len(x.candidates))
	for _, e := range x.candidates {
		if e.Manifest != "" {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b bundleIndexEntry) int { return strings.Compare(a.Manifest, b.Manifest) })
	status := "ready"
	if err != nil {
		status = "error"
		log.Printf("bundle index: %v", err)
	}
	x.mu.Lock()
	x.status, x.entries = status, out
	x.mu.Unlock()
}
func (x *bundleIndex) run(done <-chan struct{}) {
	err := x.collect(".")
	for id := range x.candidates {
		x.recheck(id)
	}
	x.publish(err)
	if done == nil {
		return
	}
	for {
		select {
		case <-done:
			return
		case <-x.wake:
		}
		x.pendingMu.Lock()
		changes := x.pending
		x.pending = map[string]string{}
		x.pendingMu.Unlock()
		dirty := map[string]bool{}
		all := false
		for p, kind := range changes {
			switch kind {
			case "settings":
				all = true
			case "manifest":
				abs := filepath.Join(x.v.Root(), filepath.FromSlash(p))
				if st, e := os.Lstat(abs); e == nil && st.Mode().IsRegular() {
					x.candidates[p] = bundleIndexEntry{}
					dirty[p] = true
				} else {
					delete(x.candidates, p)
				}
				dir := path.Dir(p)
				if dir != "." {
					for id := range x.candidates {
						if strings.HasPrefix(id, dir+"/") {
							dirty[id] = true
						}
					}
				}
			case "folder":
				for id := range x.candidates {
					if strings.HasPrefix(id, p+"/") {
						delete(x.candidates, id)
					}
				}
				if e := x.collect(p); e != nil {
					err = e
				}
				for id := range x.candidates {
					if strings.HasPrefix(id, p+"/") {
						dirty[id] = true
					}
				}
			}
		}
		for id := range x.candidates {
			if all || dirty[id] {
				x.recheck(id)
			}
		}
		x.publish(err)
	}
}
func (s *Server) listBundles(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	x := s.bundles
	s.mu.RUnlock()
	if x == nil {
		writeJSON(w, 200, bundleObject{"status": "error", "bundles": []bundleIndexEntry{}})
		return
	}
	x.mu.RLock()
	status, entries := x.status, x.entries
	x.mu.RUnlock()
	writeJSON(w, 200, bundleObject{"status": status, "bundles": entries})
}
