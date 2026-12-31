package httpserver

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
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

func TestMultiProjectGlobalVaultMountAndDualExtensionRoots(t *testing.T) {
	// Set up one registered business project (alpha).
	alphaRoot := t.TempDir()
	alphaVault, err := vault.New(filepath.Join(alphaRoot, ".maxa"), vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(alphaVault.Close)
	extAppliedPolicy(t, alphaRoot)

	// Set up a separate personal global vault (not registered in projects.json).
	globalRoot := t.TempDir()
	gv, err := vault.New(globalRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	gv.Close()
	extWrite(t, filepath.Join(globalRoot, "_meta.yaml"), "name: 全局知识库\n")
	extWrite(t, filepath.Join(globalRoot, "AGENTS.md"), "# Personal Memory\n- Prefer Go tests.\n")

	// Set up dual global extension roots: user overrides builtin.
	userExtRoot := t.TempDir()
	builtinExtRoot := t.TempDir()
	extWrite(t, filepath.Join(builtinExtRoot, "shared-tool/web/extension.json"),
		`{"schema":1,"scope":"singleton","title":"Builtin Shared","module":"main.mjs","views":[{"id":"home","title":"Home"}]}`)
	extWrite(t, filepath.Join(builtinExtRoot, "shared-tool/web/main.mjs"), "export default 'builtin'")
	extWrite(t, filepath.Join(userExtRoot, "shared-tool/web/extension.json"),
		`{"schema":1,"scope":"singleton","title":"User Shared","module":"main.mjs","views":[{"id":"home","title":"Home"}]}`)
	extWrite(t, filepath.Join(userExtRoot, "shared-tool/web/main.mjs"), "export default 'user'")
	extWrite(t, filepath.Join(builtinExtRoot, "builtin-only/web/extension.json"),
		`{"schema":1,"scope":"singleton","title":"Builtin Only","module":"main.mjs","views":[{"id":"panel","title":"Panel"}]}`)
	extWrite(t, filepath.Join(builtinExtRoot, "builtin-only/web/main.mjs"), "export default 'only'")
	// Global-vault workspace extension (scope=project, global_vault=true) allowed on / with {project_root}.
	extWrite(t, filepath.Join(builtinExtRoot, "task-board/web/extension.json"),
		`{"schema":1,"scope":"project","global_vault":true,"title":"Global Tasks","module":"main.mjs","views":[{"id":"board","title":"Board"}],"service":{"command":["sh","-c","echo {project_root}"],"health":"/health"}}`)
	extWrite(t, filepath.Join(builtinExtRoot, "task-board/web/main.mjs"), "export default 'tasks'")
	extWrite(t, filepath.Join(builtinExtRoot, "proj-ext/web/extension.json"),
		`{"schema":1,"title":"Builtin Proj Ext","module":"main.mjs","views":[{"id":"v","title":"V"}]}`)
	extWrite(t, filepath.Join(builtinExtRoot, "proj-ext/web/main.mjs"), "export default 'bp'")
	extWrite(t, filepath.Join(userExtRoot, "proj-ext/web/extension.json"),
		`{"schema":1,"title":"User Proj Ext","module":"main.mjs","views":[{"id":"v","title":"V"}]}`)
	extWrite(t, filepath.Join(userExtRoot, "proj-ext/web/main.mjs"), "export default 'up'")

	reg := &ProjectRegistry{
		Schema:   1,
		Projects: []RegisteredProject{{ProjectID: "alpha", Slug: "alpha", Name: "Alpha", ProjectRoot: alphaRoot, Enabled: true}},
	}
	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, reg)

	t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalRoot)
	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>shell</body></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject:          true,
		ProjectsFile:          regPath,
		GlobalVaultPath:       globalRoot,
		ExtensionsGlobalRoots: []string{userExtRoot, builtinExtRoot},
		AuthToken:             "host-test-token",
		Bind:                  "127.0.0.1:7878",
		MaxNoteBytes:          1024 * 1024,
		MaxAssetBytes:         1024 * 1024,
		DisableWatcher:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })

	// Auth required on root global vault endpoints.
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/notes", "", false), 401)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/maxa/activity-order", "", false), 401)

	// /api/workspace reports has_global_vault: true on root.
	wsRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/workspace", "", true), 200)
	var ws map[string]any
	if err := json.Unmarshal([]byte(wsRaw), &ws); err != nil {
		t.Fatal(err)
	}
	if ws["scope"] != "global" || ws["has_global_vault"] != true {
		t.Fatalf("unexpected workspace: %+v", ws)
	}

	// /api/projects strictly contains only projects.json entries, never the global vault.
	projRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	if strings.Contains(projRaw, globalRoot) || strings.Contains(projRaw, "全局知识库") {
		t.Fatalf("global vault leaked into /api/projects: %s", projRaw)
	}
	var projResp struct {
		Projects []map[string]any `json:"projects"`
	}
	if err := json.Unmarshal([]byte(projRaw), &projResp); err != nil {
		t.Fatal(err)
	}
	if len(projResp.Projects) != 1 || projResp.Projects[0]["slug"] != "alpha" {
		t.Fatalf("unexpected projects: %+v", projResp.Projects)
	}

	// Root notes, search, tasks, comments, links, assets, activity-order.
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "POST", ts.URL+"/api/notes/write",
		`{"path":"inbox/global-note.md","body":"See [[AGENTS]]\n- [ ] Cross-project todo\nUniqueGlobalToken42"}`, true), 200)
	readNote := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/notes/read?path=inbox/global-note.md", "", true), 200)
	if !strings.Contains(readNote, "UniqueGlobalToken42") {
		t.Fatalf("unexpected readNote: %s", readNote)
	}
	searchRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/search/text?q=UniqueGlobalToken42", "", true), 200)
	if !strings.Contains(searchRaw, "global-note.md") {
		t.Fatalf("unexpected search result: %s", searchRaw)
	}
	tasksRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/tasks", "", true), 200)
	if !strings.Contains(tasksRaw, "Cross-project todo") {
		t.Fatalf("unexpected tasks result: %s", tasksRaw)
	}
	linksRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/links/outgoing?path=inbox/global-note.md", "", true), 200)
	if !strings.Contains(linksRaw, "AGENTS") {
		t.Fatalf("unexpected outgoing links: %s", linksRaw)
	}
	// Upload asset to root global vault.
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("file", "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("global-asset-body"))
	_ = mw.Close()
	upReq, err := http.NewRequest("POST", ts.URL+"/api/assets/upload", &mpBuf)
	if err != nil {
		t.Fatal(err)
	}
	upReq.Header.Set("Authorization", "Bearer host-test-token")
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRes, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	upBody := expectMultiStatus(t, upRes, 200)
	var upJSON map[string]any
	if err := json.Unmarshal([]byte(upBody), &upJSON); err != nil {
		t.Fatal(err)
	}
	assetPath, _ := upJSON["path"].(string)
	if assetPath == "" {
		t.Fatalf("missing uploaded asset path: %s", upBody)
	}
	rawAsset := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/assets/raw?path="+assetPath, "", true), 200)
	if rawAsset != "global-asset-body" {
		t.Fatalf("unexpected asset body: %q", rawAsset)
	}
	// Root activity-order writes are retired (no-op deprecated); GET stays read-only.
	putOrderRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "PUT", ts.URL+"/api/maxa/activity-order",
		`{"order":["knowledge","shared-tool/home"]}`, true), 200)
	if !strings.Contains(putOrderRaw, `"deprecated":true`) {
		t.Fatalf("expected deprecated flag on PUT: %s", putOrderRaw)
	}
	metaDisk, err := os.ReadFile(filepath.Join(globalRoot, "_meta.yaml"))
	if err != nil || strings.Contains(string(metaDisk), "shared-tool/home") {
		t.Fatalf("activity order unexpectedly mutated _meta.yaml: %v %s", err, metaDisk)
	}
	extWrite(t, filepath.Join(globalRoot, "_meta.yaml"), "name: 全局知识库\nzennotes:\n  activity_order: [knowledge, shared-tool/home]\n")
	orderRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/maxa/activity-order", "", true), 200)
	if !strings.Contains(orderRaw, `"shared-tool/home"`) {
		t.Fatalf("unexpected legacy activity order: %s", orderRaw)
	}
	// Vault select stays disabled in multi-project mode.
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "POST", ts.URL+"/api/vault/select", `{"path":"/tmp"}`, true), 409)

	// Dual global extension roots: user overrides builtin on / and on /p/alpha/.
	globalExtRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	var globalExt struct {
		Extensions []extension `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(globalExtRaw), &globalExt); err != nil {
		t.Fatal(err)
	}
	if len(globalExt.Extensions) != 3 {
		t.Fatalf("expected 3 global extensions (2 singletons + 1 global_vault), got %+v", globalExt.Extensions)
	}
	titles := map[string]string{}
	for _, e := range globalExt.Extensions {
		titles[e.Name] = e.Title
	}
	if titles["shared-tool"] != "User Shared" || titles["builtin-only"] != "Builtin Only" || titles["task-board"] != "Global Tasks" {
		t.Fatalf("unexpected global extensions result: %+v", titles)
	}
	if _, leaked := titles["proj-ext"]; leaked {
		t.Fatalf("regular project extension leaked onto /: %+v", globalExt.Extensions)
	}
	discovered, err := s.host.globalExtensions()
	if err != nil {
		t.Fatal(err)
	}
	var foundTaskBoard *extension
	for i := range discovered {
		if discovered[i].Name == "task-board" {
			foundTaskBoard = &discovered[i]
		}
	}
	if foundTaskBoard == nil || foundTaskBoard.Error != nil || foundTaskBoard.project != globalRoot || foundTaskBoard.instanceKey != "global_vault\x00task-board" {
		t.Fatalf("task-board binding mismatch: %+v (want project=%q)", foundTaskBoard, globalRoot)
	}
	// Invalid global_vault on singleton scope fails manifest validation.
	extWrite(t, filepath.Join(userExtRoot, "bad-gv/web/extension.json"),
		`{"schema":1,"scope":"singleton","global_vault":true,"title":"Bad","module":"main.mjs","views":[{"id":"v","title":"V"}]}`)
	extWrite(t, filepath.Join(userExtRoot, "bad-gv/web/main.mjs"), "export default 'bad'")
	badList, _ := s.host.globalExtensions()
	foundBad := false
	for _, e := range badList {
		if e.Name == "bad-gv" && e.Error != nil && strings.Contains(*e.Error, "global_vault is only allowed for project scope") {
			foundBad = true
		}
	}
	if !foundBad {
		t.Fatalf("expected singleton+global_vault validation error, got %+v", badList)
	}
	sharedJS := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/shared-tool/web/main.mjs", "", true), 200)
	if !strings.Contains(sharedJS, "'user'") {
		t.Fatalf("expected user module content, got %s", sharedJS)
	}

	projExtRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/ext", "", true), 200)
	var projExt struct {
		Extensions []extension `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(projExtRaw), &projExt); err != nil {
		t.Fatal(err)
	}
	foundProjOverride := false
	for _, e := range projExt.Extensions {
		if e.Name == "proj-ext" {
			foundProjOverride = e.Title == "User Proj Ext"
		}
	}
	if !foundProjOverride {
		t.Fatalf("expected user proj-ext override on /p/alpha/, got %+v", projExt.Extensions)
	}

	// eligibleProject rejects HOME and global vault.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	if err := eligibleProject(fakeHome); err == nil {
		t.Fatal("eligibleProject accepted HOME")
	}
	if err := eligibleProject(globalRoot); err == nil {
		t.Fatal("eligibleProject accepted GlobalVaultPath")
	}
}

