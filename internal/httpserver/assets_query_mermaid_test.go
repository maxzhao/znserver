package httpserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

func TestVaultSettingsViewAndAtlasHTTP(t *testing.T) {
	root := t.TempDir()
	server, _ := newTestServer(t, config.Config{
		VaultPath:        root,
		DefaultVaultPath: root,
		Bind:             "127.0.0.1:7878",
		AuthToken:        "secret-token",
		BrowseRoots:      []string{root},
	})
	jar := loginAndJar(t, server, "secret-token")
	client := &http.Client{Jar: jar}

	payload := map[string]any{
		"primaryNotesLocation": "root",
		"view": map[string]any{
			"sidebarNoteLabelMode": "filename",
			"autoReveal":           false,
		},
		"atlas": map[string]any{
			"excludedPresets":   []string{},
			"excludeGlobs":      []string{"drafts/**"},
			"hideIsolatedNodes": true,
		},
	}
	body, _ := json.Marshal(payload)
	resp, err := client.Post(server.URL+"/api/vault/settings", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/vault/settings = %d", resp.StatusCode)
	}

	getResp, err := client.Get(server.URL + "/api/vault/settings")
	if err != nil {
		t.Fatal(err)
	}
	defer getResp.Body.Close()
	var got struct {
		View  *vault.VaultViewSettings  `json:"view"`
		Atlas *vault.AtlasVaultSettings `json:"atlas"`
	}
	if err := json.NewDecoder(getResp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.View == nil || got.View.SidebarNoteLabelMode != "filename" || got.View.AutoReveal == nil || *got.View.AutoReveal {
		t.Fatalf("view round-trip failed: %+v", got.View)
	}
	if got.Atlas == nil || got.Atlas.ExcludedPresets == nil || len(got.Atlas.ExcludedPresets) != 0 {
		t.Fatalf("atlas lost explicit empty excludedPresets over HTTP: %+v", got.Atlas)
	}
	if got.Atlas.HideIsolatedNodes == nil || !*got.Atlas.HideIsolatedNodes {
		t.Fatalf("atlas lost hideIsolatedNodes over HTTP: %+v", got.Atlas)
	}
}

func TestMermaidCreateReadWriteAndAssetsExclusionHTTP(t *testing.T) {
	root := t.TempDir()
	server, _ := newTestServer(t, config.Config{
		VaultPath:        root,
		DefaultVaultPath: root,
		Bind:             "127.0.0.1:7878",
		AuthToken:        "secret-token",
		BrowseRoots:      []string{root},
	})
	jar := loginAndJar(t, server, "secret-token")
	client := &http.Client{Jar: jar}

	body, _ := json.Marshal(map[string]string{"folder": "inbox", "title": "SystemFlow"})
	resp, err := client.Post(server.URL+"/api/mermaid/create", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/mermaid/create = %d", resp.StatusCode)
	}
	var created vault.NoteMeta
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.Path != "inbox/SystemFlow.mmd" || created.Type != "mermaid" {
		t.Fatalf("created = %+v", created)
	}

	readResp, err := client.Get(server.URL + "/api/notes/read?path=" + url.QueryEscape(created.Path))
	if err != nil {
		t.Fatal(err)
	}
	defer readResp.Body.Close()
	var note vault.NoteContent
	if err := json.NewDecoder(readResp.Body).Decode(&note); err != nil {
		t.Fatal(err)
	}
	if note.Type != "mermaid" || note.Version == "" {
		t.Fatalf("read mermaid = %+v", note)
	}

	// Update with %% title: and baseVersion CAS.
	updatedBody := "%% title: System Architecture\nflowchart LR\n    A[[Worker]] --> B[DB]\n"
	writePayload, _ := json.Marshal(map[string]any{
		"path":        created.Path,
		"body":        updatedBody,
		"baseVersion": note.Version,
	})
	writeResp, err := client.Post(server.URL+"/api/notes/write", "application/json", bytes.NewReader(writePayload))
	if err != nil {
		t.Fatal(err)
	}
	defer writeResp.Body.Close()
	if writeResp.StatusCode != http.StatusOK {
		t.Fatalf("write mermaid = %d", writeResp.StatusCode)
	}
	var updated vault.NoteMeta
	if err := json.NewDecoder(writeResp.Body).Decode(&updated); err != nil {
		t.Fatal(err)
	}
	if updated.Title != "SystemFlow" || updated.DisplayTitle != "System Architecture" || updated.Type != "mermaid" {
		t.Fatalf("updated meta = %+v", updated)
	}

	// Stale baseVersion still yields 409 VERSION_CONFLICT.
	staleResp, err := client.Post(server.URL+"/api/notes/write", "application/json", bytes.NewReader(writePayload))
	if err != nil {
		t.Fatal(err)
	}
	staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusConflict {
		t.Fatalf("stale write status = %d, want 409", staleResp.StatusCode)
	}

	// Assets list and query must exclude .mmd.
	assetsResp, err := client.Get(server.URL + "/api/assets")
	if err != nil {
		t.Fatal(err)
	}
	defer assetsResp.Body.Close()
	var assets []vault.AssetMeta
	if err := json.NewDecoder(assetsResp.Body).Decode(&assets); err != nil {
		t.Fatal(err)
	}
	for _, a := range assets {
		if strings.HasSuffix(a.Path, ".mmd") {
			t.Fatalf("/api/assets leaked .mmd: %+v", a)
		}
	}
}

func TestAssetsQueryEndpointAndRawSecurityHTTP(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "inbox", "specs"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"assets/alpha.png":  "PNG",
		"assets/beta.pdf":   "%PDF-1.4",
		"assets/gamma.svg":  `<svg xmlns="http://www.w3.org/2000/svg"/>`,
		"assets/report.docx": "DOCX",
	} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "inbox", "Ref.md"), []byte("![[alpha.png]]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "inbox", "specs", "alpha-design.md"), []byte("[Word报告](assets/report.docx)\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	server, _ := newTestServer(t, config.Config{
		VaultPath:        root,
		DefaultVaultPath: root,
		Bind:             "127.0.0.1:7878",
		AuthToken:        "secret-token",
		BrowseRoots:      []string{root},
	})
	jar := loginAndJar(t, server, "secret-token")
	client := &http.Client{Jar: jar}

	// Page 1 of /api/assets/query
	resp, err := client.Get(server.URL + "/api/assets/query?limit=2&sort=name&order=asc")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/assets/query = %d", resp.StatusCode)
	}
	var page1 vault.AssetQueryResult
	if err := json.NewDecoder(resp.Body).Decode(&page1); err != nil {
		t.Fatal(err)
	}
	if page1.Total != 4 || len(page1.Items) != 2 || page1.NextCursor == nil {
		t.Fatalf("unexpected page1 = %+v", page1)
	}
	if page1.Items[0].Path != "assets/alpha.png" || page1.Items[0].UsedCount != 1 || len(page1.Items[0].UsedIn) != 1 || page1.Items[0].UsedIn[0] != "inbox/Ref.md" {
		t.Fatalf("alpha.png item = %+v", page1.Items[0])
	}
	if page1.CountsByKind["image"] != 2 || page1.CountsByKind["pdf"] != 1 || page1.CountsByKind["svg"] != 1 || page1.CountsByKind["file"] != 1 {
		t.Fatalf("countsByKind = %+v", page1.CountsByKind)
	}

	// Page 2
	resp2, err := client.Get(server.URL + "/api/assets/query?limit=2&sort=name&order=asc&cursor=" + url.QueryEscape(*page1.NextCursor))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var page2 vault.AssetQueryResult
	if err := json.NewDecoder(resp2.Body).Decode(&page2); err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 2 || page2.Items[0].Path != "assets/gamma.svg" || page2.Items[1].Path != "assets/report.docx" || page2.NextCursor != nil {
		t.Fatalf("unexpected page2 = %+v", page2)
	}
	if page2.Items[1].UsedCount != 1 || len(page2.Items[1].UsedIn) != 1 || page2.Items[1].UsedIn[0] != "inbox/specs/alpha-design.md" {
		t.Fatalf("report.docx item = %+v", page2.Items[1])
	}

	// Verify /api/assets/query?q=report.docx returns usedCount=1 and usedIn=["inbox/specs/alpha-design.md"].
	docxResp, err := client.Get(server.URL + "/api/assets/query?q=report.docx")
	if err != nil {
		t.Fatal(err)
	}
	defer docxResp.Body.Close()
	var docxQuery vault.AssetQueryResult
	if err := json.NewDecoder(docxResp.Body).Decode(&docxQuery); err != nil {
		t.Fatal(err)
	}
	if len(docxQuery.Items) != 1 || docxQuery.Items[0].UsedCount != 1 || len(docxQuery.Items[0].UsedIn) != 1 || docxQuery.Items[0].UsedIn[0] != "inbox/specs/alpha-design.md" {
		t.Fatalf("query report.docx = %+v", docxQuery)
	}

	// Bad parameters return 400.
	for _, badURL := range []string{
		"/api/assets/query?limit=0",
		"/api/assets/query?limit=abc",
		"/api/assets/query?sort=bogus",
		"/api/assets/query?order=sideways",
		"/api/assets/query?cursor=not-valid",
	} {
		badResp, err := client.Get(server.URL + badURL)
		if err != nil {
			t.Fatal(err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", badURL, badResp.StatusCode)
		}
	}

	// Legacy /api/assets still returns a JSON array (compatible with zn CLI & store.assetFiles).
	legacyResp, err := client.Get(server.URL + "/api/assets")
	if err != nil {
		t.Fatal(err)
	}
	defer legacyResp.Body.Close()
	var legacy []vault.AssetMeta
	if err := json.NewDecoder(legacyResp.Body).Decode(&legacy); err != nil {
		t.Fatalf("legacy /api/assets did not return array: %v", err)
	}
	if len(legacy) != 4 {
		t.Fatalf("legacy /api/assets count = %d, want 4", len(legacy))
	}
	foundDocx := false
	for _, a := range legacy {
		if a.Path == "assets/report.docx" {
			foundDocx = true
			if a.UsedCount != 1 || len(a.UsedIn) != 1 || a.UsedIn[0] != "inbox/specs/alpha-design.md" {
				t.Fatalf("legacy /api/assets report.docx = %+v", a)
			}
		}
	}
	if !foundDocx {
		t.Fatal("legacy /api/assets missing report.docx")
	}

	// rawAsset security boundary on SVG stays intact.
	rawResp, err := client.Get(server.URL + "/api/assets/raw?path=" + url.QueryEscape("assets/gamma.svg"))
	if err != nil {
		t.Fatal(err)
	}
	rawResp.Body.Close()
	if rawResp.Header.Get("Content-Disposition") != "attachment" ||
		rawResp.Header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatalf("rawAsset security headers degraded: %v", rawResp.Header)
	}
}

