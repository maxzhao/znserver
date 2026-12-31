package httpserver

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

func TestMultiProjectWorkspaceSlugInjectedForMaxaLinks(t *testing.T) {
	base := t.TempDir()
	globalRoot := filepath.Join(base, "global-vault")
	alphaRoot := filepath.Join(base, "alpha")
	betaRoot := filepath.Join(base, "beta")

	gv, err := vault.New(globalRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := gv.GetSettings()
	settings.PrimaryNotesLocation = vault.PrimaryNotesRoot
	if _, err := gv.SetSettings(settings); err != nil {
		t.Fatal(err)
	}
	if _, err := gv.WriteNote("reports/weekly.md", "# Weekly"); err != nil {
		t.Fatal(err)
	}
	if _, err := gv.WriteNote("index.md", "[g](maxa://global/note/reports/weekly.md) [a](maxa://p/alpha/note/spec.md)"); err != nil {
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
			if _, err := v.WriteNote("spec.md", "# Spec"); err != nil {
				t.Fatal(err)
			}
			if _, err := v.WriteNote("pipelines/ship.md", "# Ship"); err != nil {
				t.Fatal(err)
			}
			if _, err := v.WriteNote("home.md", "[self](maxa://p/alpha/note/spec.md) [pipe](maxa://p/alpha/pipeline/ship?phase=P1) [other](maxa://p/beta/note/spec.md) [g](maxa://global/note/reports/weekly.md)"); err != nil {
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
	getRefs := func(path string) []vault.Reference {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s -> %d: %s", path, w.Code, w.Body.String())
		}
		var refs []vault.Reference
		if err := json.Unmarshal(w.Body.Bytes(), &refs); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return refs
	}

	// Global Vault recognizes maxa://global/note/... and skips maxa://p/alpha/note/...
	globalOut := getRefs("/api/links/outgoing?path=index.md")
	if len(globalOut) != 1 || globalOut[0].Kind != "maxa-note" || globalOut[0].Status != "resolved" {
		t.Fatalf("global outgoing = %+v", globalOut)
	}
	if globalUnres := getRefs("/api/links/unresolved"); len(globalUnres) != 0 {
		t.Fatalf("global unresolved = %+v, want empty", globalUnres)
	}

	// Project alpha recognizes maxa://p/alpha/... and skips beta and global.
	alphaOut := getRefs("/p/alpha/api/links/outgoing?path=home.md")
	if len(alphaOut) != 2 {
		t.Fatalf("alpha outgoing = %+v, want 2", alphaOut)
	}
	if alphaOut[0].Kind != "maxa-note" || alphaOut[1].Kind != "maxa-pipeline" {
		t.Fatalf("alpha outgoing kinds = %+v", alphaOut)
	}
	if alphaUnres := getRefs("/p/alpha/api/links/unresolved"); len(alphaUnres) != 0 {
		t.Fatalf("alpha unresolved = %+v, want empty", alphaUnres)
	}
}
