package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ZenNotes/znserver"
	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/ZenNotes/znserver/internal/watcher"
	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// Per-request body envelope allowances applied on top of the
// configured note/asset size limits. They cover JSON keys + structural
// overhead (writeNote) and multipart boundaries + form fields
// (uploadAsset). Generous enough to never reject a payload that's
// within the configured limit.
const (
	jsonEnvelopeBytes      int64 = 64 << 10  // 64 KiB
	multipartOverheadBytes int64 = 256 << 10 // 256 KiB
)

type Server struct {
	runtimeCtx      context.Context
	host            *multiProjectHost
	projectID       string
	projectSlug     string
	projectRoot     string
	routeBase       string
	mu              sync.RWMutex
	Config          config.Config
	Vault           *vault.Vault
	Watcher         *watcher.Watcher
	Static          fs.FS // embedded web bundle, may be nil in dev
	sessions        *sessionStore
	loginLimiter    *attemptLimiter
	wsRejectLimiter *attemptLimiter
	loggedOrigins   sync.Map // origin -> struct{}; dedupes CORS-rejection logs
	extensions    *extensionSupervisor
	supervisor    *supervisorTransportPool
	preferencesMu sync.Mutex
	uiStateMu     sync.Mutex
	scheduleMu    sync.Mutex
	watchBus      watchBus
	bundles       *bundleIndex
	brands        *vault.BrandCache
}

func init() {
	// Go's builtin MIME table lacks web-font types, and static assets are served
	// with X-Content-Type-Options: nosniff, so register them explicitly. The web
	// bundle self-hosts Excalidraw's woff2 fonts under /excalidraw-assets/.
	_ = mime.AddExtensionType(".woff2", "font/woff2")
	_ = mime.AddExtensionType(".woff", "font/woff")
	_ = mime.AddExtensionType(".ttf", "font/ttf")
	_ = mime.AddExtensionType(".otf", "font/otf")
	if mime.TypeByExtension(".webmanifest") == "" {
		_ = mime.AddExtensionType(".webmanifest", "application/manifest+json")
	}
	if mime.TypeByExtension(".wasm") == "" {
		_ = mime.AddExtensionType(".wasm", "application/wasm")
	}
}

func New(v *vault.Vault, w *watcher.Watcher, static fs.FS, cfg config.Config) *Server {
	// Opt-in: persist browser sessions next to the host config so they survive a
	// restart. Off by default — an empty path keeps the store purely in-memory.
	sessionsPath := ""
	if cfg.PersistSessions {
		sessionsPath = config.SessionsPath()
	}
	server := &Server{
		extensions:      newExtensionSupervisor(),
		supervisor:      newSupervisorTransportPool(),
		Vault:           v,
		Watcher:         w,
		Static:          static,
		Config:          cfg,
		sessions:        newSessionStore(sessionsPath),
		loginLimiter:    newAttemptLimiter(10*time.Minute, 10),
		wsRejectLimiter: newAttemptLimiter(1*time.Minute, 20),
	}
	watchLinkIndex(v, w)
	if !cfg.MultiProject && v != nil && w != nil && w.Active() {
		targets := []watcher.GitTarget{{Path: "vault", Root: v.Root()}}
		if filepath.Base(v.Root()) == ".maxa" {
			targets = append(targets, watcher.GitTarget{Path: "code", Root: filepath.Dir(v.Root())})
		}
		w.StartGitWatch(targets...)
	}
	server.bridgeGitEvents(w)
	server.bundles = startBundleIndex(v, w)
	return server
}

func (s *Server) bridgeGitEvents(w *watcher.Watcher) {
	if w == nil || !w.Active() {
		return
	}
	gitCh, unsub := w.SubscribeWatch()
	go func() {
		defer unsub()
		for ev := range gitCh {
			s.watchBus.broadcast(ev)
		}
	}()
}

func (s *Server) currentVault() *vault.Vault {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Vault
}

func (s *Server) currentWatcher() *watcher.Watcher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Watcher
}

func (s *Server) currentConfig() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Config
}

func (s *Server) switchVaultRoot(nextPath string) (*vault.Vault, error) {
	cfg := s.currentConfig()
	nextVault, err := vault.New(nextPath, vault.Options{
		FileMode:      cfg.VaultFileMode,
		DirMode:       cfg.VaultDirMode,
		MaxAssetBytes: cfg.MaxAssetBytes,
	})
	if err != nil {
		return nil, err
	}
	// Non-fatal: a vault switch must not fail just because inotify is
	// unavailable; fall back to a no-op watcher in that case. (#179)
	nextWatcher := watcher.StartOrDisabled(nextVault.Root(), cfg.DisableWatcher)
	watchLinkIndex(nextVault, nextWatcher)
	if !cfg.MultiProject && nextWatcher.Active() {
		targets := []watcher.GitTarget{{Path: "vault", Root: nextVault.Root()}}
		if filepath.Base(nextVault.Root()) == ".maxa" {
			targets = append(targets, watcher.GitTarget{Path: "code", Root: filepath.Dir(nextVault.Root())})
		}
		nextWatcher.StartGitWatch(targets...)
	}
	s.bridgeGitEvents(nextWatcher)

	s.mu.Lock()
	prevWatcher := s.Watcher
	s.Vault = nextVault
	s.Watcher = nextWatcher
	s.bundles = startBundleIndex(nextVault, nextWatcher)
	s.Config.VaultPath = nextVault.Root()
	cfg = s.Config
	s.mu.Unlock()

	if prevWatcher != nil {
		prevWatcher.Close()
	}
	_ = config.SaveHost(cfg)
	return nextVault, nil
}

