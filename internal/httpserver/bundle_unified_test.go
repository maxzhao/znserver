package httpserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

func setupProjectBundleServer(t *testing.T, authToken string) (projectRoot, vaultRoot string, v *vault.Vault, s *Server, h http.Handler) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	projectRoot = filepath.Join(t.TempDir(), "proj")
	vaultRoot = filepath.Join(projectRoot, ".maxa")
	if err := os.MkdirAll(vaultRoot, 0755); err != nil {
		t.Fatal(err)
	}
	v = newBundleTestVault(t, vaultRoot)
	s = New(v, nil, nil, config.Config{AuthToken: authToken, DisableWatcher: true})
	h = s.Router()
	return projectRoot, vaultRoot, v, s, h
}

func makeReviewableBundle(t *testing.T, dir string, assetBytes []byte) (assetSHA string) {
	t.Helper()
	assetSHA = bundleSHA(assetBytes)
	manifest := bundleObject{
		"schema":      "zennotes.bundle/v1",
		"title":       "Project Demo",
		"description": "Interactive bundle outside .maxa",
		"entry":       "index.html",
		"icon":        "icon.png",
		"preview":     "img/preview.webp",
		"tags":        []string{"game", "prototype"},
		"doc":         ".maxa/specs/demo.md",
		"items": []any{
			bundleObject{
				"id":     "a",
				"asset":  "a.wav",
				"sha256": assetSHA,
				"kind":   "audio",
			},
		},
		"review": bundleObject{
			"purpose":       "release",
			"label":         "Release check",
			"decisions":     []string{"approve", "revise", "reject"},
			"note_required": []string{"revise", "reject"},
		},
	}
	bundleWrite(t, dir, "zenbundle.json", bundleEncode(t, manifest))
	bundleWrite(t, dir, "index.html", []byte(`<!doctype html><script src="__zen/bridge-v1.js"></script>`))
	bundleWrite(t, dir, "a.wav", assetBytes)
	bundleWrite(t, dir, "icon.png", []byte("PNG"))
	bundleWrite(t, dir, "img/preview.webp", []byte("WEBP"))
	return assetSHA
}