func TestMultiProjectGlobalVaultMissingAndFailClosedGuards(t *testing.T) {
	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, &ProjectRegistry{Schema: 1, Projects: []RegisteredProject{}})
	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>shell</body></html>")}}

	// Missing GlobalVaultPath gracefully starts with has_global_vault: false and 404 on /api/notes.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	s, err := NewMultiProject(static, config.Config{
		MultiProject:    true,
		ProjectsFile:    regPath,
		GlobalVaultPath: missing,
		AuthToken:       "host-test-token",
		Bind:            "127.0.0.1:7878",
	})
	if err != nil {
		t.Fatalf("missing global vault should not fail startup: %v", err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })
	body := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/workspace", "", true), 200)
	if !strings.Contains(body, `"has_global_vault":false`) {
		t.Fatalf("expected has_global_vault:false, got %s", body)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/notes", "", true), 404)

	// Symlink GlobalVaultPath fails closed.
	targetDir := t.TempDir()
	symPath := filepath.Join(t.TempDir(), "sym-global")
	if err := os.Symlink(targetDir, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := NewMultiProject(static, config.Config{
		MultiProject:    true,
		ProjectsFile:    regPath,
		GlobalVaultPath: symPath,
		AuthToken:       "host-test-token",
	}); err == nil {
		t.Fatal("symlink GlobalVaultPath must fail closed")
	}

	// HOME GlobalVaultPath fails closed.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	if _, err := NewMultiProject(static, config.Config{
		MultiProject:    true,
		ProjectsFile:    regPath,
		GlobalVaultPath: fakeHome,
		AuthToken:       "host-test-token",
	}); err == nil {
		t.Fatal("HOME GlobalVaultPath must fail closed")
	}
}