func (s *Server) Router() http.Handler {
	if s.host != nil && s.projectID == "" {
		return s.multiProjectRouter()
	}
	inner := chi.NewRouter()
	inner.HandleFunc("/preview/*", s.bundlePreview)
	inner.HandleFunc("/preview", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	inner.Route("/api", func(r chi.Router) {
		r.Get("/healthz", s.healthz)
		r.Get("/version", s.version)
		r.With(s.requireAuth).Get("/capabilities", s.capabilities)
		r.With(s.requireAuth).Get("/platform", s.platform)
		r.With(s.requireAuth).Get("/session", s.sessionStatus)
		r.Post("/session/login", s.sessionLogin)
		r.With(s.requireAuth).Post("/session/logout", s.sessionLogout)

		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Get("/workspace", s.workspaceInfo)
			s.registerBundleRoutes(r)
			s.registerProtectedRoutes(r)
		})
	})

	// Legacy root-level API compatibility. Keep this around so the web client
	// still works during partial restarts or when an older bundle is cached.
	inner.Get("/healthz", s.healthz)
	inner.Get("/version", s.version)
	inner.With(s.requireAuth).Get("/capabilities", s.capabilities)
	inner.With(s.requireAuth).Get("/platform", s.platform)
	inner.With(s.requireAuth).Get("/session", s.sessionStatus)
	inner.Post("/session/login", s.sessionLogin)
	inner.With(s.requireAuth).Post("/session/logout", s.sessionLogout)
	inner.Group(func(r chi.Router) {
		r.Use(s.requireAuth)
		r.Get("/workspace", s.workspaceInfo)
		s.registerProtectedRoutes(r)
	})

	// Static / PWA fallback.
	if s.Static != nil {
		inner.Get("/*", s.serveStatic)
	}

	outer := chi.NewRouter()
	outer.Use(middleware.RequestID)
	// Intentionally not using middleware.RealIP: it rewrites
	// r.RemoteAddr from X-Forwarded-For unconditionally, which would
	// let any client spoof the rate-limit and audit identity.
	// clientAddressKey() does trust-aware extraction instead.
	outer.Use(s.securityHeadersMiddleware)
	outer.Use(s.corsMiddleware)
	outer.Use(middleware.Recoverer)
	outer.Use(s.gzipMiddleware)

	basePath := s.currentConfig().BasePath
	if basePath != "" {
		outer.Mount(basePath, inner)
		return outer
	}
	outer.Mount("/", inner)
	return outer
}

func (s *Server) registerProtectedRoutes(r chi.Router) {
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
	s.registerVaultRoutes(r)
}

