package httpserver

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net"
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
	"github.com/ZenNotes/znserver/internal/watcher"
	"github.com/coder/websocket"
)

func gunzipBytes(t *testing.T, compressed []byte) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("gzip.NewReader failed: %v", err)
	}
	defer gr.Close()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip ReadAll failed: %v", err)
	}
	return out
}

func TestGzipMiddlewareAndStaticImmutableCache(t *testing.T) {
	root := t.TempDir()
	v, err := vault.New(root, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	if _, err := v.WriteNote("inbox/Hello.md", "# Hello\n"+strings.Repeat("gzip compressible content ", 20)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "assets/sample.txt"), []byte(strings.Repeat("0123456789abcdef", 16)), 0o600); err != nil {
		t.Fatal(err)
	}

	static := fstest.MapFS{
		"index.html":                      {Data: []byte("<html><head></head><body>app</body></html>")},
		"sw.js":                           {Data: []byte("self.addEventListener('fetch',()=>{});")},
		"manifest.webmanifest":            {Data: []byte(`{"name":"ZenNotes","short_name":"ZenNotes"}`)},
		"favicon-32.png":                  {Data: []byte("\x89PNG\r\n\x1a\nfake-png-data")},
		"assets/index-ABC12345.js":        {Data: []byte("console.log(" + strings.Repeat("'zennotes',", 20) + "'ok');")},
		"assets/index-ABC12345.css":       {Data: []byte("body{" + strings.Repeat("color:#111;", 20) + "}")},
		"assets/logo-ABC12345.svg":        {Data: []byte("<svg>" + strings.Repeat("<rect/>", 20) + "</svg>")},
		"assets/worker-ABC12345.wasm":     {Data: []byte("\x00asm\x01\x00\x00\x00" + strings.Repeat("\x00", 64))},
		"assets/pic-ABC12345.png":         {Data: []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 64))},
		"excalidraw-assets/fonts/a.woff2": {Data: []byte("wOF2" + strings.Repeat("a", 64))},
		"pdf-resources/cmaps/test.bcmap":  {Data: []byte("\x00\xffbcmap" + strings.Repeat("\x00\x01", 16))},
	}

	w := watcher.Disabled(root)
	t.Cleanup(w.Close)
	s := New(v, w, static, config.Config{
		AuthToken:      "test-token",
		AllowedOrigins: []string{"https://app.example"},
		DisableWatcher: true,
	})
	t.Cleanup(s.Close)
	h := s.Router()

	doReq := func(method, target string, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		for k, val := range headers {
			req.Header.Set(k, val)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	// 1. JSON API compresses when Accept-Encoding: gzip, preserves Vary: Origin + Accept-Encoding.
	rr := doReq(http.MethodGet, "/api/notes", "", map[string]string{
		"Accept-Encoding": "deflate, gzip",
		"Origin":          "https://app.example",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/notes = %d", rr.Code)
	}
	if rr.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", rr.Header().Get("Content-Encoding"))
	}
	varyHeader := strings.Join(rr.Header().Values("Vary"), ", ")
	if !strings.Contains(varyHeader, "Origin") || !strings.Contains(varyHeader, "Accept-Encoding") {
		t.Fatalf("expected Vary to keep Origin and add Accept-Encoding, got %q", varyHeader)
	}
	var notes []vault.NoteMeta
	if err := json.Unmarshal(gunzipBytes(t, rr.Body.Bytes()), &notes); err != nil {
		t.Fatalf("gunzipped /api/notes invalid JSON: %v", err)
	}
	if len(notes) == 0 {
		t.Fatal("expected notes in gunzipped /api/notes")
	}

	// 2. Accept-Encoding: gzip;q=0 and omitted Accept-Encoding do not compress.
	for _, ae := range []string{"", "gzip;q=0", "br"} {
		hdr := map[string]string{}
		if ae != "" {
			hdr["Accept-Encoding"] = ae
		}
		plain := doReq(http.MethodGet, "/api/notes", "", hdr)
		if plain.Code != http.StatusOK || plain.Header().Get("Content-Encoding") != "" {
			t.Fatalf("Accept-Encoding=%q unexpectedly encoded: code=%d enc=%q", ae, plain.Code, plain.Header().Get("Content-Encoding"))
		}
	}

	// 3. Static cache-control and MIME-gated gzip.
	for _, tc := range []struct {
		path          string
		wantImmutable bool
		wantGzip      bool
	}{
		{"/assets/index-ABC12345.js", true, true},
		{"/assets/index-ABC12345.css", true, true},
		{"/assets/logo-ABC12345.svg", true, true},
		{"/assets/worker-ABC12345.wasm", true, true},
		{"/assets/pic-ABC12345.png", true, false},
		{"/index.html", false, true},
		{"/manifest.webmanifest", false, true},
		{"/sw.js", false, true},
		{"/favicon-32.png", false, false},
		{"/excalidraw-assets/fonts/a.woff2", false, false},
		{"/pdf-resources/cmaps/test.bcmap", false, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res := doReq(http.MethodGet, tc.path, "", map[string]string{"Accept-Encoding": "gzip"})
			if res.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", tc.path, res.Code)
			}
			cc := res.Header().Get("Cache-Control")
			if tc.wantImmutable {
				if cc != "public, max-age=31536000, immutable" {
					t.Fatalf("Cache-Control=%q, want immutable", cc)
				}
			} else if strings.Contains(cc, "immutable") {
				t.Fatalf("non-hashed static %s unexpectedly immutable: %q", tc.path, cc)
			}
			if tc.wantGzip {
				if res.Header().Get("Content-Encoding") != "gzip" {
					t.Fatalf("%s expected gzip, got %q (ct=%q)", tc.path, res.Header().Get("Content-Encoding"), res.Header().Get("Content-Type"))
				}
				wantRaw := static[strings.TrimPrefix(tc.path, "/")].Data
				if gotRaw := gunzipBytes(t, res.Body.Bytes()); !bytes.Equal(gotRaw, wantRaw) {
					t.Fatalf("%s gunzip mismatch", tc.path)
				}
			} else if res.Header().Get("Content-Encoding") != "" {
				t.Fatalf("%s should not be gzipped, got %q", tc.path, res.Header().Get("Content-Encoding"))
			}
		})
	}

	// 4. /assets/raw bypasses gzip even without Range, and handles Range 206 cleanly.
	rawRes := doReq(http.MethodGet, "/api/assets/raw?path=assets/sample.txt", "", map[string]string{"Accept-Encoding": "gzip"})
	if rawRes.Code != http.StatusOK || rawRes.Header().Get("Content-Encoding") != "" {
		t.Fatalf("/api/assets/raw compressed unexpectedly: code=%d enc=%q", rawRes.Code, rawRes.Header().Get("Content-Encoding"))
	}
	rangeRes := doReq(http.MethodGet, "/api/assets/raw?path=assets/sample.txt", "", map[string]string{
		"Accept-Encoding": "gzip",
		"Range":           "bytes=0-15",
	})
	if rangeRes.Code != http.StatusPartialContent || rangeRes.Header().Get("Content-Encoding") != "" || rangeRes.Header().Get("Content-Range") == "" {
		t.Fatalf("Range /api/assets/raw unexpected: code=%d enc=%q range=%q", rangeRes.Code, rangeRes.Header().Get("Content-Encoding"), rangeRes.Header().Get("Content-Range"))
	}
	if rangeRes.Body.String() != "0123456789abcdef" {
		t.Fatalf("Range body = %q", rangeRes.Body.String())
	}

	// 5. 204 No Content has no gzip framing.
	emptyRes := doReq(http.MethodPost, "/api/folders/create", `{"folder":"inbox","subpath":"FreshDir"}`, map[string]string{
		"Accept-Encoding": "gzip",
		"Content-Type":    "application/json",
	})
	if emptyRes.Code != http.StatusNoContent || emptyRes.Header().Get("Content-Encoding") != "" || emptyRes.Body.Len() != 0 {
		t.Fatalf("204 response corrupted: code=%d enc=%q len=%d", emptyRes.Code, emptyRes.Header().Get("Content-Encoding"), emptyRes.Body.Len())
	}
}

