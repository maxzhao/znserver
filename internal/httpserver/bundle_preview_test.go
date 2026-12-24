package httpserver

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/ZenNotes/znserver/internal/watcher"
)

func bundleBearer(token string) map[string]string {
	return map[string]string{"Content-Type": "application/json", "X-Zen-Request": "1", "Authorization": "Bearer " + token}
}
func bundleIssue(t *testing.T, h http.Handler, base, token, body string, want int) bundleObject {
	t.Helper()
	rr := bundleInvoke(h, "POST", base+"/api/bundles/preview-url", []byte(body), bundleBearer(token))
	if rr.Code != want {
		t.Fatalf("issue HTTP %d want %d: %s", rr.Code, want, rr.Body)
	}
	return bundleDecodeResponse(t, rr)
}
func seedBundlePreview(t *testing.T, root string) {
	t.Helper()
	bundleWrite(t, root, "r/zenbundle.json", basicBundleManifest())
	bundleWrite(t, root, "r/index.html", []byte(`<script src="__zen/bridge-v1.js"></script>`))
	bundleWrite(t, root, "r/a.wav", bytes.Repeat([]byte("RIFF"), 256))
}
func TestBundlePreviewLifecycle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	seedBundlePreview(t, root)
	v := newBundleTestVault(t, root)
	cfg := config.Config{AuthToken: "current-fixture-token", BasePath: "/notes", DisableWatcher: true}
	watch := watcher.Disabled(root)
	t.Cleanup(watch.Close)
	s := New(v, watch, nil, cfg)
	h := s.Router()
	rr := bundleInvoke(h, "GET", "/notes/api/capabilities", nil, bundleBearer(cfg.AuthToken))
	if m := bundleDecodeResponse(t, rr)["bundles"].(map[string]any); m["preview"] != true || m["review"] != true {
		t.Fatal(m)
	}
	if rr = bundleInvoke(h, "GET", "/notes/api/bundles", nil, nil); rr.Code != 401 {
		t.Fatalf("unauthenticated index: %d", rr.Code)
	}
	info := bundleIssue(t, h, "/notes", cfg.AuthToken, `{"manifest":"r/zenbundle.json"}`, 200)
	prefix := bundleString(info["root"])
	entry := bundleString(info["url"])
	if !strings.HasPrefix(prefix, "/notes/preview/") || !strings.HasPrefix(entry, prefix+"index.html?v=") {
		t.Fatalf("unexpected URL payload: %v", info)
	}
	exp := time.UnixMilli(bundleInt(info["expiresAt"]))
	if ttl := time.Until(exp); ttl > 12*time.Hour || ttl < 12*time.Hour-2*time.Second {
		t.Fatalf("unexpected expiry: %s", ttl)
	}
	media := prefix + "a.wav?v=" + bundleSHA(bytes.Repeat([]byte("RIFF"), 256))[:16]
	cspPrefix := "http://bundle.test" + prefix
	for _, c := range []struct {
		name, method, path, byteRange string
		status                        int
		contentRange                  string
	}{
		{"entry", "GET", entry, "", 200, ""}, {"head", "HEAD", media, "", 200, ""}, {"range", "GET", media, "bytes=0-63", 206, "bytes 0-63/1024"}, {"unsatisfiable", "GET", media, "bytes=1024-", 416, "bytes */1024"}, {"version_before_range", "GET", prefix + "a.wav?v=badhash", "bytes=1024-", 409, ""}, {"bridge", "GET", prefix + bundleBridgePath, "", 200, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			// No cookies or bearer. Origin:null is expected from sandboxed fetch.
			rr := bundleInvoke(h, c.method, c.path, nil, map[string]string{"Origin": "null", "Range": c.byteRange})
			if rr.Code != c.status {
				t.Fatalf("HTTP %d want %d: %s", rr.Code, c.status, rr.Body)
			}
			wantCSP := strings.NewReplacer(" P", " "+cspPrefix, " A", " http://bundle.test").Replace(bundleCSP)
			for k, v := range map[string]string{"Content-Security-Policy": wantCSP, "Access-Control-Allow-Origin": "*", "Access-Control-Allow-Credentials": "", "Access-Control-Expose-Headers": "Content-Range, Accept-Ranges", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer"} {
				if got := rr.Header().Get(k); got != v {
					t.Errorf("%s=%q want %q", k, got, v)
				}
			}
			if got := rr.Header().Get("Content-Range"); got != c.contentRange {
				t.Errorf("Content-Range=%q want %q", got, c.contentRange)
			}
			if c.name == "head" && (rr.Body.Len() != 0 || rr.Header().Get("Content-Type") != "audio/wav" || rr.Header().Get("Content-Length") != "1024") {
				t.Fatal("incorrect HEAD metadata")
			}
			if c.name == "range" && rr.Body.Len() != 64 {
				t.Error("incorrect range body length")
			}
			if c.name == "version_before_range" && bundleDecodeResponse(t, rr)["code"] != "asset_version_mismatch" {
				t.Error("incorrect version error code")
			}
			if c.name == "bridge" && (!bytes.Equal(rr.Body.Bytes(), bundleBridge) || rr.Header().Get("Content-Type") != "text/javascript; charset=utf-8") {
				t.Error("embedded script mismatches")
			}
		})
	}
	if _, ok := s.loggedOrigins.Load("null"); ok {
		t.Error("preview polluted CORS reject log")
	}
	vid, e := bundleVaultID(v)
	if e != nil {
		t.Fatal(e)
	}
	key, e := bundleKey(vid, "", root, bundleKeyRead)
	if e != nil {
		t.Fatal(e)
	}
	dir, e := bundleKeyDir()
	if e != nil {
		t.Fatal(e)
	}
	files, e := os.ReadDir(dir)
	if e != nil {
		t.Fatal(e)
	}
	for _, file := range files {
		st, e := file.Info()
		if e != nil {
			t.Fatal(e)
		}
		if st.Mode().Perm()&0077 != 0 {
			t.Fatalf("non-private preview key or lock mode: %s", st.Mode())
		}
	}
	bad := bundleSign(bundleToken{V: 1, Kind: "bundle", VID: vid, Scope: "r", Expires: time.Now().Unix() - 1}, key)
	malformed := strings.Replace(prefix, "/preview/", "/preview/x", 1)
	for _, target := range []string{malformed + "index.html", "/notes/preview/" + bad + "/index.html", prefix + "./index.html", prefix + "%2e%2e/index.html", prefix + ".zenbundle/review.json", prefix + "__zen/no.js", prefix + "%2findex.html"} {
		rr = bundleInvoke(h, "GET", target, nil, nil)
		if rr.Code != 404 || rr.Body.Len() != 0 {
			t.Errorf("%s returned %d/%q", target, rr.Code, rr.Body.String())
		}
	}
	bundleWrite(t, root, "r/.zenbundle/review.json", []byte("private"))
	if e = os.Symlink(".zenbundle/review.json", filepath.Join(root, "r/alias.txt")); e == nil {
		if r := bundleInvoke(h, "GET", prefix+"alias.txt", nil, nil); r.Code != 404 {
			t.Error("private alias was previewed")
		}
	}
	if _, e = v.SetSettings(vault.VaultSettings{ExcludedPaths: []string{"r/a.wav"}}); e != nil {
		t.Fatal(e)
	}
	if r := bundleInvoke(h, "GET", media, nil, nil); r.Code != 404 {
		t.Error("excluded asset was previewed")
	}
	restarted := New(newBundleTestVault(t, root), nil, nil, cfg)
	if r := bundleInvoke(restarted.Router(), "GET", entry, nil, nil); r.Code != 200 {
		t.Fatalf("token did not survive restart: %d", r.Code)
	}
	rr = bundleInvoke(h, "POST", "/notes/api/session/rotate-token", []byte(`{"currentToken":"current-fixture-token","newToken":"changed-fixture-token"}`), bundleBearer(cfg.AuthToken))
	if rr.Code != 200 {
		t.Fatalf("rotate failed: %s", rr.Body)
	}
	if r := bundleInvoke(h, "GET", entry, nil, nil); r.Code != 404 {
		t.Error("token survived rotation")
	}
	second := bundleIssue(t, h, "/notes", "changed-fixture-token", `{"manifest":"r/zenbundle.json"}`, 200)
	other := t.TempDir()
	seedBundlePreview(t, other)
	if _, e = s.switchVaultRoot(other); e != nil {
		t.Fatal(e)
	}
	defer s.currentWatcher().Close()
	if r := bundleInvoke(h, "GET", bundleString(second["url"]), nil, nil); r.Code != 404 {
		t.Error("token survived Vault switch")
	}
}