func TestMultiProjectAssetsQueryAndMermaidHTTP(t *testing.T) {
	proj, vaultDir := setupIsolatedMaxaProject(t, "proj")
	if resolved, err := filepath.EvalSymlinks(proj); err == nil {
		proj = resolved
		vaultDir = filepath.Join(proj, ".maxa")
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "assets", "hero.png"), []byte("PNG"), 0o600); err != nil {
		t.Fatal(err)
	}
	projectsFile := filepath.Join(t.TempDir(), "projects.json")
	regPayload, _ := json.Marshal(map[string]any{
		"schema": 1,
		"projects": []map[string]any{
			{"project_id": "proj", "slug": "proj", "name": "Proj", "project_root": proj, "enabled": true},
		},
	})
	if err := os.WriteFile(projectsFile, regPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	hostSrv, err := NewMultiProject(nil, config.Config{
		MultiProject:   true,
		ProjectsFile:   projectsFile,
		Bind:           "127.0.0.1:7878",
		AuthToken:      "multi-test-token",
		DisableWatcher: true,
		MaxNoteBytes:   10 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hostSrv.Close()
	router := hostSrv.Router()

	req := httptest.NewRequest("GET", "/p/proj/api/assets/query?limit=10", nil)
	req.RemoteAddr = "127.0.0.1:51234"
	req.Header.Set("Authorization", "Bearer multi-test-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("multi-project /api/assets/query = %d %s", w.Code, w.Body.String())
	}
	var res vault.AssetQueryResult
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if res.Total != 1 || len(res.Items) != 1 || res.Items[0].Path != "assets/hero.png" {
		t.Fatalf("unexpected multi-project asset query result: %+v", res)
	}

	createBody, _ := json.Marshal(map[string]string{"folder": "inbox", "title": "MultiFlow"})
	creq := httptest.NewRequest("POST", "/p/proj/api/mermaid/create", bytes.NewReader(createBody))
	creq.RemoteAddr = "127.0.0.1:51234"
	creq.Header.Set("Authorization", "Bearer multi-test-token")
	creq.Header.Set("Content-Type", "application/json")
	cw := httptest.NewRecorder()
	router.ServeHTTP(cw, creq)
	if cw.Code != http.StatusOK {
		t.Fatalf("multi-project /api/mermaid/create = %d %s", cw.Code, cw.Body.String())
	}
	var created vault.NoteMeta
	if err := json.NewDecoder(cw.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.Path != "MultiFlow.mmd" || created.Type != "mermaid" {
		t.Fatalf("unexpected multi-project created mermaid = %+v", created)
	}
}