func TestGzipMiddlewareBypassesPreviewAndExtensionStreamsAndPreventsDoubleGzip(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	// 1. Multi-project host: /p/alpha/api/notes must only gzip once (no double gzip),
	// and /p/alpha/assets/* gets immutable Cache-Control + single gzip.
	makeProj := func(slug string) RegisteredProject {
		projRoot := t.TempDir()
		vaultDir := filepath.Join(projRoot, ".maxa")
		v, err := vault.New(vaultDir, vault.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(v.Close)
		if _, err := v.WriteNote("inbox/Note.md", "# "+slug+"\n"); err != nil {
			t.Fatal(err)
		}
		return RegisteredProject{ProjectID: slug, Slug: slug, Name: slug, ProjectRoot: projRoot, Enabled: true}
	}
	reg := ProjectRegistry{Schema: 1, Projects: []RegisteredProject{makeProj("alpha")}}
	regBytes, _ := json.Marshal(reg)
	regPath := filepath.Join(t.TempDir(), "projects.json")
	if err := os.WriteFile(regPath, regBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	static := fstest.MapFS{
		"index.html":               {Data: []byte("<html><head></head><body>shell</body></html>")},
		"sw.js":                    {Data: []byte("old-sw")},
		"assets/bundle-112233.js":  {Data: []byte("export const ok = true;")},
		"assets/picture-112233.png": {Data: []byte("\x89PNG\r\n\x1a\npng")},
	}
	hostSrv, err := NewMultiProject(static, config.Config{
		MultiProject:   true,
		ProjectsFile:   regPath,
		AuthToken:      "host-token",
		Bind:           "127.0.0.1:0",
		BasePath:       "/zn",
		DisableWatcher: true,
		MaxNoteBytes:   1024 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostSrv.Close)
	ts := httptest.NewServer(hostSrv.Router())
	t.Cleanup(ts.Close)

	// Disable automatic Transport decompression so we inspect raw wire Content-Encoding.
	rawClient := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
	}
	getRaw := func(path string, headers map[string]string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer host-token")
		for k, val := range headers {
			req.Header.Set(k, val)
		}
		res, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, body
	}

	notesRes, notesBody := getRaw("/zn/p/alpha/api/notes", map[string]string{"Accept-Encoding": "gzip"})
	if notesRes.StatusCode != http.StatusOK || notesRes.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("multi-project notes status=%d enc=%q", notesRes.StatusCode, notesRes.Header.Get("Content-Encoding"))
	}
	// Must decode in ONE gzip pass (double-gzip would fail JSON unmarshal after one gunzip).
	var parsedNotes []vault.NoteMeta
	if err := json.Unmarshal(gunzipBytes(t, notesBody), &parsedNotes); err != nil {
		t.Fatalf("multi-project notes not single-gzipped JSON: %v", err)
	}

	assetRes, assetBody := getRaw("/zn/p/alpha/assets/bundle-112233.js", map[string]string{"Accept-Encoding": "gzip"})
	if assetRes.StatusCode != http.StatusOK || assetRes.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" || assetRes.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("multi-project asset headers: status=%d cc=%q enc=%q", assetRes.StatusCode, assetRes.Header.Get("Cache-Control"), assetRes.Header.Get("Content-Encoding"))
	}
	if got := string(gunzipBytes(t, assetBody)); got != "export const ok = true;" {
		t.Fatalf("asset body = %q", got)
	}

	shellRes, _ := getRaw("/zn/p/alpha/", map[string]string{"Accept-Encoding": "gzip"})
	if shellRes.Header.Get("Cache-Control") != "no-store" || shellRes.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("multi-project shell cc=%q enc=%q", shellRes.Header.Get("Cache-Control"), shellRes.Header.Get("Content-Encoding"))
	}

	// /watch websocket works with Accept-Encoding: gzip.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wsHdr := http.Header{}
	wsHdr.Set("Authorization", "Bearer host-token")
	wsHdr.Set("Accept-Encoding", "gzip")
	ws, _, err := websocket.Dial(ctx, strings.Replace(ts.URL, "http:", "ws:", 1)+"/zn/p/alpha/api/watch", &websocket.DialOptions{HTTPHeader: wsHdr})
	if err != nil {
		t.Fatalf("websocket dial failed with Accept-Encoding: gzip: %v", err)
	}
	ws.CloseNow()

	// 2. Preview routes skip gzip (both full HTML and Range media).
	prevRoot := t.TempDir()
	pv, err := vault.New(prevRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pv.Close)
	for rel, data := range map[string][]byte{
		"r/zenbundle.json": []byte(`{"schema":"zennotes.bundle/v1","title":"Demo","entry":"index.html","items":[{"id":"a","asset":"a.wav","sha256":"` + strings.Repeat("0", 64) + `"}]}`),
		"r/index.html":     []byte("<html><body>preview</body></html>"),
		"r/a.wav":          bytes.Repeat([]byte("RIFF"), 64),
	} {
		abs := filepath.Join(prevRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pw := watcher.Disabled(prevRoot)
	t.Cleanup(pw.Close)
	ps := New(pv, pw, nil, config.Config{AuthToken: "prev-token", DisableWatcher: true})
	t.Cleanup(ps.Close)
	ph := ps.Router()
	issueReq := httptest.NewRequest(http.MethodPost, "/api/bundles/preview-url", strings.NewReader(`{"manifest":"r/zenbundle.json"}`))
	issueReq.Header.Set("Authorization", "Bearer prev-token")
	issueReq.Header.Set("Content-Type", "application/json")
	issueReq.Header.Set("X-Zen-Request", "1")
	issueRR := httptest.NewRecorder()
	ph.ServeHTTP(issueRR, issueReq)
	if issueRR.Code != http.StatusOK {
		t.Fatalf("issue preview failed: %d %s", issueRR.Code, issueRR.Body.String())
	}
	var issued struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(issueRR.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	prevReq := httptest.NewRequest(http.MethodGet, issued.URL, nil)
	prevReq.Header.Set("Accept-Encoding", "gzip")
	prevRR := httptest.NewRecorder()
	ph.ServeHTTP(prevRR, prevReq)
	if prevRR.Code != http.StatusOK || prevRR.Header().Get("Content-Encoding") != "" {
		t.Fatalf("preview response compressed unexpectedly: code=%d enc=%q", prevRR.Code, prevRR.Header().Get("Content-Encoding"))
	}

	// 3. Direct middleware tests: /ext/* bypass, SSE text/event-stream bypass,
	// pre-existing Content-Encoding bypass, 304 bypass, and Flush/Unwrap forwarding.
	srv := &Server{}
	streamingChunked := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/ext/demo/svc/finite", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"chunk":1,`))
		w.(http.Flusher).Flush()
		<-streamingChunked
		_, _ = w.Write([]byte(`"done":true}`))
	})
	mux.HandleFunc("/api/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: ok\n\n"))
		w.(http.Flusher).Flush()
	})
	mux.HandleFunc("/api/precompressed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		_, _ = w.Write([]byte("raw-brotli"))
	})
	mux.HandleFunc("/api/not-modified", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotModified)
	})
	mux.HandleFunc("/api/flush-unwrap", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"streamed":true}`))
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok || u.Unwrap() == nil {
			t.Error("expected Unwrap() to return inner ResponseWriter")
		}
		if _, ok := w.(http.Hijacker); !ok {
			t.Error("expected http.Hijacker implementation")
		}
		w.(http.Flusher).Flush()
	})

	mwTS := httptest.NewServer(srv.gzipMiddleware(mux))
	defer mwTS.Close()

	// Streaming JSON under /ext/* flushes immediately without waiting for EOF.
	extReq, _ := http.NewRequest(http.MethodGet, mwTS.URL+"/api/ext/demo/svc/finite", nil)
	extReq.Header.Set("Accept-Encoding", "gzip")
	extRes, err := rawClient.Do(extReq)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(extRes.Body)
	firstChunk, err := reader.ReadString(',')
	if err != nil || firstChunk != `{"chunk":1,` {
		extRes.Body.Close()
		t.Fatalf("expected immediate first chunk on /ext/*/svc/finite, got %q err=%v", firstChunk, err)
	}
	if extRes.Header.Get("Content-Encoding") != "" {
		extRes.Body.Close()
		t.Fatalf("/ext/* unexpectedly compressed: %q", extRes.Header.Get("Content-Encoding"))
	}
	close(streamingChunked)
	rest, _ := io.ReadAll(reader)
	extRes.Body.Close()
	if string(rest) != `"done":true}` {
		t.Fatalf("unexpected finite tail: %q", string(rest))
	}

	// SSE bypasses gzip.
	sseReq, _ := http.NewRequest(http.MethodGet, mwTS.URL+"/api/sse", nil)
	sseReq.Header.Set("Accept-Encoding", "gzip")
	sseRes, err := rawClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	sseBody, _ := io.ReadAll(sseRes.Body)
	sseRes.Body.Close()
	if sseRes.Header.Get("Content-Encoding") != "" || string(sseBody) != "data: ok\n\n" {
		t.Fatalf("SSE compressed or corrupted: enc=%q body=%q", sseRes.Header.Get("Content-Encoding"), string(sseBody))
	}

	// Pre-compressed Content-Encoding bypasses gzip.
	preReq, _ := http.NewRequest(http.MethodGet, mwTS.URL+"/api/precompressed", nil)
	preReq.Header.Set("Accept-Encoding", "gzip")
	preRes, err := rawClient.Do(preReq)
	if err != nil {
		t.Fatal(err)
	}
	preBody, _ := io.ReadAll(preRes.Body)
	preRes.Body.Close()
	if preRes.Header.Get("Content-Encoding") != "br" || string(preBody) != "raw-brotli" {
		t.Fatalf("precompressed response altered: enc=%q body=%q", preRes.Header.Get("Content-Encoding"), string(preBody))
	}

	// 304 Not Modified bypasses gzip.
	nmReq, _ := http.NewRequest(http.MethodGet, mwTS.URL+"/api/not-modified", nil)
	nmReq.Header.Set("Accept-Encoding", "gzip")
	nmRes, err := rawClient.Do(nmReq)
	if err != nil {
		t.Fatal(err)
	}
	nmBody, _ := io.ReadAll(nmRes.Body)
	nmRes.Body.Close()
	if nmRes.StatusCode != http.StatusNotModified || nmRes.Header.Get("Content-Encoding") != "" || len(nmBody) != 0 {
		t.Fatalf("304 response altered: code=%d enc=%q len=%d", nmRes.StatusCode, nmRes.Header.Get("Content-Encoding"), len(nmBody))
	}

	// Flush + Unwrap + Hijack forwarding works on compressed response.
	flReq, _ := http.NewRequest(http.MethodGet, mwTS.URL+"/api/flush-unwrap", nil)
	flReq.Header.Set("Accept-Encoding", "gzip")
	flRes, err := rawClient.Do(flReq)
	if err != nil {
		t.Fatal(err)
	}
	flBody, _ := io.ReadAll(flRes.Body)
	flRes.Body.Close()
	if flRes.Header.Get("Content-Encoding") != "gzip" || string(gunzipBytes(t, flBody)) != `{"streamed":true}` {
		t.Fatalf("flush-unwrap failed: enc=%q", flRes.Header.Get("Content-Encoding"))
	}

	// Verify Hijack delegates through gzipResponseWriter directly.
	var hijacked bool
	hw := &hijackTestWriter{ResponseWriter: httptest.NewRecorder(), onHijack: func() { hijacked = true }}
	gw := &gzipResponseWriter{ResponseWriter: hw}
	_, _, _ = gw.Hijack()
	if !hijacked || !gw.hijacked {
		t.Fatal("Hijack did not delegate to underlying ResponseWriter")
	}
	gw.close()
}

type hijackTestWriter struct {
	http.ResponseWriter
	onHijack func()
}

func (h *hijackTestWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.onHijack()
	return nil, nil, nil
}