func (s *Server) registerVaultRoutes(r chi.Router) {
	r.Get("/maxa/activity-order", s.activityOrder)
	r.Put("/maxa/activity-order", s.activityOrder)
	r.Post("/maxa/activity-order", s.activityOrder)
	r.Get("/maxa/brand/{kind}", s.projectBrandAsset)
	r.Head("/maxa/brand/{kind}", s.projectBrandAsset)
	r.Get("/maxa/schedule", s.maxaSchedule)
	r.Get("/maxa/schedule/tasks", s.maxaScheduleTasks)
	r.Patch("/maxa/schedule/tasks/{tag}/{id}", s.maxaPatchScheduleTask)
	r.Patch("/maxa/schedule/meetings/{meeting_id}", s.maxaPatchScheduleMeeting)
	r.Get("/links/outgoing", s.linksOutgoing)
	r.Get("/links/backlinks", s.linksBacklinks)
	r.Get("/links/unresolved", s.linksUnresolved)
	r.Get("/links/orphans", s.linksOrphans)
	r.Get("/links/by-uri", s.linksByURI)
	r.Get("/maxa/links/by-uri", s.linksByURI)
	r.Get("/comments/pending", s.pendingComments)
	r.Post("/comments/mutate", s.mutateComment)
	r.Get("/translate/status", s.translationCacheStatus)
	r.Post("/translate", s.translate)
	r.Post("/canvas/create", s.createCanvas)
	if !s.Config.MultiProject {
		r.Get("/peers", s.peers)
		r.Post("/session/rotate-token", s.sessionRotateToken)
	}

	r.Get("/vault", s.vaultInfo)
	r.Get("/vault/settings", s.vaultSettings)
	r.Post("/vault/settings", s.setVaultSettings)
	r.Get("/vault/ui-state", s.getUIState)
	r.Put("/vault/ui-state", s.putUIState)
	r.Post("/vault/select", s.selectVault)
	if !s.Config.MultiProject {
		r.Get("/fs/browse", s.browseDirectories)
	}

	r.Get("/notes", s.listNotes)
	r.Get("/folders", s.listFolders)
	r.Get("/assets", s.listAssets)
	r.Get("/assets/query", s.queryAssets)
	r.Get("/assets/exists", s.assetsExists)
	r.Get("/assets/raw", s.rawAsset)
	r.Post("/assets/upload", s.uploadAsset)
	r.Post("/assets/rename", s.renameAsset)
	r.Post("/assets/move", s.moveAsset)
	r.Post("/assets/duplicate", s.duplicateAsset)
	r.Post("/assets/delete", s.deleteAsset)
	r.Get("/assets/deleted", s.listDeletedAssets)
	r.Post("/assets/restore", s.restoreDeletedAsset)
	r.Post("/assets/purge", s.purgeDeletedAsset)
	r.Post("/assets/empty-deleted", s.emptyDeletedAssets)

	r.Get("/notes/read", s.readNote)
	r.Get("/comments/read", s.readComments)
	r.Post("/comments/write", s.writeComments)
	r.Post("/notes/write", s.writeNote)
	r.Post("/notes/create", s.createNote)
	r.Post("/excalidraw/create", s.createExcalidraw)
	r.Post("/mermaid/create", s.createMermaid)
	r.Post("/notes/rename", s.renameNote)
	r.Post("/notes/delete", s.deleteNote)
	r.Post("/notes/trash", s.trashNote)
	r.Post("/notes/restore", s.restoreNote)
	r.Post("/notes/empty-trash", s.emptyTrash)
	r.Post("/notes/archive", s.archiveNote)
	r.Post("/notes/unarchive", s.unarchiveNote)
	r.Post("/notes/duplicate", s.duplicateNote)
	r.Post("/notes/move", s.moveNote)

	r.Post("/folders/create", s.createFolder)
	r.Post("/folders/rename", s.renameFolder)
	r.Post("/folders/delete", s.deleteFolder)
	r.Post("/folders/duplicate", s.duplicateFolder)

	r.Get("/templates", s.listTemplates)
	r.Get("/templates/read", s.readTemplate)
	r.Post("/templates/write", s.writeTemplate)
	r.Post("/templates/delete", s.deleteTemplate)

	r.Get("/search/capabilities", s.searchCapabilities)
	r.Get("/search/text", s.searchText)

	r.Get("/tasks", s.allTasks)
	r.Get("/tasks/for", s.tasksFor)

	r.Post("/demo/generate", s.demoGenerate)
	r.Post("/demo/remove", s.demoRemove)

	r.Get("/workflows", s.listWorkflows)
	r.Post("/workflows/write", s.writeWorkflow)
	r.Post("/workflows/delete", s.deleteWorkflow)
	r.Post("/workflows/apply", s.applyWorkflow)
	r.Post("/workflows/undo", s.undoWorkflowRun)
	r.Get("/workflows/runs", s.listWorkflowRuns)
	r.Post("/workflows/runs/delete", s.deleteWorkflowRuns)
}

