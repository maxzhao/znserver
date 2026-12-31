package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

func TestLinksByURIHTTPAndMultiProjectIsolation(t *testing.T) {
	base := t.TempDir()
	globalRoot := filepath.Join(base, "global-vault")
	alphaRoot := filepath.Join(base, "alpha")
	betaRoot := filepath.Join(base, "beta")

	gv, err := vault.New(globalRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	gs, _ := gv.GetSettings()
	gs.PrimaryNotesLocation = vault.PrimaryNotesRoot
	if _, err := gv.SetSettings(gs); err != nil {
		t.Fatal(err)
	}
	if _, err := gv.WriteNote("brief.md", "[Daily](maxa://global/cron/global:daily?run=r1) [AlphaTask](maxa://p/alpha/task/38?tag=master)"); err != nil {
		t.Fatal(err)
	}
	gv.Close()

	for _, root := range []string{alphaRoot, betaRoot} {
		v, err := vault.New(filepath.Join(root, ".maxa"), vault.Options{})
		if err != nil {
			t.Fatal(err)
		}
		ps, _ := v.GetSettings()
		ps.PrimaryNotesLocation = vault.PrimaryNotesRoot
		if _, err := v.SetSettings(ps); err != nil {
			t.Fatal(err)
		}
		if root == alphaRoot {
			if _, err := v.WriteNote("spec.md", "[T](maxa://task/38?tag=master) [Untagged](maxa://task/38)"); err != nil {
				t.Fatal(err)
			}
			if _, err := v.WriteNote("log.md", "[Self](maxa://p/alpha/task/38?view=gantt)"); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := v.WriteNote("beta.md", "[T](maxa://task/38?tag=master)"); err != nil {
				t.Fatal(err)
			}
		}
		v.Close()
	}

	regBytes, err := json.Marshal(ProjectRegistry{
		Schema: 1,
		Projects: []RegisteredProject{
			{ProjectID: "alpha", Slug: "alpha", Name: "Alpha", ProjectRoot: alphaRoot, Enabled: true},
			{ProjectID: "beta", Slug: "beta", Name: "Beta", ProjectRoot: betaRoot, Enabled: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(base, "projects.json")
	if err := os.WriteFile(regFile, regBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := NewMultiProject(nil, config.Config{
		AuthToken:       "test-token",
		MultiProject:    true,
		ProjectsFile:    regFile,
		GlobalVaultPath: globalRoot,
		DisableWatcher:  true,
		MaxNoteBytes:    10 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	router := s.Router()

	doGet := func(target string, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", target, nil)
		if auth {
			req.Header.Set("Authorization", "Bearer test-token")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// Auth required on both route aliases in global and project scopes.
	for _, p := range []string{
		"/api/links/by-uri?uri=" + url.QueryEscape("maxa://cron/global:daily"),
		"/api/maxa/links/by-uri?uri=" + url.QueryEscape("maxa://cron/global:daily"),
		"/p/alpha/api/links/by-uri?uri=" + url.QueryEscape("maxa://task/38"),
		"/p/alpha/api/maxa/links/by-uri?uri=" + url.QueryEscape("maxa://task/38"),
	} {
		if w := doGet(p, false); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s -> %d", p, w.Code)
		}
	}

	// Global Vault returns cron references through both aliases.
	for _, baseAPI := range []string{"/api/links/by-uri", "/api/maxa/links/by-uri"} {
		w := doGet(baseAPI+"?uri="+url.QueryEscape("maxa://cron/global:daily?run=r99"), true)
		if w.Code != 200 {
			t.Fatalf("%s -> %d %s", baseAPI, w.Code, w.Body.String())
		}
		var res vault.MaxaURIByURIResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.Canonical != "maxa://cron/global:daily" || res.Count != 1 || res.References[0].Source != "brief.md" {
			t.Fatalf("%s global result = %+v", baseAPI, res)
		}
	}

	// Alpha merges tagged + untagged + self-scoped task refs and does not include beta.
	for _, baseAPI := range []string{"/p/alpha/api/links/by-uri", "/p/alpha/api/maxa/links/by-uri"} {
		w := doGet(baseAPI+"?uri="+url.QueryEscape("maxa://task/38?tag=master"), true)
		if w.Code != 200 {
			t.Fatalf("%s -> %d %s", baseAPI, w.Code, w.Body.String())
		}
		var res vault.MaxaURIByURIResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.Canonical != "maxa://task/38?tag=master" || res.Count != 3 {
			t.Fatalf("%s alpha result = %+v", baseAPI, res)
		}
	}

	// Beta only sees its own task/38 reference.
	w := doGet("/p/beta/api/maxa/links/by-uri?uri="+url.QueryEscape("maxa://task/38?tag=master"), true)
	if w.Code != 200 {
		t.Fatalf("beta -> %d %s", w.Code, w.Body.String())
	}
	var betaRes vault.MaxaURIByURIResult
	if err := json.Unmarshal(w.Body.Bytes(), &betaRes); err != nil {
		t.Fatal(err)
	}
	if betaRes.Count != 1 || betaRes.References[0].Source != "beta.md" {
		t.Fatalf("beta result = %+v", betaRes)
	}

	// Missing matches return empty array (not null).
	w = doGet("/p/alpha/api/maxa/links/by-uri?uri="+url.QueryEscape("maxa://task/999"), true)
	if w.Code != 200 {
		t.Fatalf("missing -> %d %s", w.Code, w.Body.String())
	}
	if !json.Valid(w.Body.Bytes()) || string(w.Body.Bytes()[:len(w.Body.Bytes())-1]) == "" {
		t.Fatalf("invalid json: %s", w.Body.String())
	}
	var missRes map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &missRes)
	if refs, ok := missRes["references"].([]any); !ok || len(refs) != 0 {
		t.Fatalf("expected empty JSON array references, got %#v", missRes["references"])
	}

	// Invalid URIs return 400.
	for _, bad := range []string{
		"",
		"https://example.com",
		"maxa://task/38 bad",
		"maxa://task/38\nline2",
		"maxa://file/../secret",
		"maxa://git/commit/not-hex",
		"maxa://unknown/foo",
	} {
		target := "/p/alpha/api/maxa/links/by-uri"
		if bad != "" {
			target += "?uri=" + url.QueryEscape(bad)
		}
		if w := doGet(target, true); w.Code != http.StatusBadRequest {
			t.Fatalf("bad uri %q -> %d %s, want 400", bad, w.Code, w.Body.String())
		}
	}
}