func TestBundleManifestOptionalFieldsAndRelaxedItems(t *testing.T) {
	baseItem := bundleObject{
		"id":     "a",
		"asset":  "a.wav",
		"sha256": strings.Repeat("0", 64),
	}
	maxTags := make([]any, 32)
	for i := range maxTags {
		maxTags[i] = fmt.Sprintf("tag-%d", i)
	}
	tooManyTags := append(append([]any{}, maxTags...), "tag-32")

	cases := []struct {
		name     string
		manifest bundleObject
		setup    func(t *testing.T, root string)
		wantErr  string
	}{
		{
			name: "valid_all_optional_display_fields",
			manifest: bundleObject{
				"schema":      "zennotes.bundle/v1",
				"title":       "Rich bundle",
				"entry":       "index.html",
				"description": strings.Repeat("测", 500),
				"icon":        "img/icon.PNG",
				"preview":     "img/cover.avif",
				"tags":        maxTags,
				"doc":         ".maxa/specs/foo.md",
				"items":       []any{baseItem},
			},
		},
		{
			name: "valid_empty_description_and_tags_and_project_doc",
			manifest: bundleObject{
				"schema":      "zennotes.bundle/v1",
				"title":       "Minimal rich",
				"entry":       "index.html",
				"description": "",
				"tags":        []any{},
				"doc":         "docs/design.md",
				"items":       []any{baseItem},
			},
		},
		{
			name: "valid_tag_64_runes",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Tag 64",
				"entry":  "index.html",
				"tags":   []any{strings.Repeat("标", 64)},
			},
		},
		{
			name: "valid_entry_only_items_omitted",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Interactive only",
				"entry":  "index.html",
			},
		},
		{
			name: "valid_entry_only_items_empty",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Interactive empty items",
				"entry":  "index.html",
				"items":  []any{},
			},
		},
		{
			name: "bad_field_no_entry_items_omitted",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "No entry no items",
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_no_entry_items_empty",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "No entry empty items",
				"items":  []any{},
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_review_with_items_omitted",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Review missing items",
				"entry":  "index.html",
				"review": bundleObject{
					"purpose":       "release",
					"label":         "Check",
					"decisions":     []any{"approve"},
					"note_required": []any{},
				},
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_review_with_items_empty",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Review empty items",
				"entry":  "index.html",
				"items":  []any{},
				"review": bundleObject{
					"purpose":       "release",
					"label":         "Check",
					"decisions":     []any{"approve"},
					"note_required": []any{},
				},
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_description_501_runes",
			manifest: bundleObject{
				"schema":      "zennotes.bundle/v1",
				"title":       "Long desc",
				"entry":       "index.html",
				"description": strings.Repeat("测", 501),
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_description_non_string",
			manifest: bundleObject{
				"schema":      "zennotes.bundle/v1",
				"title":       "Bad desc",
				"entry":       "index.html",
				"description": 123,
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_icon_not_image",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Bad icon",
				"entry":  "index.html",
				"icon":   "../icon.txt",
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_preview_not_image",
			manifest: bundleObject{
				"schema":  "zennotes.bundle/v1",
				"title":   "Bad preview",
				"entry":   "index.html",
				"preview": "index.html",
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_tags_33",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Too many tags",
				"entry":  "index.html",
				"tags":   tooManyTags,
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_tag_untrimmed",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Untrimmed tag",
				"entry":  "index.html",
				"tags":   []any{" spaced"},
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_tag_empty",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Empty tag",
				"entry":  "index.html",
				"tags":   []any{""},
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_tag_65_runes",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Long tag",
				"entry":  "index.html",
				"tags":   []any{strings.Repeat("a", 65)},
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_field_doc_non_string",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Bad doc",
				"entry":  "index.html",
				"doc":    42,
			},
			wantErr: "bad_field",
		},
		{
			name: "bad_path_icon_dotdot",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Icon dotdot",
				"entry":  "index.html",
				"icon":   "../outside.png",
			},
			wantErr: "bad_path",
		},
		{
			name: "bad_path_preview_leading_slash",
			manifest: bundleObject{
				"schema":  "zennotes.bundle/v1",
				"title":   "Preview abs",
				"entry":   "index.html",
				"preview": "/cover.png",
			},
			wantErr: "bad_path",
		},
		{
			name: "bad_path_icon_symlink_escape",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Icon symlink escape",
				"entry":  "index.html",
				"icon":   "icon.png",
			},
			setup: func(t *testing.T, root string) {
				bundleWrite(t, root, "outside.png", []byte("PNG"))
				if err := os.Symlink("../outside.png", filepath.Join(root, "b", "icon.png")); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			},
			wantErr: "bad_path",
		},
		{
			name: "bad_path_preview_symlink_to_hidden",
			manifest: bundleObject{
				"schema":  "zennotes.bundle/v1",
				"title":   "Preview hidden symlink",
				"entry":   "index.html",
				"preview": "cover.png",
			},
			setup: func(t *testing.T, root string) {
				bundleWrite(t, root, "b/.zenbundle/secret.png", []byte("PNG"))
				if err := os.Symlink(".zenbundle/secret.png", filepath.Join(root, "b", "cover.png")); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			},
			wantErr: "bad_path",
		},
		{
			name: "valid_icon_symlink_inside_bundle",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Icon internal symlink",
				"entry":  "index.html",
				"icon":   "icon.png",
			},
			setup: func(t *testing.T, root string) {
				bundleWrite(t, root, "b/img/real.png", []byte("PNG"))
				if err := os.Symlink("img/real.png", filepath.Join(root, "b", "icon.png")); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			},
		},
		{
			name: "bad_path_doc_dotdot",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Doc dotdot",
				"entry":  "index.html",
				"doc":    ".maxa/../secret.md",
			},
			wantErr: "bad_path",
		},
		{
			name: "bad_path_doc_leading_slash",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Doc abs",
				"entry":  "index.html",
				"doc":    "/etc/passwd",
			},
			wantErr: "bad_path",
		},
		{
			name: "bad_path_doc_hidden_segment",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Doc hidden",
				"entry":  "index.html",
				"doc":    ".maxa/.zenbundle/review.json",
			},
			wantErr: "bad_path",
		},
		{
			name: "bad_path_doc_bare_maxa",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Doc bare maxa",
				"entry":  "index.html",
				"doc":    ".maxa",
			},
			wantErr: "bad_path",
		},
		{
			name: "bad_path_doc_empty",
			manifest: bundleObject{
				"schema": "zennotes.bundle/v1",
				"title":  "Doc empty",
				"entry":  "index.html",
				"doc":    "",
			},
			wantErr: "bad_path",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bundleWrite(t, root, "b/zenbundle.json", bundleEncode(t, tc.manifest))
			bundleWrite(t, root, "b/index.html", []byte("<!doctype html>"))
			if tc.setup != nil {
				tc.setup(t, root)
			}
			v := newBundleTestVault(t, root)
			b, code := loadBundle(v, "b/zenbundle.json", true)
			if tc.wantErr == "" {
				if b == nil || code != "" {
					t.Fatalf("expected valid bundle, got b=%v code=%q", b != nil, code)
				}
			} else {
				if b != nil || code != tc.wantErr {
					t.Fatalf("expected error %q, got b=%v code=%q", tc.wantErr, b != nil, code)
				}
			}
		})
	}
}