func platformName() string {
	switch runtime.GOOS {
	case "darwin":
		return "darwin"
	case "windows":
		return "win32"
	default:
		return "linux"
	}
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.currentConfig()
		expected := strings.TrimSpace(cfg.AuthToken)
		if expected == "" {
			next.ServeHTTP(w, r)
			return
		}

		provided := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if subtleCompare(provided, expected) || s.requestAuthenticatedViaSession(r) {
			next.ServeHTTP(w, r)
			return
		}

		if strings.HasSuffix(r.URL.Path, "/watch") || r.URL.Path == "/watch" {
			if !s.wsRejectLimiter.allow(s.clientAddressKey(r)) {
				http.Error(w, "too many unauthorized websocket attempts", http.StatusTooManyRequests)
				return
			}
		}

		w.Header().Set("WWW-Authenticate", `Bearer realm="ZenNotes"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// --- Responses ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var conflict *vault.VersionConflict
	if errors.As(err, &conflict) {
		writeJSON(w, 409, map[string]any{"code": "VERSION_CONFLICT", "version": conflict.Version, "body": conflict.Body})
		return
	}
	var rewrite *vault.RewriteError
	if errors.As(err, &rewrite) {
		writeJSON(w, 500, map[string]any{"code": "REWRITE_FAILED", "unrewrittenFiles": rewrite.Files, "changedFiles": rewrite.Changed})
		return
	}
	if errors.Is(err, vault.ErrInvalidPrefix) || errors.Is(err, vault.ErrInvalidCommentMutation) || errors.Is(err, vault.ErrInvalidAssetQuery) || errors.Is(err, vault.ErrInvalidMaxaURI) {
		http.Error(w, err.Error(), 400)
		return
	}
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		http.Error(w, statusErr.Error(), statusErr.code)
		return
	}
	if errors.Is(err, vault.ErrPathEscape) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, vault.ErrInvalidWorkflow) || errors.Is(err, vault.ErrInvalidTemplate) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, vault.ErrWorkflowConflict) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	// A missing file is the caller's answer, not our failure. Clients rely on
	// this to tell "absent" apart from "broken": desktop remote databases map
	// 404 to null and surface everything else.
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// Asking to read a directory as a file is a malformed request, not a
	// server failure, and saying 500 sent one report chasing a broken server
	// that was working correctly.
	//
	// The vault layer classifies this from its own stat, because the errno is
	// not portable: reading a directory gives EISDIR on Unix and
	// ERROR_INVALID_FUNCTION on Windows, which is how this answered 400 on
	// macOS and Linux and 500 on Windows for two weeks. EISDIR stays as a
	// fallback for read paths that have not been classified, where it is still
	// right on the platforms that produce it.
	if errors.Is(err, vault.ErrIsDirectory) || errors.Is(err, syscall.EISDIR) {
		http.Error(w, "path is a directory, not a file", http.StatusBadRequest)
		return
	}
	log.Printf("handler error: %v", err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// Error body for the vault-picker routes (/fs/browse, /vault/select).
//
// Every other route answers an error with plain text, which is fine because
// nothing has to tell those errors apart from anything else. These two do: a
// server that predates the routes answers with the router's own plain-text
// 404, and a current server answers a vanished directory with a 404 of its
// own. Only the JSON body distinguishes them, so the web client shows "that
// directory is gone" instead of "upgrade your server" (and vice versa).
type routeErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeCodedError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	message := "internal server error"
	var statusErr httpStatusError
	switch {
	case errors.As(err, &statusErr):
		status, message = statusErr.code, statusErr.Error()
	case errors.Is(err, vault.ErrPathEscape):
		status, message = http.StatusBadRequest, err.Error()
	case errors.Is(err, os.ErrNotExist):
		status, message = http.StatusNotFound, err.Error()
	default:
		log.Printf("handler error: %v", err)
	}
	writeJSON(w, status, routeErrorBody{Code: errorCodeForStatus(status), Message: message})
}

func errorCodeForStatus(status int) string {
	switch status {
	case http.StatusNotFound:
		return "not_found"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusConflict:
		return "conflict"
	default:
		return "internal_error"
	}
}

func readJSON[T any](r *http.Request, out *T) error {
	return json.NewDecoder(r.Body).Decode(out)
}

// --- Handlers: meta ---

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version": znserver.Version(),
		"go":      runtime.Version(),
	})
}

func (s *Server) capabilities(w http.ResponseWriter, _ *http.Request) {
	cfg := s.currentConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		// The release this binary was built from, which clients print in bug
		// reports (`:version` and Settings' version details).
		"version":                   znserver.Version(),
		"platform":                  platformName(),
		"authRequired":              strings.TrimSpace(cfg.AuthToken) != "",
		"bundles":                   map[string]bool{"preview": true, "review": strings.TrimSpace(cfg.AuthToken) != ""},
		"supportsSessionLogin":      true,
		"browseRootsEnforced":       !cfg.AllowUnscopedBrowse,
		"supportsVaultSelection":    !cfg.MultiProject,
		"supportsDirectoryBrowsing": !cfg.MultiProject,
		// Honest, not aspirational: the watcher can be a no-op fallback
		// (inotify-restricted hosts, ZENNOTES_DISABLE_WATCHER, #179), and a
		// client that believes a dead feed never refreshes on its own.
		"supportsWatch": s.currentWatcher().Active(),
		// The full asset mutation family incl. the deleted-assets store
		// (delete/duplicate/restore/purge). Desktop remote workspaces gate
		// on this to give older servers a "server needs an update" message
		// instead of a bare 404.
		"supportsAssetOps": true,
		// Workflow files and run journals live in the mounted vault, and the
		// prepared-run endpoint applies them under the same vault lock as note
		// writes. Its presence lets bundled web clients enable authoring and Run.
		"supportsWorkflows": true,
		// Custom-template CRUD under .zennotes/templates/ (the /templates
		// routes), the same files the desktop keeps for a local vault. Absent
		// before 2.46: the web client and a desktop on a remote vault hide New
		// template and Edit there and say the server needs an update.
		"supportsCustomTemplates": true,
		// Says out loud that a missing file answers 404 rather than 500.
		// Databases are composed from file reads where "absent" and "failed"
		// mean opposite things (see remote-absence.ts), and a server that
		// cannot say which is which forced clients to probe for the answer.
		// Absent from every server before 2.20.2, which is exactly what makes
		// it usable as a signal.
		"reportsMissingAsNotFound": true,
		"supportsSupervisor":       s.supportsSupervisor(),
	})
}

func (s *Server) platform(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"platform": platformName()})
}

func (s *Server) vaultInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.currentVault().Info())
}

func (s *Server) vaultSettings(w http.ResponseWriter, _ *http.Request) {
	settings, err := s.currentVault().GetSettings()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) setVaultSettings(w http.ResponseWriter, r *http.Request) {
	var req vault.VaultSettings
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	settings, err := s.currentVault().SetSettings(req)
	if err != nil {
		writeError(w, err)
		return
	}
	s.mu.RLock()
	if s.bundles != nil {
		s.bundles.enqueue("visibility", "settings")
	}
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) selectVault(w http.ResponseWriter, r *http.Request) {
	if s.Config.MultiProject {
		http.Error(w, "Vault selection is disabled in multi-project mode", http.StatusConflict)
		return
	}
	if osPath := strings.TrimSpace(os.Getenv("ZENNOTES_VAULT_PATH")); osPath != "" {
		http.Error(w, "vault path is managed by ZENNOTES_VAULT_PATH", http.StatusConflict)
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		http.Error(w, "vault path is required", http.StatusBadRequest)
		return
	}
	allowedPath, err := s.ensureBrowsePathAllowed(req.Path)
	if err != nil {
		writeCodedError(w, err)
		return
	}
	nextVault, err := s.switchVaultRoot(allowedPath)
	if err != nil {
		writeCodedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nextVault.Info())
}

type directoryBrowseEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type directoryBrowseShortcut struct {
	Label string `json:"label"`
	Path  string `json:"path"`
}

type directoryBrowseResult struct {
	CurrentPath string                    `json:"currentPath"`
	ParentPath  *string                   `json:"parentPath"`
	Entries     []directoryBrowseEntry    `json:"entries"`
	Shortcuts   []directoryBrowseShortcut `json:"shortcuts"`
}

func appendBrowseShortcut(shortcuts []directoryBrowseShortcut, label string, path string) []directoryBrowseShortcut {
	cleaned := strings.TrimSpace(path)
	if cleaned == "" {
		return shortcuts
	}
	for _, shortcut := range shortcuts {
		if shortcut.Path == cleaned {
			return shortcuts
		}
	}
	if info, err := os.Stat(cleaned); err != nil || !info.IsDir() {
		return shortcuts
	}
	return append(shortcuts, directoryBrowseShortcut{Label: label, Path: cleaned})
}

func browseRootLabel(path string, index int) string {
	cleaned := filepath.Clean(path)
	root := filesystemRootForPath(cleaned)
	if cleaned == root {
		return "Mounted Root"
	}
	base := filepath.Base(cleaned)
	if base == "." || base == string(filepath.Separator) || strings.TrimSpace(base) == "" {
		return "Mounted Root"
	}
	if index == 0 {
		return base
	}
	return base
}

func defaultBrowsePath() string {
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return home
	}
	if runtime.GOOS == "windows" {
		return `C:\`
	}
	return string(filepath.Separator)
}

func filesystemRootForPath(p string) string {
	if volume := filepath.VolumeName(p); volume != "" {
		return volume + string(filepath.Separator)
	}
	return string(filepath.Separator)
}

func (s *Server) browseDirectories(w http.ResponseWriter, r *http.Request) {
	requested := strings.TrimSpace(r.URL.Query().Get("path"))
	target := requested
	if target == "" {
		target = s.defaultBrowsePath()
	}
	target, err := s.ensureBrowsePathAllowed(target)
	if err != nil {
		writeCodedError(w, err)
		return
	}

	dirEntries, err := os.ReadDir(target)
	if err != nil {
		writeCodedError(w, err)
		return
	}

	entries := make([]directoryBrowseEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		childPath := filepath.Join(target, entry.Name())
		childInfo, err := os.Stat(childPath)
		if err != nil || !childInfo.IsDir() {
			continue
		}
		if _, err := s.ensureBrowsePathAllowed(childPath); err != nil {
			continue
		}
		entries = append(entries, directoryBrowseEntry{
			Name: entry.Name(),
			Path: childPath,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		left := strings.ToLower(entries[i].Name)
		right := strings.ToLower(entries[j].Name)
		if left == right {
			return entries[i].Name < entries[j].Name
		}
		return left < right
	})

	parentPath := filepath.Dir(target)
	var parent *string
	if parentPath != "" && parentPath != target {
		if allowedParent, err := s.ensureBrowsePathAllowed(parentPath); err == nil {
			parent = &allowedParent
		}
	}

	writeJSON(w, http.StatusOK, directoryBrowseResult{
		CurrentPath: target,
		ParentPath:  parent,
		Entries:     entries,
		Shortcuts:   s.browseShortcuts(),
	})
}

// --- Listing ---

func (s *Server) listNotes(w http.ResponseWriter, _ *http.Request) {
	notes, err := s.currentVault().ListNotes()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, notes)
}

func (s *Server) listFolders(w http.ResponseWriter, _ *http.Request) {
	folders, err := s.currentVault().ListFolders()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, folders)
}

func (s *Server) listAssets(w http.ResponseWriter, _ *http.Request) {
	assets, err := s.currentVault().ListAssets()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, assets)
}

func (s *Server) queryAssets(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := 0
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 {
			http.Error(w, "limit must be a positive integer", http.StatusBadRequest)
			return
		}
		limit = n
	}
	result, err := s.currentVault().QueryAssets(vault.AssetQueryOptions{
		Cursor: query.Get("cursor"),
		Limit:  limit,
		Kinds:  query["kind"],
		Query:  query.Get("q"),
		Sort:   query.Get("sort"),
		Order:  query.Get("order"),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) assetsExists(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"exists": s.currentVault().HasAssetsDir()})
}

// --- Notes ---

func (s *Server) readNote(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	note, err := s.currentVault().ReadNote(rel)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, note)
}

func (s *Server) readComments(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	comments, err := s.currentVault().ReadNoteComments(rel)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, comments)
}

func (s *Server) writeComments(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path     string              `json:"path"`
		Comments []vault.NoteComment `json:"comments"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	comments, err := s.currentVault().WriteNoteComments(req.Path, req.Comments)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, comments)
}