func TestBundlePreviewStandaloneAndCORS(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	v := newBundleTestVault(t, root)
	seedBundlePreview(t, root)
	for _, p := range []string{"shallow.html", "drafts/shallow.html", "drafts/fixture/a b.html", "r/deep/a b.html", "drafts/fixture/x.txt"} {
		bundleWrite(t, root, p, []byte("file"))
	}
	s := New(v, nil, nil, config.Config{AllowedOrigins: []string{"https://client.test", "*"}})
	h := s.Router()
	for _, c := range []struct {
		body   string
		status int
		code   string
	}{
		{`{"html":"shallow.html"}`, 422, "scope_too_broad"}, {`{"html":"drafts/shallow.html"}`, 422, "scope_too_broad"}, {`{"html":"drafts/missing.html"}`, 404, "not_found"}, {`{"html":"drafts/fixture/x.txt"}`, 422, "not_html"}, {`{"html":"r/index.html","manifest":"r/zenbundle.json"}`, 400, "bad_request"},
	} {
		m := bundleIssue(t, h, "", "", c.body, c.status)
		if m["code"] != c.code {
			t.Fatal(m)
		}
	}
	standalone := bundleIssue(t, h, "", "", `{"html":"drafts/fixture/a b.html"}`, 200)
	if u := bundleString(standalone["url"]); !strings.Contains(u, "a%20b.html?v=") || bundleInvoke(h, "GET", u, nil, nil).Code != 200 {
		t.Fatalf("standalone URL unusable: %s", u)
	}
	if rr := bundleInvoke(h, "GET", bundleString(standalone["root"])+bundleBridgePath, nil, nil); rr.Code != 404 {
		t.Error("standalone token exposes bundle bridge")
	}
	if rr := bundleInvoke(h, "GET", bundleString(standalone["root"])+bundleVendorPrefix+"three@0.186/build/three.module.js", nil, nil); rr.Code != 200 || rr.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("standalone token did not serve read-only vendor three.module.js: %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	inside := bundleIssue(t, h, "", "", `{"html":"r/deep/a b.html"}`, 200)
	if !strings.Contains(bundleString(inside["url"]), "/deep/a%20b.html?v=") || bundleInvoke(h, "GET", bundleString(inside["root"])+bundleBridgePath, nil, nil).Code != 200 {
		t.Fatal("HTML inside bundle not issued as bundle")
	}
	for _, c := range []struct {
		origin string
		status int
	}{{"https://client.test", 200}, {"http://bundle.test", 200}, {"https://not-listed.test", 403}, {"null", 403}, {"*", 403}} {
		headers := map[string]string{"Origin": c.origin, "Content-Type": "application/json", "X-Zen-Request": "1"}
		rr := bundleInvoke(h, "POST", "/api/bundles/preview-url", []byte(`{"manifest":"r/zenbundle.json"}`), headers)
		if rr.Code != c.status {
			t.Errorf("origin %s status=%d want %d: %s", c.origin, rr.Code, c.status, rr.Body)
		}
	}
	rr := bundleInvoke(h, "OPTIONS", "/api/bundles/preview-url", nil, map[string]string{"Origin": "https://client.test", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "x-zen-request"})
	if rr.Code != 204 || !strings.Contains(rr.Header().Get("Access-Control-Allow-Headers"), "X-Zen-Request") {
		t.Fatal("allowed preflight missing CSRF header")
	}
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest="+url.QueryEscape("r/zenbundle.json"), nil, nil)
	m := bundleDecodeResponse(t, rr)
	if rr.Code != 200 || m["scopeHash"] != nil || m["scopeOk"] != true {
		t.Fatal(m)
	}
	i := m["items"].([]any)[0].(map[string]any)
	original := i["sha256"]
	bundleWrite(t, root, "r/a.wav", []byte("changed"))
	rr = bundleInvoke(h, "GET", "/api/bundles/info?manifest=r%2Fzenbundle.json", nil, nil)
	i = bundleDecodeResponse(t, rr)["items"].([]any)[0].(map[string]any)
	if original == i["sha256"] || i["sha256"] != bundleSHA([]byte("changed")) {
		t.Error("bundle info returned stale asset digest")
	}
}

func TestBundlePreviewMultiProjectLazyOpen(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s, _, reg, _, _ := multiProjectFixture(t, "/notes")
	h := s.Router()
	for _, e := range reg.Projects {
		seedBundlePreview(t, filepath.Join(e.ProjectRoot, ".maxa"))
	}
	hasRuntime := func(id string) bool {
		s.host.mu.Lock()
		defer s.host.mu.Unlock()
		return s.host.entries[id].runtime != nil
	}
	if r := bundleInvoke(h, "GET", "/notes/p/beta/preview/bad/index.html", nil, nil); r.Code != 404 || r.Body.Len() != 0 || hasRuntime("beta") {
		t.Fatal("invalid token opened project")
	}
	a := bundleIssue(t, h, "/notes/p/alpha", "host-test-token", `{"manifest":"r/zenbundle.json"}`, 200)
	u := bundleString(a["url"])
	if !strings.HasPrefix(u, "/notes/p/alpha/preview/") {
		t.Fatal(u)
	}
	if r := bundleInvoke(h, "GET", strings.Replace(u, "/alpha/", "/beta/", 1), nil, nil); r.Code != 404 || hasRuntime("beta") {
		t.Fatal("cross-project token opened project")
	}
	if r := bundleInvoke(h, "GET", u, nil, map[string]string{"Origin": "null"}); r.Code != 200 || r.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("multi preview: %d %s", r.Code, r.Body)
	}
	alphaVendor := bundleString(a["root"]) + bundleVendorPrefix + "three@0.186/build/three.module.js"
	if r := bundleInvoke(h, "GET", alphaVendor, nil, map[string]string{"Origin": "null"}); r.Code != 200 || r.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("multi preview vendor: %d %s", r.Code, r.Body)
	} else {
		wantMultiCSP := strings.NewReplacer(" P", " http://bundle.test"+bundleString(a["root"]), " A", " http://bundle.test").Replace(bundleCSP)
		if got := r.Header().Get("Content-Security-Policy"); got != wantMultiCSP {
			t.Fatalf("multi preview vendor CSP=%q want %q", got, wantMultiCSP)
		}
	}
	if r := bundleInvoke(h, "GET", strings.Replace(alphaVendor, "/alpha/", "/beta/", 1), nil, nil); r.Code != 404 || hasRuntime("beta") {
		t.Fatal("cross-project vendor token opened beta project")
	}
	alphaVfx := bundleString(a["root"]) + bundleVendorPrefix + "maxa-vfx@1/vfx-host.mjs"
	if r := bundleInvoke(h, "GET", alphaVfx, nil, map[string]string{"Origin": "null"}); r.Code != 200 || r.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("multi preview vfx: %d %s", r.Code, r.Body)
	}
	if r := bundleInvoke(h, "GET", strings.Replace(alphaVfx, "/alpha/", "/beta/", 1), nil, nil); r.Code != 404 || hasRuntime("beta") {
		t.Fatal("cross-project vfx token opened beta project")
	}
	rr := bundleInvoke(h, "POST", "/notes/api/session/rotate-token", []byte(`{"currentToken":"host-test-token","newToken":"rotated-host-test-token"}`), bundleBearer("host-test-token"))
	if rr.Code != 200 {
		t.Fatalf("host rotation: %d %s", rr.Code, rr.Body)
	}
	if r := bundleInvoke(h, "GET", u, nil, nil); r.Code != 404 {
		t.Fatal("multi-project token survived rotation")
	}
	bundleIssue(t, h, "/notes/p/alpha", "rotated-host-test-token", `{"manifest":"r/zenbundle.json"}`, 200)
}

