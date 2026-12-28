package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ZenNotes/znserver"
	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/pipeline"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/ZenNotes/znserver/internal/watcher"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// ProjectRegistry is deployment-owned, private instance data. Replace the file
// atomically; it is never written by browsing or by the HTTP directory API.
type ProjectRegistry struct {
	Schema           int                 `json:"schema"`
	Projects         []RegisteredProject `json:"projects"`
	MotherProjectID  string              `json:"mother_project_id,omitempty"`
	SingletonExports []string            `json:"singleton_exports,omitempty"`
}
type RegisteredProject struct {
	ProjectID   string `json:"project_id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	ProjectRoot string `json:"project_root"`
	Enabled     bool   `json:"enabled"`
}
type projectEntry struct {
	RegisteredProject
	rootInfo, vaultInfo fs.FileInfo
	eligibilityError    string
	runtime             *projectRuntime
}
type projectRuntime struct {
	server   *Server
	handler  http.Handler
	cancel   context.CancelFunc
	ctx      context.Context
	requests sync.WaitGroup // Add occurs only while the host mutex is held.
}
type singletonLease struct {
	identity    string
	instanceKey string
	ctx         context.Context
	cancel      context.CancelFunc
}
type multiProjectHost struct {
	singletons    map[string]singletonLease
	mu            sync.Mutex
	server        *Server
	registry      ProjectRegistry
	entries       map[string]*projectEntry
	brands        *vault.BrandCache
	raw           []byte
	registryError string
	closed        bool
	done          chan struct{}
	pollDone      chan struct{}
	retiring      sync.WaitGroup
	draining      map[string]chan struct{}
}

func canonicalHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(home)
}

func openOptionalGlobalVault(cfg config.Config) (*vault.Vault, *watcher.Watcher, error) {
	raw := strings.TrimSpace(cfg.GlobalVaultPath)
	if raw == "" {
		return nil, nil, nil
	}
	if !filepath.IsAbs(raw) {
		return nil, nil, errors.New("ZENNOTES_GLOBAL_VAULT_PATH must be an absolute path")
	}
	clean := filepath.Clean(raw)
	st, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, errors.New("global vault path could not be inspected")
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return nil, nil, errors.New("global vault path must be a physical directory, not a symlink")
	}
	physical, err := filepath.EvalSymlinks(clean)
	if err != nil || filepath.Clean(physical) != clean {
		return nil, nil, errors.New("global vault path must be canonical")
	}
	if home := canonicalHomeDir(); home != "" && physical == home {
		return nil, nil, errors.New("global vault path must not be the user home directory")
	}
	v, err := vault.OpenExisting(physical, vault.Options{
		FileMode:      cfg.VaultFileMode,
		DirMode:       cfg.VaultDirMode,
		MaxAssetBytes: cfg.MaxAssetBytes,
	})
	if err != nil {
		return nil, nil, errors.New("global vault could not be opened")
	}
	w := watcher.StartOrDisabled(v.Root(), cfg.DisableWatcher)
	if settings, err := v.GetSettings(); err == nil {
		w.SetFolderPaths(settings.SystemFolderPaths)
	}
	return v, w, nil
}

// NewMultiProject opens an optional global Vault mounted at "/" (never listed
// in /api/projects). Registered projects are opened independently after host
// authentication and registry checks.
func NewMultiProject(static fs.FS, cfg config.Config) (*Server, error) {
	if !cfg.MultiProject || cfg.ProjectsFile == "" || !filepath.IsAbs(cfg.ProjectsFile) {
		return nil, errors.New("multi-project mode requires an absolute ZENNOTES_PROJECTS_FILE")
	}
	globalVault, globalWatcher, err := openOptionalGlobalVault(cfg)
	if err != nil {
		return nil, err
	}
	s := New(globalVault, globalWatcher, static, cfg)
	h := &multiProjectHost{server: s, entries: map[string]*projectEntry{}, brands: vault.NewBrandCache(), draining: map[string]chan struct{}{}, singletons: map[string]singletonLease{}, done: make(chan struct{}), pollDone: make(chan struct{})}
	s.host = h
	if err := h.reload(); err != nil {
		if globalWatcher != nil {
			globalWatcher.Close()
		}
		if globalVault != nil {
			globalVault.Close()
		}
		s.extensions.close()
		return nil, err
	}
	go func() {
		defer close(h.pollDone)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-h.done:
				return
			case <-tick.C:
				_ = h.reload()
				h.checkRoots()
				_, _ = h.globalExtensions()
			}
		}
	}()
	return s, nil
}

func parseProjectRegistry(raw []byte) (ProjectRegistry, error) {
	var reg ProjectRegistry
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&reg); err != nil {
		return reg, errors.New("invalid project registry JSON or fields")
	}
	var extra any
	if d.Decode(&extra) != io.EOF || reg.Schema != 1 || reg.Projects == nil {
		return reg, errors.New("invalid project registry schema")
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if !extensionFields(fields, "schema", "projects", "mother_project_id", "singleton_exports") {
		return reg, errors.New("invalid project registry fields")
	}
	for _, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return reg, errors.New("null project registry field")
		}
	}
	var projectFields []map[string]json.RawMessage
	_ = json.Unmarshal(fields["projects"], &projectFields)
	for _, p := range projectFields {
		if !extensionFields(p, "project_id", "slug", "name", "project_root", "enabled") || len(p) != 5 {
			return reg, errors.New("invalid project registry entry fields")
		}
		for _, v := range p {
			if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				return reg, errors.New("null project registry entry field")
			}
		}
	}
	ids, slugs, roots := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range reg.Projects {
		if !validExtensionName(p.ProjectID) || !validExtensionName(p.Slug) || strings.TrimSpace(p.Name) == "" || !filepath.IsAbs(p.ProjectRoot) || filepath.Clean(p.ProjectRoot) != p.ProjectRoot {
			return reg, errors.New("invalid project identity, slug, name or canonical project_root")
		}
		if ids[p.ProjectID] || slugs[p.Slug] || roots[p.ProjectRoot] {
			return reg, errors.New("conflicting project ID, slug or physical root")
		}
		ids[p.ProjectID], slugs[p.Slug], roots[p.ProjectRoot] = true, true, true
		// Missing roots remain visible, unavailable directory entries. Existing aliases
		// must not acquire a second identity, even if the spelling differs.
		if physical, err := filepath.EvalSymlinks(p.ProjectRoot); err == nil && physical != p.ProjectRoot {
			return reg, errors.New("project_root must be canonical, not a symlink alias")
		}
	}
	if reg.MotherProjectID != "" {
		found := false
		for _, p := range reg.Projects {
			if p.ProjectID == reg.MotherProjectID && p.Enabled {
				found = true
			}
		}
		if !found {
			return reg, errors.New("mother project must be registered and enabled; revoke exports before removal")
		}
	}
	seen := map[string]bool{}
	for _, name := range reg.SingletonExports {
		if reg.MotherProjectID == "" || !validExtensionName(name) || seen[name] {
			return reg, errors.New("invalid singleton export selection")
		}
		seen[name] = true
	}
	return reg, nil
}

func (h *multiProjectHost) reload() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("host closed")
	}
	fail := func(err error) error { h.registryError = err.Error(); return err }
	// Read and apply under the same lock: an older pre-lock read must never
	// resurrect a registry snapshot after a later revocation was acknowledged.
	raw, err := os.ReadFile(h.server.currentConfig().ProjectsFile)
	if err != nil {
		return fail(errors.New("project registry unavailable"))
	}
	if bytes.Equal(raw, h.raw) {
		h.registryError = ""
		return nil
	}
	reg, err := parseProjectRegistry(raw)
	if err != nil {
		return fail(err)
	}
	// A mutable label is allowed; identity/slug/root are never silently retargeted.
	for _, p := range reg.Projects {
		for _, old := range h.entries {
			if (p.ProjectID == old.ProjectID || p.Slug == old.Slug || p.ProjectRoot == old.ProjectRoot) && (p.ProjectID != old.ProjectID || p.Slug != old.Slug || p.ProjectRoot != old.ProjectRoot) {
				return fail(errors.New("registered identity cannot be retargeted; explicitly unregister first"))
			}
		}
	}
	if len(h.registry.SingletonExports) > 0 && (reg.MotherProjectID != h.registry.MotherProjectID) {
		return fail(errors.New("revoke singleton exports before changing mother project"))
	}
	next := map[string]*projectEntry{}
	for _, p := range reg.Projects {
		e := h.entries[p.ProjectID]
		if e == nil {
			e = &projectEntry{RegisteredProject: p}
			e.rootInfo, _ = os.Stat(p.ProjectRoot)
			e.vaultInfo, _ = os.Lstat(filepath.Join(p.ProjectRoot, ".maxa"))
			if err := eligibleProject(p.ProjectRoot); err != nil {
				e.eligibilityError = err.Error()
				if len(h.raw) > 0 {
					return fail(errors.New("new project registration is unavailable or ineligible"))
				}
			}
		} else {
			copy := *e
			copy.RegisteredProject = p
			e = &copy
		}
		next[p.ProjectID] = e
	}
	// A configured cross-source collision rejects a live update. At initial
	// startup it remains an error entry, so unrelated projects can still run.
	if len(h.raw) > 0 {
		if err := h.validateExportUpdate(reg, next); err != nil {
			return fail(err)
		}
	}
	oldExports := h.registry.SingletonExports
	for id, e := range h.entries {
		if next[id] == nil || !next[id].Enabled {
			h.retireLocked(e)
			if next[id] != nil {
				next[id].runtime = nil
			}
		}
	}
	h.entries = next
	h.registry = reg
	h.raw = append([]byte(nil), raw...)
	h.registryError = ""
	if h.brands != nil {
		keep := make(map[string]bool, len(next))
		for _, e := range next {
			keep[filepath.Clean(filepath.Join(e.ProjectRoot, ".maxa"))] = true
		}
		h.brands.Prune(keep)
	}
	for _, name := range oldExports {
		if !containsName(reg.SingletonExports, name) {
			h.revokeSingletonLocked(name)
		}
	}
	return nil
}
func containsName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func projectAvailable(e *projectEntry) string {
	if !e.Enabled {
		return "project disabled"
	}
	if e.eligibilityError != "" {
		return e.eligibilityError
	}
	root, err := os.Stat(e.ProjectRoot)
	physical, physicalErr := filepath.EvalSymlinks(e.ProjectRoot)
	if err != nil || physicalErr != nil || physical != e.ProjectRoot || !root.IsDir() || e.rootInfo == nil || !os.SameFile(root, e.rootInfo) {
		return "project root unavailable or physical identity changed"
	}
	v, err := os.Lstat(filepath.Join(e.ProjectRoot, ".maxa"))
	if err != nil || !v.IsDir() || e.vaultInfo == nil || !os.SameFile(v, e.vaultInfo) {
		return "Vault unavailable or physical identity changed"
	}
	return ""
}
func (h *multiProjectHost) checkRoots() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range h.entries {
		if projectAvailable(e) != "" {
			h.retireLocked(e)
		}
	}
}
func (h *multiProjectHost) retireLocked(e *projectEntry) {
	rt := e.runtime
	if rt == nil {
		return
	}
	e.runtime = nil
	drained := make(chan struct{})
	h.draining[e.ProjectRoot] = drained
	rt.cancel() // closes subscriptions/proxies, not accepted finite Vault writes.
	h.server.extensions.revokePrefix("project\x00" + e.ProjectID + "\x00")
	h.retiring.Add(1)
	go func() {
		defer h.retiring.Done()
		defer close(drained)
		rt.requests.Wait()
		rt.server.Watcher.Close()
		rt.server.Vault.Close()
	}()
}
func (h *multiProjectHost) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.done)
	for name := range h.singletons {
		h.revokeSingletonLocked(name)
	}
	for _, e := range h.entries {
		h.retireLocked(e)
	}
	h.mu.Unlock()
	<-h.pollDone
	h.retiring.Wait()
	if h.server.Watcher != nil {
		h.server.Watcher.Close()
	}
	if h.server.Vault != nil {
		h.server.Vault.Close()
	}
}
func (h *multiProjectHost) openLocked(e *projectEntry) (*projectRuntime, error) {
	if e.runtime != nil {
		return e.runtime, nil
	}
	if done := h.draining[e.ProjectRoot]; done != nil {
		select {
		case <-done:
			delete(h.draining, e.ProjectRoot)
		default:
			return nil, errors.New("project runtime is draining accepted operations")
		}
	}
	if err := eligibleProject(e.ProjectRoot); err != nil {
		return nil, err
	}
	cfg := h.server.currentConfig()
	cfg.VaultPath = filepath.Join(e.ProjectRoot, ".maxa")
	v, err := vault.OpenExisting(cfg.VaultPath, vault.Options{FileMode: cfg.VaultFileMode, DirMode: cfg.VaultDirMode, MaxAssetBytes: cfg.MaxAssetBytes})
	if err != nil {
		return nil, errors.New("project Vault could not be opened")
	}
	w := watcher.StartOrDisabled(v.Root(), cfg.DisableWatcher)
	if settings, err := v.GetSettings(); err == nil {
		w.SetFolderPaths(settings.SystemFolderPaths)
	}
	// Reuse handlers, never switch their Vault. Security/session ownership stays
	// on the host; project handlers cannot rotate tokens or select a Vault.
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{runtimeCtx: ctx, Config: cfg, Vault: v, Watcher: w, Static: h.server.Static, sessions: h.server.sessions, loginLimiter: h.server.loginLimiter, wsRejectLimiter: h.server.wsRejectLimiter, extensions: h.server.extensions, supervisor: h.server.supervisor, host: h, projectID: e.ProjectID, projectSlug: e.Slug, projectRoot: e.ProjectRoot, routeBase: cfg.BasePath + "/p/" + e.Slug}
	watchLinkIndex(v, w)
	s.bundles = startBundleIndex(v, w)
	inner := chi.NewRouter()
	inner.Route("/api", func(r chi.Router) {
		r.Get("/healthz", s.healthz)
		r.Get("/version", s.version)
		r.Get("/capabilities", s.capabilities)
		r.Get("/platform", s.platform)
		r.Get("/session", h.server.sessionStatus)
		r.Get("/workspace", s.workspaceInfo)
		s.registerBundleRoutes(r)
		s.registerProtectedRoutes(r)
	})
	inner.NotFound(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, s.routeBase+"/api/") || s.Static == nil {
			http.NotFound(w, r)
			return
		}
		s.serveStatic(w, r)
	})
	rt := &projectRuntime{server: s, handler: inner, ctx: ctx, cancel: cancel}
	e.runtime = rt
	return rt, nil
}

// Project HTML and shared bundle assets are public login shells. Resolving
// their context must never initialize the project's Vault/Watcher before auth.
func (s *Server) serveProjectEntry(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	prefix := s.Config.BasePath + "/p/" + slug
	path := strings.TrimPrefix(r.URL.Path, prefix)
	if path == "/preview" || strings.HasPrefix(path, "/preview/") {
		s.serveProjectBundlePreview(w, r, slug, prefix)
		return
	}
	if path == "/api" || strings.HasPrefix(path, "/api/") || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		s.requireAuth(http.HandlerFunc(s.serveProject)).ServeHTTP(w, r)
		return
	}
	_ = s.host.reload()
	s.host.mu.Lock()
	var id string
	for _, e := range s.host.entries {
		if e.Slug == slug {
			id = e.ProjectID
			break
		}
	}
	s.host.mu.Unlock()
	if id == "" || s.Static == nil {
		http.NotFound(w, r)
		return
	}
	if path == "" {
		u := *r.URL
		u.Path += "/"
		http.Redirect(w, r, u.String(), http.StatusPermanentRedirect)
		return
	}
	shell := &Server{Config: s.currentConfig(), Static: s.Static, host: s.host, projectID: id, routeBase: prefix}
	shell.serveStatic(w, r)
}

func (s *Server) serveProject(w http.ResponseWriter, r *http.Request) {
	h := s.host
	_ = h.reload()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		http.Error(w, "host closed", 503)
		return
	}
	slug := chi.URLParam(r, "slug")
	var e *projectEntry
	for _, candidate := range h.entries {
		if candidate.Slug == slug {
			e = candidate
			break
		}
	}
	if e == nil {
		h.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if reason := projectAvailable(e); reason != "" {
		h.retireLocked(e)
		h.mu.Unlock()
		http.Error(w, reason, 503)
		return
	}
	rt, err := h.openLocked(e)
	if err != nil {
		h.mu.Unlock()
		http.Error(w, err.Error(), 503)
		return
	}
	rt.requests.Add(1)
	h.mu.Unlock()
	defer rt.requests.Done()
	// chi Mount preserves URL.Path but passes a stripped route path. Here the
	// child is selected dynamically, so supply its own route context explicitly.
	clone := r.Clone(r.Context())
	prefix := rt.server.routeBase
	rc := chi.NewRouteContext()
	rc.RoutePath = strings.TrimPrefix(r.URL.Path, prefix)
	if rc.RoutePath == "" {
		rc.RoutePath = "/"
	}
	clone = clone.WithContext(context.WithValue(clone.Context(), chi.RouteCtxKey, rc))
	if strings.HasSuffix(r.URL.Path, "/watch") || strings.HasSuffix(r.URL.Path, "/comments/pending") {
		ctx, cancel := context.WithCancel(clone.Context())
		stop := context.AfterFunc(rt.ctx, cancel)
		defer stop()
		defer cancel()
		clone = clone.WithContext(ctx)
	}
	rt.handler.ServeHTTP(w, clone)
}
func (s *Server) projects(w http.ResponseWriter, r *http.Request) {
	_ = s.host.reload()
	type projectSnapshot struct {
		projectID   string
		slug        string
		name        string
		projectRoot string
		enabled     bool
		reason      string
	}
	s.host.mu.Lock()
	snaps := make([]projectSnapshot, 0, len(s.host.entries))
	for _, e := range s.host.entries {
		snaps = append(snaps, projectSnapshot{
			projectID:   e.ProjectID,
			slug:        e.Slug,
			name:        e.Name,
			projectRoot: e.ProjectRoot,
			enabled:     e.Enabled,
			reason:      projectAvailable(e),
		})
	}
	regErr := s.host.registryError
	s.host.mu.Unlock()

	basePath := s.currentConfig().BasePath
	out := make([]map[string]any, 0, len(snaps))
	for _, snap := range snaps {
		var brand vault.ProjectBrand
		if snap.enabled && snap.reason == "" {
			brand = s.host.brandForRoot(filepath.Join(snap.projectRoot, ".maxa"))
		}
		p := map[string]any{
			"project_id":  snap.projectID,
			"slug":        snap.slug,
			"name":        snap.name,
			"alias":       nullableString(brand.Alias),
			"icon_url":    hostBrandAssetURL(basePath, snap.slug, vault.BrandKindIcon, brand.Icon),
			"preview_url": hostBrandAssetURL(basePath, snap.slug, vault.BrandKindPreview, brand.Preview),
			"enabled":     snap.enabled,
			"available":   snap.reason == "",
			"url":         basePath + "/p/" + snap.slug + "/",
		}
		if snap.reason != "" {
			p["error"] = snap.reason
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["slug"].(string) < out[j]["slug"].(string) })
	w.Header().Set("Cache-Control", "no-store")
	result := map[string]any{"projects": out}
	if regErr != "" {
		result["registry_error"] = regErr
	}
	writeJSON(w, 200, result)
}
func vaultHasPipelines(v *vault.Vault) bool {
	if v == nil {
		return false
	}
	pipelinesDir, err := vault.SafeJoin(v.Root(), "pipelines")
	if err != nil || !isRealDirNoSymlink(pipelinesDir) {
		return false
	}
	entries, err := os.ReadDir(pipelinesDir)
	if err != nil {
		return false
	}
	ignored := map[string]bool{"index.md": true, "log.md": true, "README.md": true}
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || de.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(name, ".md") || ignored[name] {
			continue
		}
		slug := strings.TrimSuffix(name, ".md")
		if pipeline.ValidateSlug(slug) != nil {
			continue
		}
		rel := "pipelines/" + name
		if v.IsExcluded(rel) {
			continue
		}
		if abs, jerr := vault.SafeJoin(v.Root(), rel); jerr == nil && isRegularFileNoSymlink(abs) {
			return true
		}
	}
	return false
}

func (s *Server) workspaceInfo(w http.ResponseWriter, r *http.Request) {
	basePath := s.currentConfig().BasePath
	hasPipelines := vaultHasPipelines(s.currentVault())
	if s.host == nil {
		result := map[string]any{
			"mode":            "single-project",
			"scope":           "project",
			"deployment_base": basePath,
			"api_base":        s.workspaceBase() + "/api",
			"has_pipelines":   hasPipelines,
		}
		if v := s.currentVault(); v != nil {
			brand := s.vaultBrand(v.Root())
			name := brand.Name
			if name == "" {
				name = filepath.Base(v.Root())
				if name == ".maxa" {
					name = filepath.Base(filepath.Dir(v.Root()))
				}
			}
			prefix := s.workspaceBase() + "/api/maxa/brand"
			result["project"] = map[string]any{
				"name":        name,
				"alias":       nullableString(brand.Alias),
				"icon_url":    singleBrandAssetURL(prefix, vault.BrandKindIcon, brand.Icon),
				"preview_url": singleBrandAssetURL(prefix, vault.BrandKindPreview, brand.Preview),
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, result)
		return
	}
	scope := "global"
	if s.projectID != "" {
		scope = "project"
	}
	result := map[string]any{
		"mode":            "multi-project",
		"scope":           scope,
		"deployment_base": basePath,
		"api_base":        s.workspaceBase() + "/api",
		"has_pipelines":   hasPipelines,
	}
	if s.projectID == "" {
		result["has_global_vault"] = s.currentVault() != nil
	}
	if s.projectID != "" {
		s.host.mu.Lock()
		var projectID, slug, name, projectRoot string
		var ok, avail bool
		if e := s.host.entries[s.projectID]; e != nil {
			ok = true
			projectID, slug, name, projectRoot = e.ProjectID, e.Slug, e.Name, e.ProjectRoot
			avail = e.Enabled && projectAvailable(e) == ""
		}
		s.host.mu.Unlock()
		if ok {
			var brand vault.ProjectBrand
			if avail {
				brand = s.host.brandForRoot(filepath.Join(projectRoot, ".maxa"))
			}
			result["project"] = map[string]any{
				"project_id":  projectID,
				"slug":        slug,
				"name":        name,
				"alias":       nullableString(brand.Alias),
				"icon_url":    hostBrandAssetURL(basePath, slug, vault.BrandKindIcon, brand.Icon),
				"preview_url": hostBrandAssetURL(basePath, slug, vault.BrandKindPreview, brand.Preview),
				"url":         s.routeBase + "/",
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, result)
}
func (s *Server) workspaceBase() string {
	if s.routeBase != "" {
		return s.routeBase
	}
	return s.currentConfig().BasePath
}
func (s *Server) multiProjectRouter() http.Handler {
	inner := chi.NewRouter()
	inner.Route("/api", func(r chi.Router) {
		r.Get("/healthz", s.healthz)
		r.Get("/version", s.version)
		r.Post("/session/login", s.sessionLogin)
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Get("/session", s.sessionStatus)
			r.Post("/session/logout", s.sessionLogout)
			r.Post("/session/rotate-token", s.sessionRotateToken)
			r.Get("/projects", s.projects)
			r.Get("/projects/{slug}/brand/{kind}", s.hostProjectBrandAsset)
			r.Head("/projects/{slug}/brand/{kind}", s.hostProjectBrandAsset)
			r.Get("/workspace", s.workspaceInfo)
			r.Get("/platform", s.platform)
			r.Get("/capabilities", s.hostCapabilities)
			r.Get("/maxa/schedule/availability", s.maxaGetAvailability)
			r.Put("/maxa/schedule/availability", s.maxaPutAvailability)
			r.HandleFunc("/maxa/supervisor", s.supervisorProxy)
			r.HandleFunc("/maxa/supervisor/*", s.supervisorProxy)
			r.Get("/ext", s.listExtensions)
			r.Get("/ext/{name}/web/*", s.extensionStatic)
			r.HandleFunc("/ext/{name}/svc/*", s.extensionProxy)
			r.Get("/preferences", s.getPreferences)
			r.Patch("/preferences", s.patchPreferences)
			r.Get("/watch", s.watchWS)
			if s.currentVault() != nil {
				r.Post("/maxa/schedule/events", s.maxaCreateScheduleEvent)
				r.Patch("/maxa/schedule/events/{id}", s.maxaPatchScheduleEvent)
				r.Delete("/maxa/schedule/events/{id}", s.maxaDeleteScheduleEvent)
				s.registerVaultRoutes(r)
			}
		})
	})
	inner.HandleFunc("/p/{slug}/*", s.serveProjectEntry)
	inner.HandleFunc("/p/{slug}", s.serveProjectEntry)
	// Never return a shell for an unknown API/project route. Existing single-
	// project service workers are not suitable for the global/project namespaces.
	inner.NotFound(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, s.Config.BasePath)
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/p/") || s.Static == nil {
			http.NotFound(w, r)
			return
		}
		s.serveStatic(w, r)
	})
	outer := chi.NewRouter()
	outer.Use(middleware.RequestID, s.securityHeadersMiddleware, s.corsMiddleware, middleware.Recoverer, s.gzipMiddleware)
	if s.Config.BasePath != "" {
		outer.Mount(s.Config.BasePath, inner)
	} else {
		outer.Mount("/", inner)
	}
	return outer
}
func (s *Server) hostCapabilities(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"version": znserver.Version(), "multiProject": true, "hasGlobalVault": s.currentVault() != nil, "supportsProjectRegistry": true, "supportsSingletonExtensions": true, "supportsSessionLogin": true, "authRequired": strings.TrimSpace(s.currentConfig().AuthToken) != "", "supportsVaultSelection": false, "supportsDirectoryBrowsing": false, "supportsSupervisor": s.supportsSupervisor()})
}

// Match ProjectAdmin's fail-closed checkout boundary without importing its
// machine-local state, credentials or Python runtime.
func eligibleProject(root string) error {
	physical, err := filepath.EvalSymlinks(root)
	if err != nil || physical != root {
		return errors.New("project root unavailable or not canonical")
	}
	if home := canonicalHomeDir(); home != "" && physical == home {
		return errors.New("home directory cannot be registered as a project")
	}
	if globalEnv := strings.TrimSpace(os.Getenv("ZENNOTES_GLOBAL_VAULT_PATH")); globalEnv != "" {
		if realGlobal, gErr := filepath.EvalSymlinks(filepath.Clean(globalEnv)); gErr == nil && physical == realGlobal {
			return errors.New("global vault cannot be registered as a project")
		}
	} else if home := canonicalHomeDir(); home != "" && physical == filepath.Join(home, ".maxa") {
		return errors.New("global vault cannot be registered as a project")
	}
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return errors.New("project root unavailable")
	}
	st, err = os.Lstat(filepath.Join(root, ".maxa"))
	if err != nil || !st.IsDir() {
		return errors.New("project requires an existing physical .maxa directory")
	}
	git := func(args ...string) (string, string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
		for _, value := range os.Environ() {
			key, _, _ := strings.Cut(value, "=")
			if !strings.HasPrefix(key, "GIT_") && key != "LC_ALL" {
				cmd.Env = append(cmd.Env, value)
			}
		}
		cmd.Env = append(cmd.Env, "LC_ALL=C", "GIT_DISCOVERY_ACROSS_FILESYSTEM=1", "GIT_OPTIONAL_LOCKS=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		return strings.TrimSuffix(string(out), "\n"), strings.TrimSpace(stderr.String()), err
	}
	bare, stderr, err := git("rev-parse", "--is-bare-repository")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 128 && stderr == "fatal: not a git repository (or any of the parent directories): .git" {
			for p := root; ; p = filepath.Dir(p) {
				if _, err := os.Lstat(filepath.Join(p, ".git")); !os.IsNotExist(err) {
					return errors.New("checkout ownership unresolved")
				}
				if _, err := os.Stat(filepath.Join(p, "HEAD")); err == nil {
					if st, err := os.Stat(filepath.Join(p, "objects")); err == nil && st.IsDir() {
						return errors.New("checkout ownership unresolved")
					}
				}
				if filepath.Dir(p) == p {
					break
				}
			}
			return nil
		}
		return errors.New("checkout ownership unresolved")
	}
	if bare != "false" {
		return errors.New("bare repository is not an eligible project")
	}
	gd, _, ge := git("rev-parse", "--path-format=absolute", "--git-dir")
	common, _, ce := git("rev-parse", "--path-format=absolute", "--git-common-dir")
	gd, gr := filepath.EvalSymlinks(gd)
	common, cr := filepath.EvalSymlinks(common)
	if ge != nil || ce != nil || gr != nil || cr != nil {
		return errors.New("checkout ownership unresolved")
	}
	if gd != common {
		return errors.New("linked Worktrees cannot be registered")
	}
	topology, _, te := git("worktree", "list", "--porcelain", "-z")
	top, _, pe := git("rev-parse", "--show-toplevel")
	if te != nil || pe != nil || !strings.Contains(topology, "worktree "+top+"\x00") {
		return errors.New("checkout topology unresolved")
	}
	return nil
}

// Workspace context is data, never executable inline JS. The frontend can keep
// host auth/shared assets separate from its immutable project API prefix.
func injectWorkspaceHints(body []byte, deployment, workspace, projectID string) []byte {
	hints := `<meta name="zn-mode" content="multi-project"><meta name="zn-deployment-base" content="` + htmlAttrEscape(deployment) + `"><meta name="zn-workspace-base" content="` + htmlAttrEscape(workspace) + `"><meta name="zn-project-id" content="` + htmlAttrEscape(projectID) + `">`
	if i := indexOfFold(body, []byte("</head>")); i >= 0 {
		out := append([]byte{}, body[:i]...)
		out = append(out, []byte(hints)...)
		return append(out, body[i:]...)
	}
	return append([]byte(hints), body...)
}

func (h *multiProjectHost) revokeSingletonLocked(name string) {
	if lease, ok := h.singletons[name]; ok {
		lease.cancel()
		delete(h.singletons, name)
		if lease.instanceKey != "" {
			h.server.extensions.revoke(lease.instanceKey)
		}
	}
	h.server.extensions.revoke("singleton\x00" + name)
	h.server.extensions.revoke("global_vault\x00" + name)
}
