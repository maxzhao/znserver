package httpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

var (
	httpTestPNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	httpTestWebP = []byte("RIFF\x10\x00\x00\x00WEBPVP8 ")
)

func mustWriteFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeMultiProjectBrandHost(t *testing.T, basePath string) (*Server, *httptest.Server, string, string) {
	t.Helper()
	rootA := filepath.Join(t.TempDir(), "alpha")
	rootB := filepath.Join(t.TempDir(), "beta")
	if err := os.MkdirAll(filepath.Join(rootA, ".maxa"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootB, ".maxa"), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(rootA, ".maxa", "_meta.yaml"), []byte("name: alpha\nalias: \"阿尔法工作台\"\n"))
	mustWriteFile(t, filepath.Join(rootA, ".maxa", "icon.png"), httpTestPNG)
	mustWriteFile(t, filepath.Join(rootA, ".maxa", "brand", "cover.webp"), httpTestWebP)
	mustWriteFile(t, filepath.Join(rootA, ".maxa", "_meta.yaml"), []byte("name: alpha\nalias: \"阿尔法工作台\"\npreview: \"brand/cover.webp\"\n"))
	mustWriteFile(t, filepath.Join(rootB, ".maxa", "_meta.yaml"), []byte("name: beta\nicon: \"brand/missing.png\"\n"))
	mustWriteFile(t, filepath.Join(rootB, ".maxa", "icon.png"), httpTestPNG) // must not fall back

	regPath := filepath.Join(t.TempDir(), "projects.json")
	regRaw, _ := json.Marshal(map[string]any{
		"schema": 1,
		"projects": []map[string]any{
			{"project_id": "proj-alpha", "slug": "alpha", "name": "alpha", "project_root": rootA, "enabled": true},
			{"project_id": "proj-beta", "slug": "beta", "name": "beta", "project_root": rootB, "enabled": false},
		},
	})
	mustWriteFile(t, regPath, regRaw)

	cfg := config.Config{
		MultiProject:   true,
		ProjectsFile:   regPath,
		AuthToken:      "secret-tok",
		BasePath:       basePath,
		DisableWatcher: true,
	}
	static := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html><head></head></html>")}}
	srv, err := NewMultiProject(static, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.host.close)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	return srv, ts, rootA, rootB
}

