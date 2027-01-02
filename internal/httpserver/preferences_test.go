package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/coder/websocket"
)

func doJSONRequest(t *testing.T, method, url, body, token string) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, strings.TrimSpace(string(raw))
}

func newTestMultiProjectPrefsServer(t *testing.T, globalRoot string) (*Server, *httptest.Server, string) {
	t.Helper()
	alphaRoot := t.TempDir()
	alphaVault, err := vault.New(filepath.Join(alphaRoot, ".maxa"), vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	alphaVault.Close()
	extAppliedPolicy(t, alphaRoot)

	if globalRoot != "" {
		gv, err := vault.New(globalRoot, vault.Options{})
		if err != nil {
			t.Fatal(err)
		}
		gv.Close()
		t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalRoot)
	} else {
		t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", "")
	}

	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, &ProjectRegistry{
		Schema:   1,
		Projects: []RegisteredProject{{ProjectID: "alpha", Slug: "alpha", Name: "Alpha", ProjectRoot: alphaRoot, Enabled: true}},
	})
	static := fstest.MapFS{"index.html": {Data: []byte("<html><body>shell</body></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject:    true,
		ProjectsFile:    regPath,
		GlobalVaultPath: globalRoot,
		AuthToken:       "prefs-token",
		Bind:            "127.0.0.1:7878",
		DisableWatcher:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })
	return s, ts, alphaRoot
}