func TestBundleDecideConcurrentRevision(t *testing.T) {
	data := bundleVector(t, "review-marks-vectors.json")
	root := t.TempDir()
	bundleMaterialize(t, root, data["fixture"].(map[string]any)["tree"].(map[string]any), nil)
	v := newBundleTestVault(t, root)
	h := New(v, nil, nil, config.Config{AuthToken: "test"}).Router()
	req := bundleEncode(t, data["review"].([]any)[0].(map[string]any)["request"])
	const n = 12
	statuses := make(chan int, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := bundleInvoke(h, "POST", "/api/bundles/review", req, bundleBearer("test"))
			statuses <- r.Code
		}()
	}
	wg.Wait()
	close(statuses)
	ok, conflict := 0, 0
	for code := range statuses {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Fatal(fmt.Sprintf("%d commits / %d conflicts", ok, conflict))
	}
}

func TestBundlePreviewVendorThreeRuntime(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	seedBundlePreview(t, root)
	v := newBundleTestVault(t, root)
	cfg := config.Config{AuthToken: "current-fixture-token", BasePath: "/notes", DisableWatcher: true}
	watch := watcher.Disabled(root)
	t.Cleanup(watch.Close)
	s := New(v, watch, nil, cfg)
	h := s.Router()

	info := bundleIssue(t, h, "/notes", cfg.AuthToken, `{"manifest":"r/zenbundle.json"}`, 200)
	prefix := bundleString(info["root"])
	cspPrefix := "http://bundle.test" + prefix
	wantCSP := strings.NewReplacer(" P", " "+cspPrefix, " A", " http://bundle.test").Replace(bundleCSP)

	files := []struct {
		sub  string
		mime string
	}{
		{"three@0.186/build/three.module.js", "text/javascript; charset=utf-8"},
		{"three@0.186/build/three.core.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/loaders/GLTFLoader.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/loaders/DRACOLoader.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/utils/BufferGeometryUtils.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/utils/SkeletonUtils.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/controls/OrbitControls.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/environments/RoomEnvironment.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/libs/draco/gltf/draco_decoder.js", "text/javascript; charset=utf-8"},
		{"three@0.186/examples/jsm/libs/draco/gltf/draco_decoder.wasm", "application/wasm"},
		{"three@0.186/examples/jsm/libs/draco/gltf/draco_wasm_wrapper.js", "text/javascript; charset=utf-8"},
		{"postprocessing@6.39/build/index.js", "text/javascript; charset=utf-8"},
		{"three.quarks@0.18/three.quarks.esm.js", "text/javascript; charset=utf-8"},
		{"three.quarks@0.18/quarks.core.esm.js", "text/javascript; charset=utf-8"},
		{"maxa-vfx@1/vfx-kit.mjs", "text/javascript; charset=utf-8"},
		{"maxa-vfx@1/vfx-host.mjs", "text/javascript; charset=utf-8"},
		{"maxa-vfx@1/presets.mjs", "text/javascript; charset=utf-8"},
		{"maxa-vfx@1/textures/soft_glow.png", "image/png"},
		{"maxa-vfx@1/textures/spark_flare.png", "image/png"},
		{"maxa-vfx@1/textures/slash_streak.png", "image/png"},
		{"maxa-vfx@1/textures/smoke_billow.png", "image/png"},
		{"maxa-vfx@1/textures/splash_flipbook_4x4.png", "image/png"},
	}

	for _, tc := range files {
		t.Run(tc.sub, func(t *testing.T) {
			expected, err := fs.ReadFile(bundleVendorRoot, tc.sub)
			if err != nil {
				t.Fatalf("read embedded %s: %v", tc.sub, err)
			}
			target := prefix + bundleVendorPrefix + tc.sub
			rr := bundleInvoke(h, "GET", target, nil, map[string]string{"Origin": "null"})
			if rr.Code != 200 {
				t.Fatalf("GET %s HTTP %d: %s", tc.sub, rr.Code, rr.Body)
			}
			if !bytes.Equal(rr.Body.Bytes(), expected) {
				t.Fatalf("body mismatch for %s", tc.sub)
			}
			for k, want := range map[string]string{
				"Content-Type":                  tc.mime,
				"Content-Security-Policy":       wantCSP,
				"Access-Control-Allow-Origin":   "*",
				"Access-Control-Expose-Headers": "Content-Range, Accept-Ranges",
				"Cache-Control":                 "no-store",
				"X-Content-Type-Options":        "nosniff",
				"Referrer-Policy":               "no-referrer",
			} {
				if got := rr.Header().Get(k); got != want {
					t.Errorf("%s=%q want %q", k, got, want)
				}
			}

			// HEAD and pinned ?v= verification.
			head := bundleInvoke(h, "HEAD", target, nil, map[string]string{"Origin": "null"})
			if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Type") != tc.mime || head.Header().Get("Content-Length") != fmt.Sprintf("%d", len(expected)) {
				t.Fatalf("HEAD %s unexpected: code=%d len=%d ct=%q cl=%q", tc.sub, head.Code, head.Body.Len(), head.Header().Get("Content-Type"), head.Header().Get("Content-Length"))
			}
			pinnedOK := bundleInvoke(h, "GET", target+"?v="+bundleSHA(expected)[:16], nil, map[string]string{"Origin": "null"})
			if pinnedOK.Code != 200 {
				t.Fatalf("pinned ?v= %s HTTP %d", tc.sub, pinnedOK.Code)
			}
		})
	}

	// Range and ?v= mismatch on draco_decoder.wasm.
	wasmPath := prefix + bundleVendorPrefix + "three@0.186/examples/jsm/libs/draco/gltf/draco_decoder.wasm"
	wasmBytes, err := fs.ReadFile(bundleVendorRoot, "three@0.186/examples/jsm/libs/draco/gltf/draco_decoder.wasm")
	if err != nil {
		t.Fatal(err)
	}
	rangeRR := bundleInvoke(h, "GET", wasmPath, nil, map[string]string{"Origin": "null", "Range": "bytes=0-63"})
	if rangeRR.Code != 206 || rangeRR.Body.Len() != 64 || !bytes.Equal(rangeRR.Body.Bytes(), wasmBytes[:64]) || rangeRR.Header().Get("Content-Range") != fmt.Sprintf("bytes 0-63/%d", len(wasmBytes)) {
		t.Fatalf("wasm range failed: code=%d len=%d cr=%q", rangeRR.Code, rangeRR.Body.Len(), rangeRR.Header().Get("Content-Range"))
	}
	unsatRR := bundleInvoke(h, "GET", wasmPath, nil, map[string]string{"Origin": "null", "Range": fmt.Sprintf("bytes=%d-", len(wasmBytes))})
	if unsatRR.Code != 416 {
		t.Fatalf("wasm unsatisfiable range: code=%d", unsatRR.Code)
	}
	mismatchRR := bundleInvoke(h, "GET", wasmPath+"?v=badhash", nil, map[string]string{"Origin": "null", "Range": "bytes=0-63"})
	if mismatchRR.Code != 409 || bundleDecodeResponse(t, mismatchRR)["code"] != "asset_version_mismatch" {
		t.Fatalf("wasm version mismatch: code=%d body=%s", mismatchRR.Code, mismatchRR.Body)
	}

	// Multi-project isolation also applies to VFX vendor packages, and Range/?v= works on .png/.mjs.
	pngPath := prefix + bundleVendorPrefix + "maxa-vfx@1/textures/splash_flipbook_4x4.png"
	pngBytes, err := fs.ReadFile(bundleVendorRoot, "maxa-vfx@1/textures/splash_flipbook_4x4.png")
	if err != nil {
		t.Fatal(err)
	}
	pngRangeRR := bundleInvoke(h, "GET", pngPath, nil, map[string]string{"Origin": "null", "Range": "bytes=0-31"})
	if pngRangeRR.Code != 206 || pngRangeRR.Body.Len() != 32 || !bytes.Equal(pngRangeRR.Body.Bytes(), pngBytes[:32]) {
		t.Fatalf("png range failed: code=%d len=%d", pngRangeRR.Code, pngRangeRR.Body.Len())
	}

	// Negative cases: missing files, directories, non-embedded LICENSE, and traversal attempts must return bare 404.
	for _, bad := range []string{
		prefix + "__zen/vendor",
		prefix + "__zen/vendor/",
		prefix + "__zen/vendor/three@0.186",
		prefix + "__zen/vendor/three@0.186/",
		prefix + "__zen/vendor/three@0.186/build",
		prefix + "__zen/vendor/three@0.186/LICENSE",
		prefix + "__zen/vendor/three@0.186/missing.js",
		prefix + "__zen/vendor/three@0.186/build/three.module.min.js",
		prefix + "__zen/vendor/postprocessing@6.39",
		prefix + "__zen/vendor/postprocessing@6.39/LICENSE.md",
		prefix + "__zen/vendor/three.quarks@0.18/LICENSE",
		prefix + "__zen/vendor/three.quarks@0.18/LICENSE.quarks-core",
		prefix + "__zen/vendor/maxa-vfx@1/textures",
		prefix + "__zen/vendor/maxa-vfx@1/textures/",
		prefix + "__zen/vendor/maxa-vfx@1/../three@0.186/build/three.module.js",
		prefix + "__zen/vendor/maxa-vfx@1/textures%2fsoft_glow.png",
		prefix + "__zen/vendor/../bridge-v1.js",
		prefix + "__zen/vendor/three@0.186/../bridge-v1.js",
		prefix + "__zen/vendor/%2e%2e/bridge-v1.js",
		prefix + "__zen/vendor/three@0.186/./build/three.module.js",
		prefix + "__zen/vendor/three@0.186//build/three.module.js",
		prefix + "__zen/vendor/three@0.186/build%2fthree.module.js",
		prefix + "__zen/vendor/three@0.186/build%5cthree.module.js",
		prefix + "__zen/vendor/three@0.186/.hidden",
		prefix + "__zen/vendor/three@0.186/__zen/x",
	} {
		rr := bundleInvoke(h, "GET", bad, nil, nil)
		if rr.Code != 404 || rr.Body.Len() != 0 {
			t.Errorf("%s returned %d/%q want bare 404", bad, rr.Code, rr.Body.String())
		}
	}

	// POST/PUT must also fail with bare 404.
	if rr := bundleInvoke(h, "POST", prefix+bundleVendorPrefix+"three@0.186/build/three.module.js", nil, nil); rr.Code != 404 || rr.Body.Len() != 0 {
		t.Errorf("POST vendor returned %d/%q", rr.Code, rr.Body.String())
	}

	// Removing the bundle manifest on disk must immediately invalidate virtual vendor serving.
	if err := os.Remove(filepath.Join(root, "r", "zenbundle.json")); err != nil {
		t.Fatal(err)
	}
	if rr := bundleInvoke(h, "GET", prefix+bundleVendorPrefix+"three@0.186/build/three.module.js", nil, nil); rr.Code != 404 {
		t.Errorf("deleted bundle still served vendor asset: %d", rr.Code)
	}
}