func doAuthGet(t *testing.T, method, url, token string, hdrs map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestMultiProjectBrandDirectoryAndLazyAssetServing(t *testing.T) {
	srv, ts, _, _ := makeMultiProjectBrandHost(t, "/zn")

	// Auth required on brand route.
	unauth := doAuthGet(t, http.MethodGet, ts.URL+"/zn/api/projects/alpha/brand/icon", "", nil)
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", unauth.StatusCode)
	}

	// GET /api/projects emits alias, icon_url, preview_url (and explicit null when absent/disabled).
	resp := doAuthGet(t, http.MethodGet, ts.URL+"/zn/api/projects", "secret-tok", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/projects status %d", resp.StatusCode)
	}
	var listing struct {
		Projects []map[string]any `json:"projects"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Projects) != 2 {
		t.Fatalf("expected 2 projects, got %d", len(listing.Projects))
	}
	alpha, beta := listing.Projects[0], listing.Projects[1]
	if alpha["name"] != "alpha" || alpha["alias"] != "阿尔法工作台" {
		t.Fatalf("unexpected alpha labels: %+v", alpha)
	}
	iconURL, _ := alpha["icon_url"].(string)
	previewURL, _ := alpha["preview_url"].(string)
	if !strings.HasPrefix(iconURL, "/zn/api/projects/alpha/brand/icon?v=") {
		t.Fatalf("unexpected icon_url: %q", iconURL)
	}
	if !strings.HasPrefix(previewURL, "/zn/api/projects/alpha/brand/preview?v=") {
		t.Fatalf("unexpected preview_url: %q", previewURL)
	}
	for _, key := range []string{"alias", "icon_url", "preview_url"} {
		val, exists := beta[key]
		if !exists || val != nil {
			t.Fatalf("expected disabled beta.%s to be explicit null, exists=%v val=%v", key, exists, val)
		}
	}

	// Serving icon must NOT open target Vault runtime!
	imgResp := doAuthGet(t, http.MethodGet, ts.URL+iconURL, "secret-tok", nil)
	imgBytes, _ := io.ReadAll(imgResp.Body)
	_ = imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusOK || !bytes.Equal(imgBytes, httpTestPNG) {
		t.Fatalf("icon fetch failed: status=%d len=%d", imgResp.StatusCode, len(imgBytes))
	}
	if imgResp.Header.Get("Content-Type") != "image/png" ||
		imgResp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		imgResp.Header.Get("Cache-Control") != "private, max-age=31536000, immutable" ||
		imgResp.Header.Get("ETag") == "" {
		t.Fatalf("unexpected icon headers: %+v", imgResp.Header)
	}
	srv.host.mu.Lock()
	alphaRT := srv.host.entries["proj-alpha"].runtime
	srv.host.mu.Unlock()
	if alphaRT != nil {
		t.Fatal("serving host brand asset must not open target project Vault")
	}

	// Unversioned fetch gets private, no-cache and HEAD works.
	baseIconURL := strings.Split(iconURL, "?")[0]
	noVer := doAuthGet(t, http.MethodGet, ts.URL+baseIconURL, "secret-tok", nil)
	_ = noVer.Body.Close()
	if noVer.StatusCode != http.StatusOK || noVer.Header.Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("expected no-cache without matching v, got status=%d cc=%q", noVer.StatusCode, noVer.Header.Get("Cache-Control"))
	}
	headResp := doAuthGet(t, http.MethodHead, ts.URL+iconURL, "secret-tok", nil)
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || headResp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("HEAD icon failed: %d %+v", headResp.StatusCode, headResp.Header)
	}
	notMod := doAuthGet(t, http.MethodGet, ts.URL+iconURL, "secret-tok", map[string]string{
		"If-None-Match": imgResp.Header.Get("ETag"),
	})
	_ = notMod.Body.Close()
	if notMod.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 for matching ETag, got %d", notMod.StatusCode)
	}

	// Preview WebP works.
	prevResp := doAuthGet(t, http.MethodGet, ts.URL+previewURL, "secret-tok", nil)
	prevBytes, _ := io.ReadAll(prevResp.Body)
	_ = prevResp.Body.Close()
	if prevResp.StatusCode != http.StatusOK || prevResp.Header.Get("Content-Type") != "image/webp" || !bytes.Equal(prevBytes, httpTestWebP) {
		t.Fatalf("preview fetch failed: %d %q", prevResp.StatusCode, prevResp.Header.Get("Content-Type"))
	}

	// Disabled project, invalid kind, and missing project return 404.
	for _, p := range []string{"/zn/api/projects/beta/brand/icon", "/zn/api/projects/alpha/brand/banner", "/zn/api/projects/nope/brand/icon"} {
		r := doAuthGet(t, http.MethodGet, ts.URL+p, "secret-tok", nil)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for %s, got %d", p, r.StatusCode)
		}
	}

	// Project-scoped /p/{slug}/api/workspace includes alias, icon_url, preview_url.
	wsResp := doAuthGet(t, http.MethodGet, ts.URL+"/zn/p/alpha/api/workspace", "secret-tok", nil)
	defer wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusOK {
		t.Fatalf("workspace status %d", wsResp.StatusCode)
	}
	var ws map[string]any
	if err := json.NewDecoder(wsResp.Body).Decode(&ws); err != nil {
		t.Fatal(err)
	}
	proj := ws["project"].(map[string]any)
	if proj["alias"] != "阿尔法工作台" || proj["icon_url"] != iconURL || proj["preview_url"] != previewURL {
		t.Fatalf("unexpected project workspace payload: %+v", proj)
	}
}

func TestSingleProjectWorkspaceBrandAndScheduleAlias(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	projA, vaultA := setupIsolatedMaxaProject(t, "alpha-proj")
	projB, vaultB := setupIsolatedMaxaProject(t, "beta-proj")
	mustWriteFile(t, filepath.Join(vaultA, "_meta.yaml"), []byte("name: alpha\nalias: \"单库别名\"\n"))
	mustWriteFile(t, filepath.Join(vaultA, "icon.png"), httpTestPNG)
	mustWriteFile(t, filepath.Join(vaultB, "_meta.yaml"), []byte("name: beta\nalias: \"贝塔别名\"\n"))
	seedProjectMeeting(t, vaultB, "2026-12-02-b", "---\ntitle: \"B Meeting\"\ntype: meeting\ntags: []\nsources: []\nstatus: scheduled\nstart_at: \"2026-12-02T10:00:00+08:00\"\nend_at: \"2026-12-02T11:00:00+08:00\"\nmeeting_type: review\nmanager_role: arch\nparticipants: []\nrelated_tasks: []\nchat_save_id: \"\"\n---\nbody\n")
	known, _ := json.Marshal(map[string]any{
		"projects": map[string]any{
			projA: map[string]any{"root": projA},
			projB: map[string]any{"root": projB},
		},
	})
	mustWriteFile(t, filepath.Join(dataDir, "known-projects.json"), known)

	v, err := vault.New(vaultA, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{VaultPath: vaultA, AuthToken: "tok", BasePath: "/zn", DisableWatcher: true}
	ts := httptest.NewServer(New(v, nil, nil, cfg).Router())
	t.Cleanup(ts.Close)

	// Legacy single-project GET /api/workspace.
	wsResp := doAuthGet(t, http.MethodGet, ts.URL+"/zn/api/workspace", "tok", nil)
	defer wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy workspace status %d", wsResp.StatusCode)
	}
	var ws map[string]any
	if err := json.NewDecoder(wsResp.Body).Decode(&ws); err != nil {
		t.Fatal(err)
	}
	proj := ws["project"].(map[string]any)
	iconURL, _ := proj["icon_url"].(string)
	if ws["mode"] != "single-project" || proj["name"] != "alpha" || proj["alias"] != "单库别名" || !strings.HasPrefix(iconURL, "/zn/api/maxa/brand/icon?v=") || proj["preview_url"] != nil {
		t.Fatalf("unexpected single-project workspace: %+v", ws)
	}
	imgResp := doAuthGet(t, http.MethodGet, ts.URL+iconURL, "tok", nil)
	raw, _ := io.ReadAll(imgResp.Body)
	_ = imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusOK || !bytes.Equal(raw, httpTestPNG) {
		t.Fatalf("single-project icon fetch failed: %d", imgResp.StatusCode)
	}

	// Schedule availability uses _meta.yaml alias for cross-project busy block.
	avResp := doAuthGet(t, http.MethodGet, ts.URL+"/zn/api/maxa/schedule/availability?include_project_names=1", "tok", nil)
	defer avResp.Body.Close()
	if avResp.StatusCode != http.StatusOK {
		t.Fatalf("availability status %d", avResp.StatusCode)
	}
	var av struct {
		BusyBlocks []struct {
			ProjectName string `json:"project_name"`
			Title       string `json:"title"`
		} `json:"busy_blocks"`
	}
	if err := json.NewDecoder(avResp.Body).Decode(&av); err != nil {
		t.Fatal(err)
	}
	if len(av.BusyBlocks) != 1 || av.BusyBlocks[0].ProjectName != "贝塔别名" || av.BusyBlocks[0].Title != "" {
		t.Fatalf("expected masked busy block with alias 贝塔别名, got %+v", av.BusyBlocks)
	}
}