func TestBundleProjectRootAddressingAndPreview(t *testing.T) {
	projectRoot, vaultRoot, v, _, h := setupProjectBundleServer(t, "secret-token")

	// 1. Entry-only project-root bundle outside .maxa/
	bundleWrite(t, projectRoot, "games/demo/zenbundle.json", bundleEncode(t, bundleObject{
		"schema":      "zennotes.bundle/v1",
		"title":       "Game Demo",
		"description": "Playable demo",
		"entry":       "index.html",
		"icon":        "icon.png",
		"doc":         ".maxa/specs/game.md",
	}))
	bundleWrite(t, projectRoot, "games/demo/index.html", []byte(`<!doctype html><h1>Game</h1>`))
	bundleWrite(t, projectRoot, "games/demo/icon.png", []byte("PNG-BYTES"))
	bundleWrite(t, projectRoot, "games/demo/sub/page.html", []byte(`<!doctype html><p>Sub</p>`))

	// 2. Vault bundle addressable via both vault-relative and .maxa/-prefixed paths
	bundleWrite(t, vaultRoot, "drafts/v1/zenbundle.json", basicBundleManifest())
	bundleWrite(t, vaultRoot, "drafts/v1/index.html", []byte(`<!doctype html><h1>Vault</h1>`))
	bundleWrite(t, vaultRoot, "drafts/v1/a.wav", []byte("VAULT-WAV"))

	// 3. Collision: same relative path in both vault and project root -> vault wins
	bundleWrite(t, vaultRoot, "shared/pkg/zenbundle.json", bundleEncode(t, bundleObject{
		"schema": "zennotes.bundle/v1",
		"title":  "From Vault",
		"entry":  "index.html",
	}))
	bundleWrite(t, vaultRoot, "shared/pkg/index.html", []byte("VAULT"))
	bundleWrite(t, projectRoot, "shared/pkg/zenbundle.json", bundleEncode(t, bundleObject{
		"schema": "zennotes.bundle/v1",
		"title":  "From Project",
		"entry":  "index.html",
	}))
	bundleWrite(t, projectRoot, "shared/pkg/index.html", []byte("PROJECT"))

	// 4. Standalone HTML files for {html} preview-url preservation (learning-game-craft)
	bundleWrite(t, vaultRoot, "drafts/lgc/game.html", []byte("VAULT-HTML"))
	bundleWrite(t, projectRoot, "experiments/lgc/play.html", []byte("PROJECT-HTML"))
	bundleWrite(t, projectRoot, "experiments/shallow.html", []byte("SHALLOW"))
	bundleWrite(t, projectRoot, "shallow.html", []byte("ROOT-SHALLOW"))

	// Info for entry-only project-root bundle
	rr := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("games/demo/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf("project bundle info HTTP %d: %s", rr.Code, rr.Body)
	}
	info := bundleDecodeResponse(t, rr)
	if info["manifest"] != "games/demo/zenbundle.json" || len(info["items"].([]any)) != 0 || info["scopeHash"] != nil {
		t.Fatalf("unexpected project bundle info: %v", info)
	}

	// Info via .maxa/ prefix resolves vault bundle
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape(".maxa/drafts/v1/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf(".maxa/ info HTTP %d: %s", rr.Code, rr.Body)
	}
	if got := bundleDecodeResponse(t, rr)["manifest"]; got != "drafts/v1/zenbundle.json" {
		t.Fatalf(".maxa/ manifest normalized=%v want drafts/v1/zenbundle.json", got)
	}

	// Collision prefers vault over project root
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("shared/pkg/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf("collision info HTTP %d: %s", rr.Code, rr.Body)
	}
	if title := bundleDecodeResponse(t, rr)["bundle"].(map[string]any)["title"]; title != "From Vault" {
		t.Fatalf("collision title=%v want From Vault", title)
	}

	// Excluded vault bundle must NOT fall back to project-root bundle of same path
	if _, err := v.SetSettings(vault.VaultSettings{ExcludedPaths: []string{"shared/**"}}); err != nil {
		t.Fatal(err)
	}
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("shared/pkg/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 404 {
		t.Fatalf("excluded vault bundle fell back or leaked: HTTP %d: %s", rr.Code, rr.Body)
	}
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape(".maxa/shared/pkg/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 404 {
		t.Fatalf("excluded .maxa/ bundle leaked: HTTP %d: %s", rr.Code, rr.Body)
	}

	// Issue and fetch preview URL for project-root manifest
	prev := bundleIssue(t, h, "", "secret-token", `{"manifest":"games/demo/zenbundle.json"}`, 200)
	entryURL := bundleString(prev["url"])
	prefix := bundleString(prev["root"])
	rr = bundleInvoke(h, "GET", entryURL, nil, map[string]string{"Origin": "null"})
	if rr.Code != 200 || rr.Body.String() != `<!doctype html><h1>Game</h1>` {
		t.Fatalf("project preview entry HTTP %d: %q", rr.Code, rr.Body.String())
	}
	if csp := rr.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox allow-scripts allow-downloads;") {
		t.Fatalf("missing sandbox CSP: %q", csp)
	}
	if rr = bundleInvoke(h, "GET", prefix+"icon.png", nil, map[string]string{"Origin": "null"}); rr.Code != 200 || rr.Body.String() != "PNG-BYTES" {
		t.Fatalf("project preview asset HTTP %d: %q", rr.Code, rr.Body.String())
	}
	if rr = bundleInvoke(h, "GET", prefix+bundleBridgePath, nil, map[string]string{"Origin": "null"}); rr.Code != 200 {
		t.Fatalf("project preview bridge HTTP %d", rr.Code)
	}
	if rr = bundleInvoke(h, "GET", prefix+bundleVendorPrefix+"three@0.186/build/three.module.js", nil, map[string]string{"Origin": "null"}); rr.Code != 200 {
		t.Fatalf("project preview vendor HTTP %d", rr.Code)
	}

	// Issue preview URL via .maxa/ manifest path
	vaultPrev := bundleIssue(t, h, "", "secret-token", `{"manifest":".maxa/drafts/v1/zenbundle.json"}`, 200)
	if rr = bundleInvoke(h, "GET", bundleString(vaultPrev["url"]), nil, map[string]string{"Origin": "null"}); rr.Code != 200 || rr.Body.String() != `<!doctype html><h1>Vault</h1>` {
		t.Fatalf(".maxa/ preview HTTP %d: %q", rr.Code, rr.Body.String())
	}

	// Preserve {html} preview-url across vault, .maxa/, project-root standalone, and project-root inside bundle
	for _, tc := range []struct {
		name       string
		html       string
		wantBody   string
		wantBridge int
	}{
		{"vault_rel", "drafts/lgc/game.html", "VAULT-HTML", 404},
		{"maxa_prefixed", ".maxa/drafts/lgc/game.html", "VAULT-HTML", 404},
		{"project_standalone", "experiments/lgc/play.html", "PROJECT-HTML", 404},
		{"project_in_bundle", "games/demo/sub/page.html", `<!doctype html><p>Sub</p>`, 200},
	} {
		t.Run("html_"+tc.name, func(t *testing.T) {
			res := bundleIssue(t, h, "", "secret-token", fmt.Sprintf(`{"html":%q}`, tc.html), 200)
			if rr := bundleInvoke(h, "GET", bundleString(res["url"]), nil, map[string]string{"Origin": "null"}); rr.Code != 200 || rr.Body.String() != tc.wantBody {
				t.Fatalf("html preview %s HTTP %d: %q", tc.name, rr.Code, rr.Body.String())
			}
			if rr := bundleInvoke(h, "GET", bundleString(res["root"])+bundleBridgePath, nil, map[string]string{"Origin": "null"}); rr.Code != tc.wantBridge {
				t.Fatalf("html bridge %s HTTP %d want %d", tc.name, rr.Code, tc.wantBridge)
			}
		})
	}

	// Shallow HTML in project root still returns 422 scope_too_broad
	for _, shallow := range []string{"shallow.html", "experiments/shallow.html"} {
		res := bundleIssue(t, h, "", "secret-token", fmt.Sprintf(`{"html":%q}`, shallow), 422)
		if res["code"] != "scope_too_broad" {
			t.Fatalf("%s code=%v want scope_too_broad", shallow, res["code"])
		}
	}

	// Deleting zenbundle.json invalidates project-root preview immediately
	if err := os.Remove(filepath.Join(projectRoot, "games", "demo", "zenbundle.json")); err != nil {
		t.Fatal(err)
	}
	if rr := bundleInvoke(h, "GET", entryURL, nil, nil); rr.Code != 404 {
		t.Fatalf("deleted project bundle still served: %d", rr.Code)
	}
}