func (s *Server) writeNote(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxNoteBytes+jsonEnvelopeBytes)
	var req struct {
		Path        string  `json:"path"`
		Body        string  `json:"body"`
		BaseVersion *string `json:"baseVersion"`
		Force       bool    `json:"force"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().WriteNoteVersion(req.Path, req.Body, req.BaseVersion, req.Force)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) createNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Title   string           `json:"title"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().CreateNote(req.Folder, req.Title, req.Subpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) createExcalidraw(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Title   string           `json:"title"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().CreateExcalidraw(req.Folder, req.Title, req.Subpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) createMermaid(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Title   string           `json:"title"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().CreateMermaid(req.Folder, req.Title, req.Subpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) renameNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path  string `json:"path"`
		Title string `json:"title"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().RenameNote(req.Path, req.Title)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		vault.NoteMeta
		ChangedFiles []string `json:"changedFiles"`
	}{meta, append([]string{}, meta.ChangedFiles...)})
}

func (s *Server) deleteNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.currentVault().DeleteNote(req.Path); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) trashNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().MoveToTrash(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) restoreNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().RestoreFromTrash(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) emptyTrash(w http.ResponseWriter, _ *http.Request) {
	if err := s.currentVault().EmptyTrash(); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) archiveNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().ArchiveNote(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) unarchiveNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().UnarchiveNote(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) duplicateNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().DuplicateNote(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) moveNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path          string           `json:"path"`
		TargetFolder  vault.NoteFolder `json:"targetFolder"`
		TargetSubpath string           `json:"targetSubpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().MoveNote(req.Path, req.TargetFolder, req.TargetSubpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		vault.NoteMeta
		ChangedFiles []string `json:"changedFiles"`
	}{meta, append([]string{}, meta.ChangedFiles...)})
}