func TestMultiProjectGlobalVaultHotReloadRevokesServiceSlot(t *testing.T) {
	globalRoot := t.TempDir()
	gv, err := vault.New(globalRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	gv.Close()

	extRoot := t.TempDir()
	pkg := filepath.Join(extRoot, "gv-tool")
	m := extensionManifest{
		Schema:      1,
		Scope:       "project",
		GlobalVault: true,
		Title:       "GV Tool",
		Module:      "main.mjs",
		Styles:      []string{"style.css"},
		Views:       []extensionView{{ID: "main", Title: "Main"}},
		Service: &extensionService{
			Command: []string{os.Args[0], "-test.run=^TestExtensionServiceStub$", "--", "{port}", "{root}", "{project_root}", "ok"},
			Health:  "/health",
		},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	extWrite(t, filepath.Join(pkg, "web/extension.json"), string(raw))
	extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({version: 1})")
	extWrite(t, filepath.Join(pkg, "web/style.css"), ".gv{color:white}")

	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, &ProjectRegistry{Schema: 1, Projects: []RegisteredProject{}})
	t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalRoot)
	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>shell</body></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject:          true,
		ProjectsFile:          regPath,
		GlobalVaultPath:       globalRoot,
		ExtensionsGlobalRoots: []string{extRoot},
		AuthToken:             "host-test-token",
		Bind:                  "127.0.0.1:7878",
		DisableWatcher:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })

	// 1. First request boots the global_vault extension service and returns 200.
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/gv-tool/svc/inspect", "", true), 200)

	// Verify log reference uses host log directory when logDir is set on global_vault extensions.
	if got := extensionLogReference(extension{Name: "gv-tool", Scope: "project", GlobalVault: true, logDir: "/host/web-extensions"}); got != "host:web-extensions/gv-tool.log" {
		t.Fatalf("unexpected log reference: %q", got)
	}

	// 2. Edit static assets so e.Version changes, then trigger extension refresh & proxy again.
	extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({version: 2})")
	extWrite(t, filepath.Join(pkg, "web/style.css"), ".gv{color:#0a84ff;padding:8px}")
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/gv-tool/svc/inspect", "", true), 200)

	startsBytes, err := os.ReadFile(filepath.Join(pkg, "starts"))
	if err != nil {
		t.Fatal(err)
	}
	starts := strings.Fields(string(startsBytes))
	if len(starts) != 2 {
		t.Fatalf("expected service restart after static asset change (2 starts), got %d (%v)", len(starts), starts)
	}

	// 3. Verify removing the extension revokes the global_vault slot cleanly.
	if err := os.RemoveAll(pkg); err != nil {
		t.Fatal(err)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	s.extensions.mu.Lock()
	_, stillPresent := s.extensions.slots["global_vault\x00gv-tool"]
	s.extensions.mu.Unlock()
	if stillPresent {
		t.Fatal("global_vault slot was not revoked after extension removal")
	}
}

