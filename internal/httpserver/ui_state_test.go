package httpserver

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUIStateHostAndProjectIsolation(t *testing.T) {
	globalRoot := t.TempDir()
	_, ts, alphaRoot := newTestMultiProjectPrefsServer(t, globalRoot)
	hostURL := ts.URL + "/api/vault/ui-state"
	projURL := ts.URL + "/p/alpha/api/vault/ui-state"

	// Auth enforced on both mounts.
	if status, _ := doJSONRequest(t, http.MethodGet, hostURL, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("unauth host GET %d", status)
	}
	if status, _ := doJSONRequest(t, http.MethodPut, projURL, `{}`, ""); status != http.StatusUnauthorized {
		t.Fatalf("unauth proj PUT %d", status)
	}

	// Empty state when absent without creating files.
	status, body := doJSONRequest(t, http.MethodGet, hostURL, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("GET absent %d %s", status, body)
	}
	var initState storedUIState
	if err := json.Unmarshal([]byte(body), &initState); err != nil {
		t.Fatal(err)
	}
	if initState.Revision != 0 || initState.UpdatedAt != "" || len(initState.State) != 0 || initState.State == nil {
		t.Fatalf("unexpected initial ui-state: %+v", initState)
	}
	hostFile := filepath.Join(globalRoot, ".zennotes", "ui-state.json")
	if _, err := os.Stat(hostFile); !os.IsNotExist(err) {
		t.Fatalf("GET created ui-state file: %v", err)
	}

	// PUT wrapped { state: {...} } on host vault.
	status, body = doJSONRequest(t, http.MethodPut, hostURL, `{"state":{"sidebarWidth":280,"openTabs":["a.md","b.md"]}}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("host PUT %d %s", status, body)
	}
	var hostSaved storedUIState
	if err := json.Unmarshal([]byte(body), &hostSaved); err != nil {
		t.Fatal(err)
	}
	if hostSaved.Revision != 1 || hostSaved.UpdatedAt == "" || hostSaved.State["sidebarWidth"].(float64) != 280 {
		t.Fatalf("unexpected host saved state: %+v", hostSaved)
	}
	fi, err := os.Stat(hostFile)
	if err != nil {
		t.Fatalf("host ui-state.json missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("host ui-state mode = %o, want 0600", fi.Mode().Perm())
	}

	// PUT direct object on project vault (including a literal "state" key alongside other keys).
	status, body = doJSONRequest(t, http.MethodPut, projURL, `{"activePane":"editor","state":"expanded"}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("proj PUT %d %s", status, body)
	}
	var projSaved storedUIState
	if err := json.Unmarshal([]byte(body), &projSaved); err != nil {
		t.Fatal(err)
	}
	if projSaved.Revision != 1 || projSaved.State["activePane"] != "editor" || projSaved.State["state"] != "expanded" {
		t.Fatalf("unexpected proj saved state: %+v", projSaved)
	}
	projFile := filepath.Join(alphaRoot, ".maxa", ".zennotes", "ui-state.json")
	pfi, err := os.Stat(projFile)
	if err != nil {
		t.Fatalf("proj ui-state.json missing: %v", err)
	}
	if pfi.Mode().Perm() != 0o600 {
		t.Fatalf("proj ui-state mode = %o, want 0600", pfi.Mode().Perm())
	}

	// Host and project states remain isolated; PUT replaces rather than merges.
	status, body = doJSONRequest(t, http.MethodPut, hostURL, `{"state":{"collapsed":true}}`, "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("host replace PUT %d %s", status, body)
	}
	hostSaved = storedUIState{}
	if err := json.Unmarshal([]byte(body), &hostSaved); err != nil {
		t.Fatal(err)
	}
	if hostSaved.Revision != 2 || hostSaved.State["collapsed"] != true {
		t.Fatalf("unexpected host replaced state: %+v", hostSaved)
	}
	if _, exists := hostSaved.State["sidebarWidth"]; exists {
		t.Fatalf("PUT did not replace previous state: %+v", hostSaved.State)
	}
	status, body = doJSONRequest(t, http.MethodGet, projURL, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("proj GET %d %s", status, body)
	}
	projSaved = storedUIState{}
	if err := json.Unmarshal([]byte(body), &projSaved); err != nil {
		t.Fatal(err)
	}
	if projSaved.Revision != 1 || projSaved.State["activePane"] != "editor" {
		t.Fatalf("project state affected by host PUT: %+v", projSaved)
	}

	// Size guard enforces <= 256 KiB.
	tooBig, _ := json.Marshal(map[string]any{"state": map[string]any{"blob": strings.Repeat("z", maxUIStateBytes)}})
	if status, _ := doJSONRequest(t, http.MethodPut, projURL, string(tooBig), "prefs-token"); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT status = %d, want 413", status)
	}
	status, body = doJSONRequest(t, http.MethodGet, projURL, "", "prefs-token")
	if status != http.StatusOK {
		t.Fatalf("proj GET after 413 %d %s", status, body)
	}
	projSaved = storedUIState{}
	if err := json.Unmarshal([]byte(body), &projSaved); err != nil {
		t.Fatal(err)
	}
	if projSaved.Revision != 1 {
		t.Fatalf("oversized PUT modified revision: %+v", projSaved)
	}

	// Invalid bodies return 400.
	for _, bad := range []string{`null`, `[]`, `{"state":null}`, `{"state":"bad"}`, `{} {}`} {
		if status, resp := doJSONRequest(t, http.MethodPut, projURL, bad, "prefs-token"); status != http.StatusBadRequest {
			t.Fatalf("bad body %s -> %d %s, want 400", bad, status, resp)
		}
	}

	// Symlink guard returns 409.
	symTarget := filepath.Join(t.TempDir(), "outside.json")
	extWrite(t, symTarget, `{"revision":1,"updatedAt":"","state":{}}`)
	_ = os.Remove(hostFile)
	if err := os.Symlink(symTarget, hostFile); err != nil {
		t.Fatal(err)
	}
	if status, _ := doJSONRequest(t, http.MethodGet, hostURL, "", "prefs-token"); status != http.StatusConflict {
		t.Fatalf("symlink GET status = %d, want 409", status)
	}
	if status, _ := doJSONRequest(t, http.MethodPut, hostURL, `{"a":1}`, "prefs-token"); status != http.StatusConflict {
		t.Fatalf("symlink PUT status = %d, want 409", status)
	}
}

func TestUIStateMissingGlobalVaultReturns404(t *testing.T) {
	_, ts, _ := newTestMultiProjectPrefsServer(t, "")
	if status, _ := doJSONRequest(t, http.MethodGet, ts.URL+"/api/vault/ui-state", "", "prefs-token"); status != http.StatusNotFound {
		t.Fatalf("GET without global vault status = %d, want 404", status)
	}
	if status, _ := doJSONRequest(t, http.MethodPut, ts.URL+"/api/vault/ui-state", `{}`, "prefs-token"); status != http.StatusNotFound {
		t.Fatalf("PUT without global vault status = %d, want 404", status)
	}
}