// --- Folders ---

func (s *Server) createFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.currentVault().CreateFolder(req.Folder, req.Subpath); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) renameFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder     vault.NoteFolder `json:"folder"`
		OldSubpath string           `json:"oldSubpath"`
		NewSubpath string           `json:"newSubpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, changed, err := s.currentVault().RenameFolderWithReferences(req.Folder, req.OldSubpath, req.NewSubpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"subpath": out, "changedFiles": changed})
}

func (s *Server) deleteFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.currentVault().DeleteFolder(req.Folder, req.Subpath); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) duplicateFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, err := s.currentVault().DuplicateFolder(req.Folder, req.Subpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"subpath": out})
}

// --- Tasks + Search ---

func (s *Server) allTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.currentVault().ScanTasksWith(vault.ParseTasksOptions{
		IncludeExcluded: taskQueryIncludesExcluded(r),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (s *Server) tasksFor(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	tasks, err := s.currentVault().ScanTasksForPathWith(rel, vault.ParseTasksOptions{
		IncludeExcluded: taskQueryIncludesExcluded(r),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

// taskQueryIncludesExcluded reads the ?includeExcluded= escape hatch (#458):
// scan past the vault's excluded-folders list and the note-level `tasks:`
// opt-out. Accepts the same truthy spellings the config loader does.
func taskQueryIncludesExcluded(r *http.Request) bool {
	switch strings.ToLower(r.URL.Query().Get("includeExcluded")) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (s *Server) searchCapabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.currentVault().SearchCapabilities())
}

func (s *Server) searchText(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	matches, err := s.currentVault().SearchText(q)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, matches)
}

// --- Demo tour ---

func (s *Server) demoGenerate(w http.ResponseWriter, _ *http.Request) {
	res, err := s.currentVault().GenerateDemoTour()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) demoRemove(w http.ResponseWriter, _ *http.Request) {
	res, err := s.currentVault().RemoveDemoTour()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Assets ---

func (s *Server) rawAsset(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if vault.IsBundlePrivatePath(rel) {
		http.NotFound(w, r)
		return
	}
	abs, err := s.currentVault().AssetAbsPath(rel)
	if err != nil {
		writeError(w, err)
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		writeError(w, err)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, err)
		return
	}
	if !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}

	// Inspect and serve the same open file. A range request still checks the
	// document's prefix, and ReadAt leaves ServeContent's offset untouched.
	var prefix [512]byte
	n, err := f.ReadAt(prefix[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		writeError(w, err)
		return
	}
	sniffed := http.DetectContentType(prefix[:n])
	ext := strings.ToLower(filepath.Ext(abs))
	contentType := mime.TypeByExtension(ext)
	if contentType == "" {
		contentType = sniffed
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "private, max-age=3600")
	h.Set("X-Content-Type-Options", "nosniff")
	switch ext {
	case ".html", ".htm", ".xhtml", ".svg", ".svgz":
		setRawDocumentDownloadHeaders(h)
	default:
		if activeRawDocumentMIME(contentType) || activeRawDocumentMIME(sniffed) {
			setRawDocumentDownloadHeaders(h)
		}
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func activeRawDocumentMIME(contentType string) bool {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	// XML can also be rendered as a document (for example, SVG or XHTML).
	return mediaType == "text/html" || mediaType == "text/xml" || mediaType == "application/xml" || strings.HasSuffix(mediaType, "+xml")
}

func setRawDocumentDownloadHeaders(h http.Header) {
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Content-Disposition", "attachment")
}

func (s *Server) uploadAsset(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxAssetBytes+multipartOverheadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	notePath := r.FormValue("notePath")
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()
	asset, err := s.currentVault().ImportAsset(notePath, header.Filename, file)
	if err != nil {
		if errors.Is(err, vault.ErrAssetTooLarge) {
			http.Error(w, "asset too large", http.StatusRequestEntityTooLarge)
			return
		}
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, asset)
}

func (s *Server) renameAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().RenameAsset(req.Path, req.Name)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) moveAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path      string `json:"path"`
		TargetDir string `json:"targetDir"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().MoveAsset(req.Path, req.TargetDir)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) duplicateAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().DuplicateAsset(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) deleteAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	deleted, err := s.currentVault().DeleteAsset(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deleted)
}