func TestBundleProjectRootSymlinkEscapesRejected(t *testing.T) {
	projectRoot, vaultRoot, v, _, h := setupProjectBundleServer(t, "secret-token")
	outsideDir := t.TempDir()
	bundleWrite(t, outsideDir, "secret.html", []byte("OUTSIDE-SECRET"))
	bundleWrite(t, outsideDir, "secret.png", []byte("OUTSIDE-PNG"))
	bundleWrite(t, outsideDir, "zenbundle.json", bundleEncode(t, bundleObject{
		"schema": "zennotes.bundle/v1",
		"title":  "Outside",
		"entry":  "secret.html",
	}))
	bundleWrite(t, projectRoot, "other/sibling.html", []byte("SIBLING-SECRET"))
	bundleWrite(t, projectRoot, "other/sibling.png", []byte("SIBLING-PNG"))

	// 1. Symlinked bundle directory escaping project_root
	if err := os.Symlink(outsideDir, filepath.Join(projectRoot, "escaped_bundle")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	rr := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("escaped_bundle/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 404 {
		t.Fatalf("escaped bundle dir returned %d: %s", rr.Code, rr.Body)
	}

	// 2. Symlinked bundle dir pointing into excluded .maxa/ folder must NOT bypass vault exclusion
	bundleWrite(t, vaultRoot, "private/secret/zenbundle.json", bundleEncode(t, bundleObject{
		"schema": "zennotes.bundle/v1",
		"title":  "Private",
		"entry":  "index.html",
	}))
	bundleWrite(t, vaultRoot, "private/secret/index.html", []byte("PRIVATE"))
	if _, err := v.SetSettings(vault.VaultSettings{ExcludedPaths: []string{"private/**"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(vaultRoot, "private", "secret"), filepath.Join(projectRoot, "vault_alias")); err != nil {
		t.Fatal(err)
	}
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("vault_alias/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 404 {
		t.Fatalf("vault exclusion bypassed via project symlink: %d %s", rr.Code, rr.Body)
	}

	// 3. Bundle entry/icon/preview escaping bundle dir into sibling project dir -> bad_path
	for _, field := range []struct {
		name, file, target string
		manifest           bundleObject
	}{
		{
			"entry_escape", "index.html", "../other/sibling.html",
			bundleObject{"schema": "zennotes.bundle/v1", "title": "E", "entry": "index.html"},
		},
		{
			"icon_escape", "icon.png", "../other/sibling.png",
			bundleObject{"schema": "zennotes.bundle/v1", "title": "E", "entry": "ok.html", "icon": "icon.png"},
		},
		{
			"preview_escape", "cover.png", "../other/sibling.png",
			bundleObject{"schema": "zennotes.bundle/v1", "title": "E", "entry": "ok.html", "preview": "cover.png"},
		},
	} {
		t.Run(field.name, func(t *testing.T) {
			dir := filepath.Join(projectRoot, field.name)
			bundleWrite(t, dir, "zenbundle.json", bundleEncode(t, field.manifest))
			bundleWrite(t, dir, "ok.html", []byte("OK"))
			if err := os.Symlink(field.target, filepath.Join(dir, field.file)); err != nil {
				t.Fatal(err)
			}
			rr := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape(field.name+"/zenbundle.json"), nil, bundleBearer("secret-token"))
			if rr.Code != 422 || bundleDecodeResponse(t, rr)["error"] != "bad_path" {
				t.Fatalf("%s returned HTTP %d: %s", field.name, rr.Code, rr.Body)
			}
		})
	}

	// 4. Runtime preview fetch of symlinked file escaping bundle dir -> 404
	bundleWrite(t, projectRoot, "clean/demo/zenbundle.json", bundleEncode(t, bundleObject{
		"schema": "zennotes.bundle/v1",
		"title":  "Clean",
		"entry":  "index.html",
	}))
	bundleWrite(t, projectRoot, "clean/demo/index.html", []byte("OK"))
	if err := os.Symlink("../../other/sibling.png", filepath.Join(projectRoot, "clean", "demo", "leak.png")); err != nil {
		t.Fatal(err)
	}
	prev := bundleIssue(t, h, "", "secret-token", `{"manifest":"clean/demo/zenbundle.json"}`, 200)
	if rr := bundleInvoke(h, "GET", bundleString(prev["root"])+"leak.png", nil, map[string]string{"Origin": "null"}); rr.Code != 404 {
		t.Fatalf("symlink leak served via preview: HTTP %d", rr.Code)
	}
}

func TestBundleRedirectedStoreAndMetaFailClosed(t *testing.T) {
	projectRoot, vaultRoot, _, _, h := setupProjectBundleServer(t, "secret-token")
	bundleDir := filepath.Join(projectRoot, "art", "demo")
	assetSHA := makeReviewableBundle(t, bundleDir, []byte("AUDIO-BYTES"))

	// Expected redirected store dir
	canonicalRel := "art/demo"
	expectedKey := bundleSHA([]byte("v1:" + canonicalRel))[:32]
	redirectStoreDir := filepath.Join(vaultRoot, "artifacts", "bundles", expectedKey)

	// 1. Read info before any write -> empty store, does NOT create store dirs
	rr := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("art/demo/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf("info HTTP %d: %s", rr.Code, rr.Body)
	}
	info := bundleDecodeResponse(t, rr)
	manifestVersion := bundleString(info["manifestVersion"])
	scopeHash := bundleString(info["scopeHash"])
	if _, err := os.Stat(redirectStoreDir); !os.IsNotExist(err) {
		t.Fatalf("read info unexpectedly created store dir: %v", err)
	}

	// 2. Add mark -> initializes redirected store + meta.json + review.json, no .zenbundle inside project bundle dir
	markReq := bundleEncode(t, bundleObject{
		"manifest": "art/demo/zenbundle.json",
		"item":     "a",
		"op":       "add",
		"markId":   "11111111-1111-4111-8111-111111111111",
		"by":       "user",
		"note":     "check intro",
		"start_ms": 100,
	})
	rr = bundleInvoke(h, "POST", "/api/bundles/marks", markReq, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf("marks add HTTP %d: %s", rr.Code, rr.Body)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, ".zenbundle")); !os.IsNotExist(err) {
		t.Fatalf("redirected bundle created local .zenbundle: %v", err)
	}

	// Verify meta.json content and .lock persistence
	metaRaw, err := os.ReadFile(filepath.Join(redirectStoreDir, "meta.json"))
	if err != nil {
		t.Fatalf("missing meta.json: %v", err)
	}
	metaObj, err := bundleJSON(metaRaw)
	if err != nil || bundleInt(metaObj["v"]) != 1 || metaObj["rel_dir"] != canonicalRel {
		t.Fatalf("unexpected meta.json: %s", metaRaw)
	}
	lockInfoBefore, err := os.Lstat(filepath.Join(redirectStoreDir, ".lock"))
	if err != nil || !lockInfoBefore.Mode().IsRegular() {
		t.Fatalf("missing or non-regular .lock: %v", err)
	}

	// 3. Decide review -> updates review.json and appends log.jsonl
	decideReq := bundleEncode(t, bundleObject{
		"op":                "decide",
		"manifest":          "art/demo/zenbundle.json",
		"rev":               0,
		"manifestVersion":   manifestVersion,
		"scopeHash":         scopeHash,
		"item":              "a",
		"decision":          "approve",
		"expectedAssetHash": assetSHA,
		"marksRev":          1,
	})
	rr = bundleInvoke(h, "POST", "/api/bundles/review", decideReq, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf("review decide HTTP %d: %s", rr.Code, rr.Body)
	}
	lockInfoAfter, err := os.Lstat(filepath.Join(redirectStoreDir, ".lock"))
	if err != nil || !os.SameFile(lockInfoBefore, lockInfoAfter) {
		t.Fatal(".lock inode changed or removed (must NEVER unlink .lock)")
	}
	logRaw, err := os.ReadFile(filepath.Join(redirectStoreDir, "log.jsonl"))
	if err != nil || bytes.Count(logRaw, []byte{'\n'}) != 1 {
		t.Fatalf("unexpected log.jsonl: err=%v content=%q", err, logRaw)
	}

	// 4. Vault bundle addressed via .maxa/ stores in <bundle_real_dir>/.zenbundle/, NOT artifacts/bundles/
	vaultBundleDir := filepath.Join(vaultRoot, "drafts", "in_vault")
	vaultAssetSHA := makeReviewableBundle(t, vaultBundleDir, []byte("VAULT-AUDIO"))
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape(".maxa/drafts/in_vault/zenbundle.json"), nil, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf("in-vault .maxa/ info HTTP %d: %s", rr.Code, rr.Body)
	}
	vInfo := bundleDecodeResponse(t, rr)
	vDecide := bundleEncode(t, bundleObject{
		"op":                "decide",
		"manifest":          ".maxa/drafts/in_vault/zenbundle.json",
		"rev":               0,
		"manifestVersion":   vInfo["manifestVersion"],
		"scopeHash":         vInfo["scopeHash"],
		"item":              "a",
		"decision":          "approve",
		"expectedAssetHash": vaultAssetSHA,
		"marksRev":          0,
	})
	rr = bundleInvoke(h, "POST", "/api/bundles/review", vDecide, bundleBearer("secret-token"))
	if rr.Code != 200 {
		t.Fatalf("in-vault .maxa/ review HTTP %d: %s", rr.Code, rr.Body)
	}
	if _, err := os.Stat(filepath.Join(vaultBundleDir, ".zenbundle", "review.json")); err != nil {
		t.Fatalf("in-vault bundle did not store in .zenbundle: %v", err)
	}
	vaultRedirectKey := bundleSHA([]byte("v1:.maxa/drafts/in_vault"))[:32]
	if _, err := os.Stat(filepath.Join(vaultRoot, "artifacts", "bundles", vaultRedirectKey)); !os.IsNotExist(err) {
		t.Fatalf("in-vault bundle unexpectedly created redirected store: %v", err)
	}

	// 5. Fail-closed on meta.json mismatch, corruption, deletion, or symlink
	reviewBefore, err := os.ReadFile(filepath.Join(redirectStoreDir, "review.json"))
	if err != nil {
		t.Fatal(err)
	}
	noteReq := bundleEncode(t, bundleObject{
		"op":       "note",
		"manifest": "art/demo/zenbundle.json",
		"rev":      1,
		"note":     "should fail",
	})
	badMetas := []struct {
		name string
		prep func(t *testing.T)
	}{
		{
			"rel_dir_mismatch",
			func(t *testing.T) {
				if err := os.WriteFile(filepath.Join(redirectStoreDir, "meta.json"), []byte(`{"v":1,"rel_dir":"other/bundle"}`), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			"wrong_version",
			func(t *testing.T) {
				if err := os.WriteFile(filepath.Join(redirectStoreDir, "meta.json"), []byte(`{"v":2,"rel_dir":"art/demo"}`), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			"corrupt_json",
			func(t *testing.T) {
				if err := os.WriteFile(filepath.Join(redirectStoreDir, "meta.json"), []byte(`{bad`), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			"missing_meta_with_existing_review",
			func(t *testing.T) {
				if err := os.Remove(filepath.Join(redirectStoreDir, "meta.json")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			"symlink_meta",
			func(t *testing.T) {
				_ = os.Remove(filepath.Join(redirectStoreDir, "meta.json"))
				fake := filepath.Join(t.TempDir(), "fake.json")
				_ = os.WriteFile(fake, []byte(`{"v":1,"rel_dir":"art/demo"}`), 0600)
				if err := os.Symlink(fake, filepath.Join(redirectStoreDir, "meta.json")); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			},
		},
	}

	for _, tc := range badMetas {
		t.Run("meta_"+tc.name, func(t *testing.T) {
			tc.prep(t)
			if r := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("art/demo/zenbundle.json"), nil, bundleBearer("secret-token")); r.Code != 500 || bundleDecodeResponse(t, r)["code"] != "review_corrupt" {
				t.Fatalf("info on %s: HTTP %d %s", tc.name, r.Code, r.Body)
			}
			if r := bundleInvoke(h, "POST", "/api/bundles/review", noteReq, bundleBearer("secret-token")); r.Code != 500 || bundleDecodeResponse(t, r)["code"] != "review_corrupt" {
				t.Fatalf("review on %s: HTTP %d %s", tc.name, r.Code, r.Body)
			}
			if r := bundleInvoke(h, "POST", "/api/bundles/marks", markReq, bundleBearer("secret-token")); r.Code != 500 || bundleDecodeResponse(t, r)["code"] != "review_corrupt" {
				t.Fatalf("marks on %s: HTTP %d %s", tc.name, r.Code, r.Body)
			}
			reviewAfter, err := os.ReadFile(filepath.Join(redirectStoreDir, "review.json"))
			if err != nil || !bytes.Equal(reviewBefore, reviewAfter) {
				t.Fatalf("review.json mutated during %s", tc.name)
			}
		})
	}

	// 6. Symlinked redirected store directory must fail closed on both read and write
	t.Run("symlink_store_dir", func(t *testing.T) {
		outsideStore := t.TempDir()
		bundleWrite(t, outsideStore, "meta.json", []byte(`{"v":1,"rel_dir":"art/sym"}`))
		symDir := filepath.Join(projectRoot, "art", "sym")
		makeReviewableBundle(t, symDir, []byte("SYM-AUDIO"))
		symKey := bundleRedirectKey("art/sym")
		if err := os.Symlink(outsideStore, filepath.Join(vaultRoot, "artifacts", "bundles", symKey)); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if r := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("art/sym/zenbundle.json"), nil, bundleBearer("secret-token")); r.Code != 500 || bundleDecodeResponse(t, r)["code"] != "review_corrupt" {
			t.Fatalf("symlink store dir info: HTTP %d %s", r.Code, r.Body)
		}
		symNote := bundleEncode(t, bundleObject{
			"op":       "note",
			"manifest": "art/sym/zenbundle.json",
			"rev":      0,
			"note":     "should reject",
		})
		if r := bundleInvoke(h, "POST", "/api/bundles/review", symNote, bundleBearer("secret-token")); r.Code != 500 || bundleDecodeResponse(t, r)["code"] != "review_write_failed" {
			t.Fatalf("symlink store dir review: HTTP %d %s", r.Code, r.Body)
		}
	})
}

func TestBundleRedirectedStoreMultiProjectPreview(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s, _, reg, _, _ := multiProjectFixture(t, "/notes")
	h := s.Router()

	alphaRoot := reg.Projects[0].ProjectRoot
	makeReviewableBundle(t, filepath.Join(alphaRoot, "games", "hero"), []byte("HERO-WAV"))

	hasRuntime := func(id string) bool {
		s.host.mu.Lock()
		defer s.host.mu.Unlock()
		return s.host.entries[id].runtime != nil
	}

	prev := bundleIssue(t, h, "/notes/p/alpha", "host-test-token", `{"manifest":"games/hero/zenbundle.json"}`, 200)
	u := bundleString(prev["url"])
	if !strings.HasPrefix(u, "/notes/p/alpha/preview/") {
		t.Fatalf("unexpected url: %s", u)
	}
	// Cross-project token must fail 404 without opening beta
	if rr := bundleInvoke(h, "GET", strings.Replace(u, "/alpha/", "/beta/", 1), nil, nil); rr.Code != 404 || hasRuntime("beta") {
		t.Fatalf("cross-project project-root token opened beta: %d", rr.Code)
	}
	if rr := bundleInvoke(h, "GET", u, nil, map[string]string{"Origin": "null"}); rr.Code != 200 {
		t.Fatalf("multi-project project-root preview HTTP %d: %s", rr.Code, rr.Body)
	}
	// Key rotation invalidates project-root preview token
	if rr := bundleInvoke(h, "POST", "/notes/api/session/rotate-token", []byte(`{"currentToken":"host-test-token","newToken":"rotated-project-host-token"}`), bundleBearer("host-test-token")); rr.Code != 200 {
		t.Fatalf("rotate HTTP %d: %s", rr.Code, rr.Body)
	}
	if rr := bundleInvoke(h, "GET", u, nil, nil); rr.Code != 404 {
		t.Fatalf("project-root token survived rotation: %d", rr.Code)
	}
}

func TestBundleRedirectedStoreConcurrentReviewAndMarksStress(t *testing.T) {
	projectRoot, vaultRoot, _, _, h := setupProjectBundleServer(t, "stress-token")
	bundleDir := filepath.Join(projectRoot, "stress", "pkg")

	// Build bundle with 8 items so multiple marks + review decisions contend heavily on redirected store
	items := make([]any, 0, 8)
	itemSHAs := make(map[string]string, 8)
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("item%d", i)
		data := []byte(fmt.Sprintf("payload-%d", i))
		sha := bundleSHA(data)
		itemSHAs[id] = sha
		bundleWrite(t, bundleDir, id+".wav", data)
		items = append(items, bundleObject{"id": id, "asset": id + ".wav", "sha256": sha, "kind": "audio"})
	}
	bundleWrite(t, bundleDir, "zenbundle.json", bundleEncode(t, bundleObject{
		"schema": "zennotes.bundle/v1",
		"title":  "Stress",
		"entry":  "index.html",
		"items":  items,
		"review": bundleObject{
			"purpose":       "release",
			"label":         "Stress review",
			"decisions":     []string{"approve", "revise", "reject"},
			"note_required": []string{"revise"},
		},
	}))
	bundleWrite(t, bundleDir, "index.html", []byte("<!doctype html>"))

	rr := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("stress/pkg/zenbundle.json"), nil, bundleBearer("stress-token"))
	if rr.Code != 200 {
		t.Fatalf("info HTTP %d: %s", rr.Code, rr.Body)
	}
	info := bundleDecodeResponse(t, rr)
	manifestVersion := bundleString(info["manifestVersion"])
	scopeHash := bundleString(info["scopeHash"])

	// Phase 1: 16 concurrent rev=0 decide requests -> exactly 1 succeeds, 15 conflict
	const racers = 16
	decideReq := bundleEncode(t, bundleObject{
		"op":                "decide",
		"manifest":          "stress/pkg/zenbundle.json",
		"rev":               0,
		"manifestVersion":   manifestVersion,
		"scopeHash":         scopeHash,
		"item":              "item0",
		"decision":          "approve",
		"expectedAssetHash": itemSHAs["item0"],
		"marksRev":          0,
	})
	statuses := make(chan int, racers)
	var wg sync.WaitGroup
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := bundleInvoke(h, "POST", "/api/bundles/review", decideReq, bundleBearer("stress-token"))
			statuses <- r.Code
		}()
	}
	wg.Wait()
	close(statuses)
	okCount, conflictCount := 0, 0
	for code := range statuses {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Errorf("unexpected decide status %d", code)
		}
	}
	if okCount != 1 || conflictCount != racers-1 {
		t.Fatalf("concurrent decide got %d ok / %d conflict, want 1 / %d", okCount, conflictCount, racers-1)
	}

	// Phase 2: 24 concurrent mark additions (3 marks across 8 items) + concurrent review note retries
	var stressWG sync.WaitGroup
	errs := make(chan string, 64)
	for i := 0; i < 8; i++ {
		for m := 0; m < 3; m++ {
			itemIdx, markIdx := i, m
			stressWG.Add(1)
			go func() {
				defer stressWG.Done()
				markID := fmt.Sprintf("00000000-0000-4000-8000-%04d0000%04d", itemIdx, markIdx)
				body := bundleEncode(t, bundleObject{
					"manifest": "stress/pkg/zenbundle.json",
					"item":     fmt.Sprintf("item%d", itemIdx),
					"op":       "add",
					"markId":   markID,
					"by":       "user",
					"note":     fmt.Sprintf("mark %d-%d", itemIdx, markIdx),
					"start_ms": markIdx * 100,
				})
				r := bundleInvoke(h, "POST", "/api/bundles/marks", body, bundleBearer("stress-token"))
				if r.Code != 200 {
					errs <- fmt.Sprintf("mark %d-%d HTTP %d: %s", itemIdx, markIdx, r.Code, r.Body)
				}
			}()
		}
	}
	// Concurrent review note writers that retry on 409 conflict
	for w := 0; w < 4; w++ {
		workerID := w
		stressWG.Add(1)
		go func() {
			defer stressWG.Done()
			for attempt := 0; attempt < 20; attempt++ {
				infoResp := bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("stress/pkg/zenbundle.json"), nil, bundleBearer("stress-token"))
				if infoResp.Code != 200 {
					errs <- fmt.Sprintf("worker %d info HTTP %d", workerID, infoResp.Code)
					return
				}
				var parsed map[string]any
				if err := json.Unmarshal(infoResp.Body.Bytes(), &parsed); err != nil {
					errs <- fmt.Sprintf("worker %d bad json: %v", workerID, err)
					return
				}
				rev := int64(parsed["review"].(map[string]any)["rev"].(float64))
				body := bundleEncode(t, bundleObject{
					"op":       "note",
					"manifest": "stress/pkg/zenbundle.json",
					"rev":      rev,
					"note":     fmt.Sprintf("note from worker %d", workerID),
				})
				r := bundleInvoke(h, "POST", "/api/bundles/review", body, bundleBearer("stress-token"))
				if r.Code == 200 {
					return
				}
				if r.Code != 409 {
					errs <- fmt.Sprintf("worker %d note HTTP %d: %s", workerID, r.Code, r.Body)
					return
				}
			}
			errs <- fmt.Sprintf("worker %d exhausted retries", workerID)
		}()
	}
	stressWG.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}

	// Verify final store consistency: all 24 marks persisted, rev == 1 + 4 == 5, log.jsonl has 5 lines
	key := bundleRedirectKey("stress/pkg")
	storeDir := filepath.Join(vaultRoot, "artifacts", "bundles", key)
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("stress/pkg/zenbundle.json"), nil, bundleBearer("stress-token"))
	if rr.Code != 200 {
		t.Fatalf("final info HTTP %d: %s", rr.Code, rr.Body)
	}
	revObj := bundleDecodeResponse(t, rr)["review"].(map[string]any)
	if bundleInt(revObj["rev"]) != 5 {
		t.Fatalf("final rev=%v want 5", revObj["rev"])
	}
	drafts := revObj["drafts"].(map[string]any)
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("item%d", i)
		d := drafts[id].(map[string]any)
		marks := d["marks"].([]any)
		if len(marks) != 3 || bundleInt(d["marksRev"]) != 3 {
			t.Fatalf("%s marks=%d marksRev=%v want 3/3", id, len(marks), d["marksRev"])
		}
	}
	logRaw, err := os.ReadFile(filepath.Join(storeDir, "log.jsonl"))
	if err != nil || bytes.Count(logRaw, []byte{'\n'}) != 5 {
		t.Fatalf("log.jsonl lines=%d err=%v want 5", bytes.Count(logRaw, []byte{'\n'}), err)
	}

	// Phase 3 (Unix): verify kernel flock(2) blocks concurrent write until external lock releases
	if runtime.GOOS != "windows" {
		lockFile, err := os.OpenFile(filepath.Join(storeDir, ".lock"), os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := bundleLock(lockFile); err != nil {
			lockFile.Close()
			t.Fatal(err)
		}
		done := make(chan int, 1)
		go func() {
			body := bundleEncode(t, bundleObject{
				"op":       "note",
				"manifest": "stress/pkg/zenbundle.json",
				"rev":      5,
				"note":     "after external flock",
			})
			r := bundleInvoke(h, "POST", "/api/bundles/review", body, bundleBearer("stress-token"))
			done <- r.Code
		}()
		select {
		case code := <-done:
			lockFile.Close()
			t.Fatalf("write completed (HTTP %d) while external flock was held!", code)
		case <-time.After(80 * time.Millisecond):
		}
		lockFile.Close()
		select {
		case code := <-done:
			if code != 200 {
				t.Fatalf("write after flock release returned HTTP %d", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("write did not complete after flock release")
		}
	}
}