func TestMultiProjectGlobalVaultCreateItemsFiltering(t *testing.T) {
	globalRoot := t.TempDir()
	gv, err := vault.New(globalRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	gv.Close()

	extRoot := t.TempDir()
	extWrite(t, filepath.Join(extRoot, "proj-admin/web/extension.json"), `{
		"schema": 1,
		"scope": "project",
		"global_vault": true,
		"title": "Project Admin",
		"module": "main.mjs",
		"views": [
			{"id": "overview", "title": "Overview"},
			{"id": "files", "title": "Files", "global_vault": false}
		],
		"create_items": [
			{"id": "new-overview", "title": "Overview Entry", "workspaces": ["global", "project"], "action": {"kind": "open_view", "view": "overview", "query": {"create": "1"}}},
			{"id": "new-file", "title": "Code File", "workspaces": ["project"], "action": {"kind": "open_view", "view": "files", "query": {"create": "file"}}},
			{"id": "global-draft", "title": "Global Draft", "workspaces": ["global"], "action": {"kind": "chat_draft", "prompt": "Draft in global"}}
		]
	}`)
	extWrite(t, filepath.Join(extRoot, "proj-admin/web/main.mjs"), "export default 'ok'")
	extWrite(t, filepath.Join(extRoot, "bad-gv-create/web/extension.json"), `{
		"schema": 1,
		"scope": "project",
		"global_vault": true,
		"title": "Bad GV Create",
		"module": "main.mjs",
		"views": [{"id": "files", "title": "Files", "global_vault": false}],
		"create_items": [
			{"id": "illegal", "title": "Illegal", "workspaces": ["global", "project"], "action": {"kind": "open_view", "view": "files"}}
		]
	}`)
	extWrite(t, filepath.Join(extRoot, "bad-gv-create/web/main.mjs"), "export default 'bad'")

	alphaRoot := t.TempDir()
	alphaVault, err := vault.New(filepath.Join(alphaRoot, ".maxa"), vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(alphaVault.Close)
	extAppliedPolicy(t, alphaRoot)

	reg := &ProjectRegistry{
		Schema:   1,
		Projects: []RegisteredProject{{ProjectID: "alpha", Slug: "alpha", Name: "Alpha", ProjectRoot: alphaRoot, Enabled: true}},
	}
	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, reg)

	t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalRoot)
	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>shell</body></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject:          true,
		ProjectsFile:          regPath,
		GlobalVaultPath:       globalRoot,
		ExtensionsGlobalRoots: []string{extRoot},
		AuthToken:             "host-test-token",
		Bind:                  "127.0.0.1:7878",
		DisableWatcher:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })

	globalRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	var globalResp struct {
		Extensions []extension `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(globalRaw), &globalResp); err != nil {
		t.Fatal(err)
	}
	byName := map[string]extension{}
	for _, e := range globalResp.Extensions {
		byName[e.Name] = e
	}
	pa := byName["proj-admin"]
	if pa.Error != nil {
		t.Fatalf("unexpected proj-admin error: %+v", pa)
	}
	if len(pa.CreateItems) != 2 || pa.CreateItems[0].ID != "new-overview" || pa.CreateItems[1].ID != "global-draft" {
		t.Fatalf("expected global /api/ext to keep only global create_items, got %+v", pa.CreateItems)
	}
	if bad := byName["bad-gv-create"]; bad.Error == nil || !strings.Contains(*bad.Error, "global_vault=false") {
		t.Fatalf("expected bad-gv-create error on global_vault=false target, got %+v", bad)
	}

	projRaw := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/ext", "", true), 200)
	var projResp struct {
		Extensions []extension `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(projRaw), &projResp); err != nil {
		t.Fatal(err)
	}
	foundProj := false
	for _, e := range projResp.Extensions {
		if e.Name == "proj-admin" {
			foundProj = true
			if e.Error != nil || len(e.CreateItems) != 3 {
				t.Fatalf("expected project /p/alpha/api/ext to return all 3 create_items, got %+v", e)
			}
		}
	}
	if !foundProj {
		t.Fatalf("expected proj-admin on /p/alpha/api/ext, got %+v", projResp.Extensions)
	}
}