func (s *Server) listDeletedAssets(w http.ResponseWriter, _ *http.Request) {
	deleted, err := s.currentVault().ListDeletedAssets()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deleted)
}

func (s *Server) restoreDeletedAsset(w http.ResponseWriter, r *http.Request) {
	var req vault.DeletedAsset
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().RestoreDeletedAsset(req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) purgeDeletedAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UndoToken string `json:"undoToken"`
	}
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.currentVault().PurgeDeletedAsset(req.UndoToken); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) emptyDeletedAssets(w http.ResponseWriter, _ *http.Request) {
	if err := s.currentVault().EmptyDeletedAssets(); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- WebSocket watcher ---

// watchPingInterval is how often watchWS pings a subscriber to detect a dead
// peer. A var, not a const, so the regression test can shrink it and prove
// events survive ping cycles without waiting out real 25-second ticks.
var watchPingInterval = 25 * time.Second

func (s *Server) watchWS(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && !s.isAllowedOrigin(r, origin) {
		if !s.wsRejectLimiter.allow(s.clientAddressKey(r)) {
			http.Error(w, "too many invalid websocket origins", http.StatusTooManyRequests)
			return
		}
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		log.Printf("ws accept failed: %v", err)
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	// This connection is write-only, but the library only processes incoming
	// control frames during a read. Without CloseRead the client's pong is
	// never seen, so the first keepalive Ping below blocked forever and the
	// subscriber went silent 25 seconds after connecting — the "changes don't
	// appear until I refresh" report in the flesh. CloseRead spawns the reader
	// that keeps pings honest and cancels the context when the peer goes away.
	ctx := ws.CloseRead(r.Context())

	var events <-chan vault.ChangeEvent
	unsubscribe := func() {}
	if w := s.currentWatcher(); w != nil {
		events, unsubscribe = w.Subscribe()
	}
	defer unsubscribe()

	customEvents, unsubscribeCustom := s.watchBus.subscribe()
	defer unsubscribeCustom()

	pingTicker := time.NewTicker(watchPingInterval)
	defer pingTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			payload, _ := json.Marshal(ev)
			if err := ws.Write(ctx, websocket.MessageText, payload); err != nil {
				return
			}
		case payload, ok := <-customEvents:
			if !ok {
				return
			}
			if err := ws.Write(ctx, websocket.MessageText, payload); err != nil {
				return
			}
		case <-pingTicker.C:
			if err := ws.Ping(ctx); err != nil {
				return
			}
		}
	}
}

