package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/schedule"
	"github.com/ZenNotes/znserver/internal/vault"
)

func TestWorkspaceHasPipelinesFlag(t *testing.T) {
	projDir := t.TempDir()
	if real, err := filepath.EvalSymlinks(projDir); err == nil {
		projDir = real
	}
	vaultDir := filepath.Join(projDir, ".maxa")
	v, err := vault.New(vaultDir, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	s := New(v, nil, nil, config.Config{
		VaultPath: vaultDir,
		Bind:      "127.0.0.1:7878",
		AuthToken: "tok",
	})
	router := s.Router()

	getHasPipelines := func() bool {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/workspace", nil)
		r.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/workspace = %d %s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		b, ok := out["has_pipelines"].(bool)
		if !ok {
			t.Fatalf("missing boolean has_pipelines in %+v", out)
		}
		return b
	}

	if getHasPipelines() {
		t.Fatal("expected has_pipelines=false without pipelines/")
	}
	pDir := filepath.Join(vaultDir, "pipelines")
	if err := os.MkdirAll(pDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, "index.md"), []byte("# Pipelines\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if getHasPipelines() {
		t.Fatal("expected has_pipelines=false with only index.md")
	}
	flowPath := filepath.Join(pDir, "demo-flow.md")
	if err := os.WriteFile(flowPath, []byte("---\ntitle: Demo\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !getHasPipelines() {
		t.Fatal("expected has_pipelines=true with demo-flow.md")
	}
	if err := os.Remove(flowPath); err != nil {
		t.Fatal(err)
	}
	if getHasPipelines() {
		t.Fatal("expected has_pipelines=false after removing demo-flow.md")
	}
}

func TestGlobalVaultScheduleCRUDFilteringAndNoLegacyCache(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MAXA_STATE_DIR", "")
	dataDir := t.TempDir()
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	alphaRoot, alphaVault := setupIsolatedMaxaProject(t, "alpha-proj")
	if real, err := filepath.EvalSymlinks(alphaRoot); err == nil {
		alphaRoot = real
		alphaVault = filepath.Join(alphaRoot, ".maxa")
	}
	if err := os.WriteFile(filepath.Join(alphaVault, "_meta.yaml"), []byte("alias: Alpha别名\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(alphaVault, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alphaVault, "tasks", "state.yaml"), []byte("currentTag: master\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedProjectTask(t, alphaVault, "master", "task_001",
		"name: \"Task Gantt 1\"\nstatus: pending\npriority: high\ndependencies: []\nupdated: \"2026-12-20T00:00:00Z\"\n",
		"# Plan\n", "- [ ] ship\n",
	)

	globalRoot := t.TempDir()
	if real, err := filepath.EvalSymlinks(globalRoot); err == nil {
		globalRoot = real
	}
	gv, err := vault.New(globalRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	gv.Close()

	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, &ProjectRegistry{
		Schema: 1,
		Projects: []RegisteredProject{
			{ProjectID: "alpha", Slug: "alpha", Name: "Alpha", ProjectRoot: alphaRoot, Enabled: true},
		},
	})
	t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalRoot)

	s, err := NewMultiProject(nil, config.Config{
		MultiProject:    true,
		ProjectsFile:    regPath,
		GlobalVaultPath: globalRoot,
		AuthToken:       "host-tok",
		Bind:            "127.0.0.1:7878",
		MaxaDataDir:     dataDir,
		DisableWatcher:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	router := s.Router()

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50001"
		r.Header.Set("Authorization", "Bearer host-tok")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// Project route must reject global event creation.
	if w := doReq("POST", "/p/alpha/api/maxa/schedule/events", `{"title":"x","start_at":"2026-12-23T10:00:00+08:00","end_at":"2026-12-23T11:00:00+08:00"}`); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected project /events to be unavailable, got %d", w.Code)
	}

	// Create global personal event & alpha meeting event.
	wCreate1 := doReq("POST", "/api/maxa/schedule/events", `{
		"id":"2026-12-23-focus-deep",
		"kind":"personal",
		"title":"深度写作窗口",
		"start_at":"2026-12-23T09:00:00+08:00",
		"end_at":"2026-12-23T11:00:00+08:00",
		"project_slug":"global",
		"agenda":"完成周报初稿\n"
	}`)
	if wCreate1.Code != http.StatusCreated {
		t.Fatalf("POST personal event = %d %s", wCreate1.Code, wCreate1.Body.String())
	}
	// Duplicate ID returns 409.
	if wDup := doReq("POST", "/api/maxa/schedule/events", `{
		"id":"2026-12-23-focus-deep",
		"kind":"personal",
		"title":"重复",
		"start_at":"2026-12-23T09:00:00+08:00",
		"end_at":"2026-12-23T11:00:00+08:00"
	}`); wDup.Code != http.StatusConflict {
		t.Fatalf("duplicate POST = %d, want 409", wDup.Code)
	}
	wCreate2 := doReq("POST", "/api/maxa/schedule/events", `{
		"id":"2026-12-23-alpha-review",
		"kind":"meeting",
		"title":"Alpha 架构评审",
		"start_at":"2026-12-23T14:00:00+08:00",
		"end_at":"2026-12-23T15:00:00+08:00",
		"project_slug":"alpha",
		"participants":["architect"]
	}`)
	if wCreate2.Code != http.StatusCreated {
		t.Fatalf("POST alpha event = %d %s", wCreate2.Code, wCreate2.Body.String())
	}
	var createdAlpha schedule.GlobalBooking
	if err := json.Unmarshal(wCreate2.Body.Bytes(), &createdAlpha); err != nil {
		t.Fatal(err)
	}
	if createdAlpha.ProjectName != "Alpha别名" || createdAlpha.ProjectRoot != alphaRoot {
		t.Fatalf("unexpected alpha booking metadata: %+v", createdAlpha)
	}

	// GET root schedule with RFC3339 bounds and project filters.
	wAll := doReq("GET", "/api/maxa/schedule?from=2026-12-23T00:00:00%2B08:00&to=2026-12-24T00:00:00%2B08:00", "")
	if wAll.Code != http.StatusOK {
		t.Fatalf("GET global schedule = %d %s", wAll.Code, wAll.Body.String())
	}
	var snapAll GlobalScheduleSnapshotResponse
	if err := json.Unmarshal(wAll.Body.Bytes(), &snapAll); err != nil {
		t.Fatal(err)
	}
	if snapAll.Scope != "global" || len(snapAll.Events) != 2 || len(snapAll.ProjectOptions) < 2 {
		t.Fatalf("unexpected snapAll: %+v", snapAll)
	}
	wGlobalOnly := doReq("GET", "/api/maxa/schedule?project=global", "")
	var snapGlobal GlobalScheduleSnapshotResponse
	_ = json.Unmarshal(wGlobalOnly.Body.Bytes(), &snapGlobal)
	if len(snapGlobal.Events) != 1 || snapGlobal.Events[0].ID != "2026-12-23-focus-deep" {
		t.Fatalf("unexpected global-only events: %+v", snapGlobal.Events)
	}
	wAlphaOnly := doReq("GET", "/api/maxa/schedule?project=alpha", "")
	var snapAlpha GlobalScheduleSnapshotResponse
	_ = json.Unmarshal(wAlphaOnly.Body.Bytes(), &snapAlpha)
	if len(snapAlpha.Events) != 1 || snapAlpha.Events[0].ID != "2026-12-23-alpha-review" {
		t.Fatalf("unexpected alpha-only events: %+v", snapAlpha.Events)
	}

	// PATCH with stale baseVersion -> 409; valid baseVersion -> 200.
	if wStale := doReq("PATCH", "/api/maxa/schedule/events/2026-12-23-alpha-review", `{"baseVersion":"bad","title":"改名"}`); wStale.Code != http.StatusConflict {
		t.Fatalf("stale PATCH = %d, want 409", wStale.Code)
	}
	wPatch := doReq("PATCH", "/api/maxa/schedule/events/2026-12-23-alpha-review",
		`{"baseVersion":"`+createdAlpha.Version+`","start_at":"2026-12-23T15:00:00+08:00","end_at":"2026-12-23T16:00:00+08:00","minutes_ref":"meetings/2026-12-23-alpha-review.md"}`)
	if wPatch.Code != http.StatusOK {
		t.Fatalf("PATCH event = %d %s", wPatch.Code, wPatch.Body.String())
	}

	// Global availability lives in <globalRoot>/schedule/availability.yaml & masks on /p/alpha/.
	wPutAvail := doReq("PUT", "/api/maxa/schedule/availability",
		`{"baseVersion":"","availability":{"version":1,"timezone":"Asia/Shanghai","weekly_hours":{"wed":[{"start":"09:00","end":"12:00"}]},"focus_blocks":[],"date_overrides":{},"buffer_minutes":10,"reminder_lead_minutes":[15]}}`)
	if wPutAvail.Code != http.StatusOK {
		t.Fatalf("PUT global availability = %d %s", wPutAvail.Code, wPutAvail.Body.String())
	}
	availPath := filepath.Join(globalRoot, "schedule", "availability.yaml")
	if runtime.GOOS != "windows" {
		st, err := os.Stat(availPath)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("global availability.yaml missing or wrong mode: %v %v", st, err)
		}
	}
	wAlphaAvail := doReq("GET", "/p/alpha/api/maxa/schedule/availability?from=2026-12-23T00:00:00%2B08:00&to=2026-12-24T00:00:00%2B08:00", "")
	if wAlphaAvail.Code != http.StatusOK {
		t.Fatalf("GET alpha availability = %d %s", wAlphaAvail.Code, wAlphaAvail.Body.String())
	}
	if strings.Contains(wAlphaAvail.Body.String(), "深度写作窗口") || !strings.Contains(wAlphaAvail.Body.String(), "Alpha 架构评审") {
		t.Fatalf("alpha availability masking wrong: %s", wAlphaAvail.Body.String())
	}

	// Verify NO global-bookings.json was ever written!
	if _, err := os.Stat(filepath.Join(dataDir, "schedule", "global-bookings.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy global-bookings.json must NOT be created in global vault mode (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(globalRoot, "schedule", "global-bookings.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy global-bookings.json must NOT be created in globalRoot (err=%v)", err)
	}

	// Project GET /p/alpha/api/maxa/schedule/tasks works for task-admin Gantt.
	wTasks := doReq("GET", "/p/alpha/api/maxa/schedule/tasks?tag=master", "")
	if wTasks.Code != http.StatusOK || !strings.Contains(wTasks.Body.String(), "Task Gantt 1") {
		t.Fatalf("GET alpha schedule/tasks = %d %s", wTasks.Code, wTasks.Body.String())
	}

	// DELETE enforces confirm=true and removes booking file.
	if wDelNo := doReq("DELETE", "/api/maxa/schedule/events/2026-12-23-focus-deep", ""); wDelNo.Code != http.StatusBadRequest {
		t.Fatalf("DELETE without confirm = %d, want 400", wDelNo.Code)
	}
	if wDelOk := doReq("DELETE", "/api/maxa/schedule/events/2026-12-23-focus-deep?confirm=true", ""); wDelOk.Code != http.StatusOK {
		t.Fatalf("DELETE with confirm = %d %s", wDelOk.Code, wDelOk.Body.String())
	}
	if _, err := os.Stat(filepath.Join(globalRoot, "schedule", "bookings", "2026-12-23-focus-deep.md")); !os.IsNotExist(err) {
		t.Fatalf("deleted booking file still exists")
	}
}

func TestGlobalVaultSessionAndSignalRadarExtensions(t *testing.T) {
	alphaRoot := t.TempDir()
	betaRoot := t.TempDir()
	for _, r := range []string{alphaRoot, betaRoot} {
		v, err := vault.New(filepath.Join(r, ".maxa"), vault.Options{})
		if err != nil {
			t.Fatal(err)
		}
		v.Close()
	}
	extAppliedPolicy(t, alphaRoot)
	extAppliedPolicy(t, betaRoot, "signal-radar")

	globalRoot := t.TempDir()
	gv, err := vault.New(globalRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	gv.Close()

	extRoot := t.TempDir()
	extWrite(t, filepath.Join(extRoot, "session/web/extension.json"),
		`{"schema":1,"scope":"project","global_vault":true,"title":"Maxa","module":"index.js","views":[{"id":"dashboard","title":"仪表盘"}],"order":10}`)
	extWrite(t, filepath.Join(extRoot, "session/web/index.js"), "export default {}")
	extWrite(t, filepath.Join(extRoot, "signal-radar/web/extension.json"),
		`{"schema":1,"scope":"project","global_vault":true,"title":"信号采集","module":"index.js","views":[{"id":"radar","title":"信号采集"}],"order":30}`)
	extWrite(t, filepath.Join(extRoot, "signal-radar/web/index.js"), "export default {}")

	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, &ProjectRegistry{
		Schema: 1,
		Projects: []RegisteredProject{
			{ProjectID: "alpha", Slug: "alpha", Name: "Alpha", ProjectRoot: alphaRoot, Enabled: true},
			{ProjectID: "beta", Slug: "beta", Name: "Beta", ProjectRoot: betaRoot, Enabled: true},
		},
	})
	t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalRoot)
	static := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject:          true,
		ProjectsFile:          regPath,
		GlobalVaultPath:       globalRoot,
		ExtensionsGlobalRoots: []string{extRoot},
		AuthToken:             "ext-tok",
		DisableWatcher:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })

	// Root / discovers both session and signal-radar bound to globalRoot.
	rootExt, err := s.host.globalExtensions()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]extension{}
	for _, e := range rootExt {
		byName[e.Name] = e
	}
	for _, name := range []string{"session", "signal-radar"} {
		e, ok := byName[name]
		if !ok || e.Error != nil || e.project != globalRoot || e.instanceKey != "global_vault\x00"+name {
			t.Fatalf("extension %s binding wrong on /: %+v", name, e)
		}
	}

	req := func(url string) []extension {
		t.Helper()
		r, _ := http.NewRequest("GET", url, nil)
		r.Header.Set("Authorization", "Bearer ext-tok")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("GET %s = %d", url, res.StatusCode)
		}
		var out struct {
			Extensions []extension `json:"extensions"`
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Extensions
	}

	alphaExts := req(ts.URL + "/p/alpha/api/ext")
	if len(alphaExts) != 2 {
		t.Fatalf("expected 2 extensions on /p/alpha, got %+v", alphaExts)
	}
	betaExts := req(ts.URL + "/p/beta/api/ext")
	if len(betaExts) != 1 || betaExts[0].Name != "session" {
		t.Fatalf("expected signal-radar disabled on /p/beta, got %+v", betaExts)
	}
}