func TestGlobalPreferencesCRUDMergeDeleteAndFallback(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// Empty GlobalVaultPath falls back to ~/.zennotes/preferences.json.
	_, ts, _ := newTestMultiProjectPrefsServer(t, "")
	url := ts.URL + "/api/preferences"

	if status, _ := doJSONRequest(t, http.MethodGet, url, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("unauth GET status = %d", status)
	}
	if status, _ := doJSONRequest(t, http.MethodPatch, url, `{}`, ""); status != http.StatusUnauthorized {
		t.Fatalf("unauth PATCH status = %d", status)
	}

	status, body := doJSONRequest(t, http.MethodGet, url, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("GET absent %d %s", status, body)
	}
	var initial globalPreferencesResponse
	if err := json.Unmarshal([]byte(body), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Revision != 0 || initial.UpdatedAt != "" || len(initial.Preferences) != 0 || initial.Preferences == nil {
		t.Fatalf("unexpected initial response: %+v", initial)
	}
	fallbackPath := filepath.Join(fakeHome, ".zennotes", "preferences.json")
	if _, err := os.Stat(fallbackPath); !os.IsNotExist(err) {
		t.Fatalf("GET created file: %v", err)
	}

	// Patch envelope form.
	status, body = doJSONRequest(t, http.MethodPatch, url, `{"patch":{"theme":"dark","fontSize":15,"keep":true}}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("PATCH %d %s", status, body)
	}
	var p1 globalPreferencesResponse
	if err := json.Unmarshal([]byte(body), &p1); err != nil {
		t.Fatal(err)
	}
	if p1.Revision != 1 || p1.UpdatedAt == "" || p1.Preferences["theme"] != "dark" || p1.Preferences["keep"] != true {
		t.Fatalf("unexpected patch1: %+v", p1)
	}
	fi, err := os.Stat(fallbackPath)
	if err != nil {
		t.Fatalf("fallback file missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
	}

	// Direct top-level map shallow merge + null deletion.
	status, body = doJSONRequest(t, http.MethodPatch, url, `{"theme":"light","fontSize":null,"sidebar":"left"}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("direct PATCH %d %s", status, body)
	}
	var p2 globalPreferencesResponse
	if err := json.Unmarshal([]byte(body), &p2); err != nil {
		t.Fatal(err)
	}
	if p2.Revision != 2 || p2.Preferences["theme"] != "light" || p2.Preferences["sidebar"] != "left" || p2.Preferences["keep"] != true {
		t.Fatalf("unexpected patch2: %+v", p2)
	}
	if _, exists := p2.Preferences["fontSize"]; exists {
		t.Fatalf("null patch did not delete fontSize: %+v", p2.Preferences)
	}

	// resetKeys deletes keys and wins over patch entry for same key.
	status, body = doJSONRequest(t, http.MethodPatch, url, `{"patch":{"sidebar":"right","newKey":"ok"},"resetKeys":["keep","sidebar"]}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("resetKeys PATCH %d %s", status, body)
	}
	var p3 globalPreferencesResponse
	if err := json.Unmarshal([]byte(body), &p3); err != nil {
		t.Fatal(err)
	}
	if p3.Revision != 3 || p3.Preferences["newKey"] != "ok" || p3.Preferences["theme"] != "light" {
		t.Fatalf("unexpected patch3: %+v", p3)
	}
	if _, exists := p3.Preferences["keep"]; exists {
		t.Fatalf("resetKeys did not delete keep: %+v", p3.Preferences)
	}
	if _, exists := p3.Preferences["sidebar"]; exists {
		t.Fatalf("resetKeys did not override patch for sidebar: %+v", p3.Preferences)
	}

	// Invalid request payloads fail with 400 without bumping revision.
	for _, bad := range []string{
		`null`,
		`[]`,
		`{} {}`,
		`{"patch":{"a":1},"extra":2}`,
		`{"patch":123}`,
		`{"resetKeys":"theme"}`,
		`{"resetKeys":[null]}`,
		`{"resetKeys":[""]}`,
		`{"resetKeys":[42]}`,
		`{"":"empty-key"}`,
	} {
		if st, resp := doJSONRequest(t, http.MethodPatch, url, bad, "prefs-token"); st != http.StatusBadRequest {
			t.Fatalf("bad body %s -> %d %s, want 400", bad, st, resp)
		}
	}
	status, body = doJSONRequest(t, http.MethodGet, url, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("GET after bad requests %d %s", status, body)
	}
	var check globalPreferencesResponse
	if err := json.Unmarshal([]byte(body), &check); err != nil {
		t.Fatal(err)
	}
	if check.Revision != 3 {
		t.Fatalf("invalid request modified revision: %+v", check)
	}
}

func TestSingleProjectPreferencesShape(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	s, ts, _, _ := extServer(t, "tok", "")
	_ = s
	url := ts.URL + "/api/preferences"

	status, body := doJSONRequest(t, http.MethodGet, url, "", "tok")
	if status != http.StatusOK {
		t.Fatalf("GET %d %s", status, body)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"scope", "revision", "globalRevision", "updatedAt", "preferences", "global", "overrides", "effective"} {
		if _, ok := raw[field]; !ok {
			t.Fatalf("missing field %q in single-project response: %s", field, body)
		}
	}
	overrides, ok := raw["overrides"].(map[string]any)
	if !ok || len(overrides) != 0 {
		t.Fatalf("expected empty overrides object, got %#v", raw["overrides"])
	}

	status, body = doJSONRequest(t, http.MethodPatch, url, `{"patch":{"theme":"sepia"}}`, "tok")
	if status != http.StatusOK {
		t.Fatalf("PATCH %d %s", status, body)
	}
	var resp singleProjectPreferencesResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Scope != "global" || resp.Revision != 1 || resp.GlobalRevision != 1 || resp.Preferences["theme"] != "sepia" || resp.Effective["theme"] != "sepia" || len(resp.Overrides) != 0 {
		t.Fatalf("unexpected single-project PATCH response: %+v", resp)
	}
}

func TestPreferencesActivityMruCapAndSizeGuard(t *testing.T) {
	globalRoot := t.TempDir()
	_, ts, _ := newTestMultiProjectPrefsServer(t, globalRoot)
	url := ts.URL + "/api/preferences"

	// 160 numeric timestamps: only the 128 highest should survive.
	mru := make(map[string]int64, 160)
	for i := 1; i <= 160; i++ {
		mru[fmt.Sprintf("act/%03d", i)] = int64(1700000000000 + i*1000)
	}
	payload, _ := json.Marshal(map[string]any{"patch": map[string]any{"activityMruTimestamps": mru}})
	status, body := doJSONRequest(t, http.MethodPatch, url, string(payload), "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("PATCH mru %d %s", status, body)
	}
	var resp globalPreferencesResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	kept, ok := resp.Preferences["activityMruTimestamps"].(map[string]any)
	if !ok || len(kept) != 128 {
		t.Fatalf("expected 128 activityMruTimestamps entries, got %d", len(kept))
	}
	if _, hasOld := kept["act/001"]; hasOld {
		t.Fatal("oldest entry act/001 was not evicted")
	}
	if _, hasOldestKept := kept["act/033"]; !hasOldestKept {
		t.Fatal("expected act/033 to be kept")
	}
	if _, hasNew := kept["act/160"]; !hasNew {
		t.Fatal("newest entry act/160 missing")
	}

	// 140 RFC3339 timestamps also trim to most recent 128.
	mruISO := make(map[string]string, 140)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 140; i++ {
		mruISO[fmt.Sprintf("iso/%03d", i)] = base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
	}
	payloadISO, _ := json.Marshal(map[string]any{"activityMruTimestamps": mruISO})
	status, body = doJSONRequest(t, http.MethodPatch, url, string(payloadISO), "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("PATCH iso mru %d %s", status, body)
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	keptISO := resp.Preferences["activityMruTimestamps"].(map[string]any)
	if len(keptISO) != 128 {
		t.Fatalf("expected 128 ISO entries, got %d", len(keptISO))
	}
	if _, hasOld := keptISO["iso/012"]; hasOld {
		t.Fatal("old ISO entry iso/012 was not evicted")
	}
	if _, hasNew := keptISO["iso/013"]; !hasNew {
		t.Fatal("expected ISO entry iso/013 to be kept")
	}

	// 64 KiB guard rejects oversized payload without mutating stored file.
	prefPath := filepath.Join(globalRoot, ".zennotes", "preferences.json")
	before, err := os.ReadFile(prefPath)
	if err != nil {
		t.Fatal(err)
	}
	oversized, _ := json.Marshal(map[string]any{"patch": map[string]any{"blob": strings.Repeat("x", maxPreferencesBytes)}})
	if status, _ := doJSONRequest(t, http.MethodPatch, url, string(oversized), "prefs-token"); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PATCH status = %d, want 413", status)
	}
	afterOversized, err := os.ReadFile(prefPath)
	if err != nil || string(afterOversized) != string(before) {
		t.Fatalf("oversized PATCH modified stored file: %v", err)
	}
	// Cumulative overflow: a valid ~36 KiB patch + another ~36 KiB patch exceeds 64 KiB.
	part1, _ := json.Marshal(map[string]any{"patch": map[string]any{"part1": strings.Repeat("a", 36<<10)}})
	if status, b := doJSONRequest(t, http.MethodPatch, url, string(part1), "prefs-token"); status != http.StatusOK {
		t.Fatalf("part1 PATCH %d %s", status, b)
	}
	part2, _ := json.Marshal(map[string]any{"patch": map[string]any{"part2": strings.Repeat("b", 36<<10)}})
	if status, _ := doJSONRequest(t, http.MethodPatch, url, string(part2), "prefs-token"); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("cumulative overflow PATCH status = %d, want 413", status)
	}
	storedRaw, err := os.ReadFile(prefPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(storedRaw), "part2") {
		t.Fatal("rejected cumulative patch persisted part2")
	}
}

func TestProjectPreferencesSparseOverridesAndReset(t *testing.T) {
	globalRoot := t.TempDir()
	_, ts, alphaRoot := newTestMultiProjectPrefsServer(t, globalRoot)
	globalURL := ts.URL + "/api/preferences"
	projURL := ts.URL + "/p/alpha/api/preferences"

	if status, _ := doJSONRequest(t, http.MethodGet, projURL, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("unauth project GET status = %d", status)
	}

	// Seed global preferences.
	status, body := doJSONRequest(t, http.MethodPatch, globalURL, `{"patch":{"theme":"dark","font":"Inter","density":"compact"}}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("global PATCH %d %s", status, body)
	}

	// Project inherits global when no overrides file exists.
	status, body = doJSONRequest(t, http.MethodGet, projURL, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("project GET %d %s", status, body)
	}
	var projResp projectPreferencesResponse
	if err := json.Unmarshal([]byte(body), &projResp); err != nil {
		t.Fatal(err)
	}
	if projResp.Scope != "project" || projResp.Revision != 0 || projResp.GlobalRevision != 1 || len(projResp.Overrides) != 0 {
		t.Fatalf("unexpected initial project prefs: %+v", projResp)
	}
	if projResp.Effective["theme"] != "dark" || projResp.Effective["font"] != "Inter" {
		t.Fatalf("project did not inherit global: %+v", projResp.Effective)
	}

	// Override theme and density on project.
	status, body = doJSONRequest(t, http.MethodPatch, projURL, `{"patch":{"theme":"light","projectOnly":true}}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("project PATCH %d %s", status, body)
	}
	projResp = projectPreferencesResponse{}
	if err := json.Unmarshal([]byte(body), &projResp); err != nil {
		t.Fatal(err)
	}
	if projResp.Revision != 1 || projResp.GlobalRevision != 1 || projResp.Effective["theme"] != "light" || projResp.Effective["font"] != "Inter" || projResp.Effective["projectOnly"] != true || projResp.Global["theme"] != "dark" {
		t.Fatalf("unexpected overridden project prefs: %+v", projResp)
	}
	projFile := filepath.Join(alphaRoot, ".maxa", ".zennotes", "preferences.json")
	fi, err := os.Stat(projFile)
	if err != nil {
		t.Fatalf("project preferences.json missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("project preferences mode = %o, want 0600", fi.Mode().Perm())
	}

	// Updating global propagates to non-overridden keys immediately while keeping override.
	status, body = doJSONRequest(t, http.MethodPatch, globalURL, `{"patch":{"font":"JetBrains Mono","theme":"solarized"}}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("global PATCH2 %d %s", status, body)
	}
	status, body = doJSONRequest(t, http.MethodGet, projURL, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("project GET2 %d %s", status, body)
	}
	projResp = projectPreferencesResponse{}
	if err := json.Unmarshal([]byte(body), &projResp); err != nil {
		t.Fatal(err)
	}
	if projResp.GlobalRevision != 2 || projResp.Effective["font"] != "JetBrains Mono" || projResp.Effective["theme"] != "light" {
		t.Fatalf("expected global update to flow into inherited font only: %+v", projResp)
	}

	// Reset theme via resetKeys and projectOnly via null; theme reverts to global solarized.
	status, body = doJSONRequest(t, http.MethodPatch, projURL, `{"patch":{"projectOnly":null},"resetKeys":["theme"]}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("project reset PATCH %d %s", status, body)
	}
	projResp = projectPreferencesResponse{}
	if err := json.Unmarshal([]byte(body), &projResp); err != nil {
		t.Fatal(err)
	}
	if projResp.Revision != 2 || len(projResp.Overrides) != 0 || projResp.Effective["theme"] != "solarized" {
		t.Fatalf("reset did not revert to global: %+v", projResp)
	}
	if _, exists := projResp.Effective["projectOnly"]; exists {
		t.Fatalf("deleted projectOnly leaked into effective: %+v", projResp.Effective)
	}

	// Verify persisted overrides file contains no null tombstones.
	onDiskRaw, err := os.ReadFile(projFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(onDiskRaw), "theme") || strings.Contains(string(onDiskRaw), "projectOnly") {
		t.Fatalf("deleted override keys remained on disk: %s", onDiskRaw)
	}

	// Nil override manually placed on disk is excluded so global is inherited.
	extWrite(t, projFile, `{"revision":2,"updatedAt":"2026-12-24T00:00:00Z","preferences":{"theme":null,"font":"Mono"}}`)
	status, body = doJSONRequest(t, http.MethodGet, projURL, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("project GET with nil override %d %s", status, body)
	}
	projResp = projectPreferencesResponse{}
	if err := json.Unmarshal([]byte(body), &projResp); err != nil {
		t.Fatal(err)
	}
	if projResp.Effective["theme"] != "solarized" || projResp.Effective["font"] != "Mono" {
		t.Fatalf("nil override masked global: %+v", projResp)
	}
	if _, exists := projResp.Overrides["theme"]; exists {
		t.Fatalf("nil override not stripped: %+v", projResp.Overrides)
	}
}

func TestPreferencesSymlinkAndCorruptGuards(t *testing.T) {
	globalRoot := t.TempDir()
	_, ts, _ := newTestMultiProjectPrefsServer(t, globalRoot)
	url := ts.URL + "/api/preferences"

	dotDir := filepath.Join(globalRoot, ".zennotes")
	if err := os.MkdirAll(dotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside.json")
	extWrite(t, target, `{"revision":1,"updatedAt":"","preferences":{}}`)
	prefPath := filepath.Join(dotDir, "preferences.json")
	if err := os.Symlink(target, prefPath); err != nil {
		t.Fatal(err)
	}
	if status, _ := doJSONRequest(t, http.MethodGet, url, "", "prefs-token"); status != http.StatusConflict {
		t.Fatalf("symlink GET status = %d, want 409", status)
	}
	if status, _ := doJSONRequest(t, http.MethodPatch, url, `{"theme":"dark"}`, "prefs-token"); status != http.StatusConflict {
		t.Fatalf("symlink PATCH status = %d, want 409", status)
	}

	_ = os.Remove(prefPath)
	extWrite(t, prefPath, `{invalid json`)
	if status, _ := doJSONRequest(t, http.MethodGet, url, "", "prefs-token"); status != http.StatusConflict {
		t.Fatalf("corrupt GET status = %d, want 409", status)
	}
	if status, _ := doJSONRequest(t, http.MethodPatch, url, `{"theme":"dark"}`, "prefs-token"); status != http.StatusConflict {
		t.Fatalf("corrupt PATCH status = %d, want 409", status)
	}
}

func TestPreferencesWatchBroadcast(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	// Test without a global vault mounted to prove host /api/watch still delivers global pref events.
	_, ts, _ := newTestMultiProjectPrefsServer(t, "")
	hdr := http.Header{"Authorization": []string{"Bearer prefs-token"}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/watch", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial host watch: %v", err)
	}
	defer hostWS.Close(websocket.StatusNormalClosure, "")

	projWS, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/p/alpha/api/watch", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial project watch: %v", err)
	}
	defer projWS.Close(websocket.StatusNormalClosure, "")

	if status, body := doJSONRequest(t, http.MethodPatch, ts.URL+"/api/preferences", `{"theme":"dark"}`, "prefs-token"); status != http.StatusOK {
		t.Fatalf("global PATCH %d %s", status, body)
	}
	readEvent := func(ws *websocket.Conn) preferencesUpdatedEvent {
		t.Helper()
		_, raw, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var ev preferencesUpdatedEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("decode event %s: %v", raw, err)
		}
		return ev
	}
	if ev := readEvent(hostWS); ev.Type != "preferences_updated" || ev.Scope != "global" || ev.Revision != 1 {
		t.Fatalf("unexpected host watch event: %+v", ev)
	}
	if ev := readEvent(projWS); ev.Type != "preferences_updated" || ev.Scope != "global" || ev.Revision != 1 {
		t.Fatalf("unexpected project watch event for global change: %+v", ev)
	}

	if status, body := doJSONRequest(t, http.MethodPatch, ts.URL+"/p/alpha/api/preferences", `{"theme":"light"}`, "prefs-token"); status != http.StatusOK {
		t.Fatalf("project PATCH %d %s", status, body)
	}
	if ev := readEvent(projWS); ev.Type != "preferences_updated" || ev.Scope != "project" || ev.Revision != 1 {
		t.Fatalf("unexpected project watch event: %+v", ev)
	}
}

func TestPreferencesExtNamespaceValidationAndQuotas(t *testing.T) {
	globalRoot := t.TempDir()
	_, ts, _ := newTestMultiProjectPrefsServer(t, globalRoot)
	globalURL := ts.URL + "/api/preferences"
	projURL := ts.URL + "/p/alpha/api/preferences"

	// Valid flat and nested ext.* keys including exact 64-char segments.
	ext64 := strings.Repeat("a", 64)
	field64 := strings.Repeat("b", 64)
	okBody := fmt.Sprintf(`{"patch":{"ext.signal-radar.leadsView":"card","ext.signal-radar.nested.flag_1":true,"ext.%s.%s":"ok"}}`, ext64, field64)
	if st, body := doJSONRequest(t, http.MethodPatch, globalURL, okBody, "prefs-token"); st != http.StatusOK {
		t.Fatalf("valid ext patch -> %d %s", st, body)
	}

	// Malformed ext.* keys fail with 400 (in both patch and resetKeys).
	invalidKeys := []string{
		"ext.",
		"ext.demo",
		"ext.demo.",
		"ext.Demo.foo",
		"ext.-demo.foo",
		"ext.demo-.foo",
		"ext.demo.foo-bar",
		"ext.demo.foo..bar",
		"ext.demo..foo",
		"ext." + strings.Repeat("a", 65) + ".foo",
		"ext.demo." + strings.Repeat("b", 65),
	}
	for _, k := range invalidKeys {
		payload := fmt.Sprintf(`{"patch":{%q:true}}`, k)
		if st, resp := doJSONRequest(t, http.MethodPatch, globalURL, payload, "prefs-token"); st != http.StatusBadRequest {
			t.Fatalf("bad patch key %q -> %d %s, want 400", k, st, resp)
		}
		resetPayload := fmt.Sprintf(`{"resetKeys":[%q]}`, k)
		if st, resp := doJSONRequest(t, http.MethodPatch, projURL, resetPayload, "prefs-token"); st != http.StatusBadRequest {
			t.Fatalf("bad resetKey %q -> %d %s, want 400", k, st, resp)
		}
	}

	// Single ext.* value > 4 KiB fails with 413.
	tooBigVal := fmt.Sprintf(`{"ext.quota-ext.blob":%q}`, strings.Repeat("x", 4100))
	if st, resp := doJSONRequest(t, http.MethodPatch, globalURL, tooBigVal, "prefs-token"); st != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized single ext value -> %d %s, want 413", st, resp)
	}

	// Five ~3.8 KiB values fit individually (<4 KiB) but exceed the 16 KiB per-extension cap on the 5th.
	chunk := strings.Repeat("y", 3800)
	for i := 1; i <= 4; i++ {
		body := fmt.Sprintf(`{"ext.quota-ext.k%d":%q}`, i, chunk)
		if st, resp := doJSONRequest(t, http.MethodPatch, projURL, body, "prefs-token"); st != http.StatusOK {
			t.Fatalf("chunk %d -> %d %s, want 200", i, st, resp)
		}
	}
	fifth := fmt.Sprintf(`{"ext.quota-ext.k5":%q}`, chunk)
	if st, resp := doJSONRequest(t, http.MethodPatch, projURL, fifth, "prefs-token"); st != http.StatusRequestEntityTooLarge {
		t.Fatalf("5th chunk exceeding 16 KiB -> %d %s, want 413", st, resp)
	}

	// A different extension namespace has its own 16 KiB quota.
	other := fmt.Sprintf(`{"ext.other-ext.k1":%q}`, chunk)
	if st, resp := doJSONRequest(t, http.MethodPatch, projURL, other, "prefs-token"); st != http.StatusOK {
		t.Fatalf("other ext namespace -> %d %s, want 200", st, resp)
	}

	// Deleting k1 and inserting k5 in the same PATCH stays within 16 KiB.
	swap := fmt.Sprintf(`{"patch":{"ext.quota-ext.k1":null,"ext.quota-ext.k5":%q}}`, chunk)
	if st, resp := doJSONRequest(t, http.MethodPatch, projURL, swap, "prefs-token"); st != http.StatusOK {
		t.Fatalf("swap within 16 KiB -> %d %s, want 200", st, resp)
	}
}