// --- Static / PWA fallback ---

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	if s.Config.MultiProject && r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	// chi's Mount routes by a stripped path but leaves r.URL.Path intact,
	// so under a base-path deploy this still carries the prefix (e.g.
	// "/zennotes/assets/app.css"). Trim it before resolving against the
	// embedded bundle, otherwise every asset misses and falls back to
	// index.html with a text/html MIME type (issue #58).
	urlPath := r.URL.Path
	if basePath := s.workspaceBase(); basePath != "" {
		urlPath = strings.TrimPrefix(urlPath, basePath)
	}
	urlPath = strings.TrimPrefix(urlPath, "/")
	if s.Config.MultiProject && urlPath == "sw.js" {
		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`self.addEventListener('install',e=>e.waitUntil(self.skipWaiting()));self.addEventListener('activate',e=>e.waitUntil(self.registration.unregister()));`))
		return
	}
	if s.Config.MultiProject && strings.HasPrefix(urlPath, "api/") {
		http.NotFound(w, r)
		return
	}
	if urlPath == "" {
		urlPath = "index.html"
	}
	f, err := s.Static.Open(urlPath)
	if err != nil {
		// Only legacy uses a general SPA fallback. Multi-project workspaces
		// use hash deep links; missing API/project paths must remain missing.
		if s.Config.MultiProject {
			http.NotFound(w, r)
			return
		}
		s.serveIndexHTML(w)
		return
	}
	defer f.Close()
	if urlPath == "index.html" {
		s.serveIndexHTML(w)
		return
	}
	ext := strings.ToLower(filepath.Ext(urlPath))
	if t := mime.TypeByExtension(ext); t != "" {
		w.Header().Set("Content-Type", t)
	}
	if strings.HasPrefix(urlPath, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	_, _ = copyReadSeeker(w, f)
}

// serveIndexHTML reads the SPA shell from the embedded bundle and
// returns it with a small runtime patch so the JS bundle knows which
// base path to use for API + WebSocket calls.
func (s *Server) serveIndexHTML(w http.ResponseWriter) {
	f, err := s.Static.Open("index.html")
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	defer f.Close()

	body, err := readAll(f)
	if err != nil {
		http.NotFound(w, nil)
		return
	}

	basePath := s.workspaceBase()
	if s.Config.MultiProject {
		body = injectWorkspaceHints(body, s.currentConfig().BasePath, basePath, s.projectID)
		w.Header().Set("Cache-Control", "no-store")
	}
	if basePath != "" {
		body = injectBasePathHint(body, basePath)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !s.Config.MultiProject {
		w.Header().Set("Cache-Control", "no-cache")
	}
	_, _ = w.Write(body)
}

func readAll(f fs.File) ([]byte, error) {
	buf := make([]byte, 0, 4*1024)
	tmp := make([]byte, 4*1024)
	for {
		n, err := f.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if err.Error() == "EOF" {
				return buf, nil
			}
			return nil, err
		}
	}
}

// injectBasePathHint splices a `<meta name="zn-base-path" ...>` tag into
// the SPA shell so the bundled JS can route API calls through the
// configured prefix. A meta tag (instead of an inline script) keeps us
// inside the strict CSP — script-src is locked to 'self'.
func injectBasePathHint(body []byte, basePath string) []byte {
	snippet := []byte(`<meta name="zn-base-path" content="` + htmlAttrEscape(basePath) + `">`)
	if idx := indexOfFold(body, []byte("</head>")); idx >= 0 {
		out := make([]byte, 0, len(body)+len(snippet))
		out = append(out, body[:idx]...)
		out = append(out, snippet...)
		out = append(out, body[idx:]...)
		return out
	}
	return append(snippet, body...)
}

// htmlAttrEscape escapes the characters that would let a base-path
// value break out of a double-quoted HTML attribute.
func htmlAttrEscape(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"\"", "&quot;",
		"<", "&lt;",
		">", "&gt;",
	)
	return replacer.Replace(value)
}

func indexOfFold(haystack, needle []byte) int {
	n := len(needle)
	if n == 0 || n > len(haystack) {
		return -1
	}
	for i := 0; i+n <= len(haystack); i++ {
		match := true
		for j := 0; j < n; j++ {
			a := haystack[i+j]
			b := needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func copyReadSeeker(w http.ResponseWriter, f fs.File) (int64, error) {
	if rs, ok := f.(interface {
		Read(p []byte) (int, error)
	}); ok {
		buf := make([]byte, 32*1024)
		var total int64
		for {
			n, err := rs.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return total, werr
				}
				total += int64(n)
			}
			if err != nil {
				if err.Error() == "EOF" {
					return total, nil
				}
				return total, err
			}
		}
	}
	return 0, nil
}
