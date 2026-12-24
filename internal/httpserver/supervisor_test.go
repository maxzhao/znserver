package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/coder/websocket"
)

func writeSupervisorInstance(t *testing.T, runtimeDir string, port int, token string, mode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(runtimeDir, "maxa-supervisor")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"pid":           os.Getpid(),
		"started_at":    "2026-12-19T00:00:00Z",
		"port":          port,
		"token":         token,
		"generation":    1,
		"invocation_id": "test-inv",
	})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "instance.json")
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, payload, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, target); err != nil {
		t.Fatal(err)
	}
	return target
}

func newMockSupervisorMux(releaseSSE <-chan struct{}, sseReady chan<- struct{}) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":        "ok",
			"token":         r.Header.Get("X-Maxa-Supervisor-Token"),
			"authorization": r.Header.Get("Authorization"),
			"cookie":        r.Header.Get("Cookie"),
			"project_slug":  r.Header.Get("X-Maxa-Project-Slug"),
			"project_root":  r.Header.Get("X-Maxa-Project-Root"),
			"custom_maxa":   r.Header.Get("X-Maxa-Custom"),
			"lower_maxa":    r.Header.Get("X-Maxa-Lower"),
			"all_maxa_keys": collectMaxaHeaders(r.Header),
			"path":          r.URL.Path,
			"escaped_path":  r.URL.EscapedPath(),
			"raw_query":     r.URL.RawQuery,
			"method":        r.Method,
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		writeJSON(w, http.StatusOK, map[string]any{
			"method":        r.Method,
			"path":          r.URL.Path,
			"escaped_path":  r.URL.EscapedPath(),
			"raw_query":     r.URL.RawQuery,
			"body":          string(rawBody),
			"content_type":  r.Header.Get("Content-Type"),
			"authorization": r.Header.Get("Authorization"),
			"cookie":        r.Header.Get("Cookie"),
			"token":         r.Header.Get("X-Maxa-Supervisor-Token"),
			"project_slug":  r.Header.Get("X-Maxa-Project-Slug"),
			"project_root":  r.Header.Get("X-Maxa-Project-Root"),
			"all_maxa":      collectMaxaHeaders(r.Header),
		})
	})
	mux.HandleFunc("/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		if sseReady != nil {
			select {
			case sseReady <- struct{}{}:
			default:
			}
		}
		if releaseSSE == nil {
			<-r.Context().Done()
			return
		}
		select {
		case <-releaseSSE:
			fmt.Fprint(w, "data: second\n\n")
			w.(http.Flusher).Flush()
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/v1/terminal", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		meta, _ := json.Marshal(map[string]any{
			"token":         r.Header.Get("X-Maxa-Supervisor-Token"),
			"authorization": r.Header.Get("Authorization"),
			"cookie":        r.Header.Get("Cookie"),
			"project_slug":  r.Header.Get("X-Maxa-Project-Slug"),
			"project_root":  r.Header.Get("X-Maxa-Project-Root"),
			"all_maxa":      collectMaxaHeaders(r.Header),
			"ticket":        r.URL.Query().Get("ticket"),
		})
		if err := conn.Write(r.Context(), websocket.MessageText, meta); err != nil {
			return
		}
		for {
			kind, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), kind, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	})
	return mux
}

func collectMaxaHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, vals := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-maxa-") {
			out[k] = strings.Join(vals, ",")
		}
	}
	return out
}

func serverPort(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestParseSupervisorURLValidation(t *testing.T) {
	valid := []struct {
		raw      string
		wantHost string
		wantSock string
	}{
		{"http://127.0.0.1:8787", "127.0.0.1:8787", ""},
		{"http://127.0.0.1:8787/", "127.0.0.1:8787", ""},
		{"unix:///tmp/maxa-supervisor.sock", "127.0.0.1", "/tmp/maxa-supervisor.sock"},
		{"unix:/run/user/1000/maxa-supervisor/s.sock", "127.0.0.1", "/run/user/1000/maxa-supervisor/s.sock"},
	}
	for _, tc := range valid {
		u, sock, err := parseSupervisorURL(tc.raw)
		if err != nil {
			t.Errorf("parseSupervisorURL(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if u.Scheme != "http" || u.Host != tc.wantHost || sock != tc.wantSock {
			t.Errorf("parseSupervisorURL(%q) = (%s, %q), want (http://%s, %q)", tc.raw, u, sock, tc.wantHost, tc.wantSock)
		}
	}

	invalid := []string{
		"",
		"http://localhost:8787",
		"http://[::1]:8787",
		"http://0.0.0.0:8787",
		"http://127.0.0.2:8787",
		"http://example.com:8787",
		"https://127.0.0.1:8787",
		"http://127.0.0.1",
		"http://127.0.0.1:0",
		"http://127.0.0.1:65536",
		"http://127.0.0.1:08080",
		"http://127.0.0.1:8787/api",
		"http://user:pass@127.0.0.1:8787",
		"http://127.0.0.1:8787?foo=1",
		"http://127.0.0.1:8787#frag",
		"unix:relative.sock",
		"unix://localhost/tmp/s.sock",
		"unix:///",
		"unix:///tmp/../etc/s.sock",
		"unix:///tmp/s.sock?foo=1",
		"ftp://127.0.0.1:8787",
	}
	for _, raw := range invalid {
		if _, _, err := parseSupervisorURL(raw); err == nil {
			t.Errorf("parseSupervisorURL(%q) accepted invalid URL", raw)
		}
	}
}

func TestSupervisorProxySingleProjectAuthHeadersPathAndCapabilities(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	upstream := httptest.NewServer(newMockSupervisorMux(nil, nil))
	defer upstream.Close()
	port := serverPort(t, upstream.URL)

	root := t.TempDir()
	v, err := vault.New(root, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	cfg := config.Config{
		VaultPath: root,
		Bind:      "127.0.0.1:0",
		BasePath:  "/zn",
		AuthToken: "client-token",
	}
	s := New(v, nil, nil, cfg)
	ts := httptest.NewServer(s.Router())
	defer func() { s.Close(); ts.Close() }()

	// Initially unconfigured: supportsSupervisor=false, proxy returns 503.
	getCaps := func(path string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer client-token")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, res.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if got := getCaps("/zn/api/capabilities")["supportsSupervisor"]; got != false {
		t.Fatalf("unconfigured supportsSupervisor = %#v, want false", got)
	}
	if got := getCaps("/zn/capabilities")["supportsSupervisor"]; got != false {
		t.Fatalf("legacy unconfigured supportsSupervisor = %#v, want false", got)
	}

	for _, path := range []string{"/zn/api/maxa/supervisor/v1/healthz", "/zn/maxa/supervisor/v1/healthz", "/zn/api/maxa/supervisor"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", path, res.StatusCode)
		}

		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer wrong-token")
		res, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong token GET %s = %d, want 401", path, res.StatusCode)
		}

		req, _ = http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer client-token")
		res, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]string
		_ = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if res.StatusCode != http.StatusServiceUnavailable || body["error"] != "supervisor service unavailable" {
			t.Fatalf("unconfigured GET %s = %d %#v, want 503", path, res.StatusCode, body)
		}
	}

	// Discover via 0600 instance.json.
	writeSupervisorInstance(t, runtimeDir, port, "inst-secret", 0o600)
	if got := getCaps("/zn/api/capabilities")["supportsSupervisor"]; got != true {
		t.Fatalf("discovered supportsSupervisor = %#v, want true", got)
	}
	if got := getCaps("/zn/capabilities")["supportsSupervisor"]; got != true {
		t.Fatalf("legacy discovered supportsSupervisor = %#v, want true", got)
	}

	// Login via session cookie and verify header stripping + injection on both /api and legacy root routes.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/zn/api/session/login", strings.NewReader(`{"token":"client-token"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRes, err := client.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginRes.Body.Close()
	if loginRes.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d", loginRes.StatusCode)
	}

	for _, prefix := range []string{"/zn/api/maxa/supervisor", "/zn/maxa/supervisor"} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+prefix+"/v1/healthz?a=1&a=2", strings.NewReader("{}"))
		req.Header.Set("X-Maxa-Supervisor-Token", "spoofed-token")
		req.Header.Set("X-Maxa-Project-Slug", "spoofed-slug")
		req.Header.Set("X-Maxa-Project-Root", "/spoofed")
		req.Header.Set("X-Maxa-Custom", "drop-me")
		req.Header.Set("x-maxa-lower", "drop-me-too")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
			res.Body.Close()
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%#v", prefix, res.StatusCode, body)
		}
		if body["token"] != "inst-secret" || body["authorization"] != "" || body["cookie"] != "" || body["project_slug"] != "" || body["project_root"] != "" || body["custom_maxa"] != "" || body["lower_maxa"] != "" || body["raw_query"] != "a=1&a=2" || body["method"] != "POST" {
			t.Fatalf("%s unexpected forwarded payload: %#v", prefix, body)
		}
		keys := body["all_maxa_keys"].(map[string]any)
		if len(keys) != 1 || keys["X-Maxa-Supervisor-Token"] != "inst-secret" {
			t.Fatalf("%s unexpected X-Maxa-* headers: %#v", prefix, keys)
		}
	}

	// Exact root path without trailing slash maps to "/".
	exactReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/zn/api/maxa/supervisor?x=1", nil)
	exactReq.Header.Set("Authorization", "Bearer client-token")
	exactRes, err := http.DefaultClient.Do(exactReq)
	if err != nil {
		t.Fatal(err)
	}
	var exactBody map[string]any
	_ = json.NewDecoder(exactRes.Body).Decode(&exactBody)
	exactRes.Body.Close()
	if exactRes.StatusCode != http.StatusOK || exactBody["path"] != "/" || exactBody["raw_query"] != "x=1" {
		t.Fatalf("exact path = %d %#v", exactRes.StatusCode, exactBody)
	}

	// Path traversal rejected.
	for _, bad := range []string{"/zn/api/maxa/supervisor/v1/..%2Fsecret", "/zn/api/maxa/supervisor/v1/%2e%2e/secret"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+bad, nil)
		req.Header.Set("Authorization", "Bearer client-token")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("traversal %s = %d, want 404", bad, res.StatusCode)
		}
	}

	// Single-decoded %2520 (not double-unescaped to a space).
	encReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/zn/api/maxa/supervisor/v1/a%2520b", nil)
	encReq.Header.Set("Authorization", "Bearer client-token")
	encRes, err := http.DefaultClient.Do(encReq)
	if err != nil {
		t.Fatal(err)
	}
	var encBody map[string]any
	_ = json.NewDecoder(encRes.Body).Decode(&encBody)
	encRes.Body.Close()
	if encRes.StatusCode != http.StatusOK || encBody["path"] != "/v1/a%20b" {
		t.Fatalf("encoded path = %d %#v, want /v1/a%%20b", encRes.StatusCode, encBody)
	}

	// Explicit env token overrides instance token.
	s.mu.Lock()
	s.Config.SupervisorToken = "env-override-token"
	s.mu.Unlock()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/zn/api/maxa/supervisor/v1/healthz", nil)
	req.Header.Set("Authorization", "Bearer client-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.NewDecoder(res.Body).Decode(&body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || body["token"] != "env-override-token" {
		t.Fatalf("env token override = %d %#v", res.StatusCode, body)
	}

	// Explicit invalid ZENNOTES_SUPERVISOR_URL fails closed even when instance.json is valid.
	s.mu.Lock()
	s.Config.SupervisorURL = "http://evil.example:8787"
	s.mu.Unlock()
	if got := getCaps("/zn/api/capabilities")["supportsSupervisor"]; got != false {
		t.Fatalf("invalid URL supportsSupervisor = %#v, want false", got)
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/zn/api/maxa/supervisor/v1/healthz", nil)
	req.Header.Set("Authorization", "Bearer client-token")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("invalid URL status = %d, want 503", res.StatusCode)
	}
}

func TestSupervisorInstanceDiscoverySecurityAndRotation(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	up1 := httptest.NewServer(newMockSupervisorMux(nil, nil))
	defer up1.Close()
	up2 := httptest.NewServer(newMockSupervisorMux(nil, nil))
	defer up2.Close()

	root := t.TempDir()
	v, err := vault.New(root, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	s := New(v, nil, nil, config.Config{VaultPath: root, Bind: "127.0.0.1:0", AuthToken: "tok"})
	ts := httptest.NewServer(s.Router())
	defer func() { s.Close(); ts.Close() }()

	call := func() (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/maxa/supervisor/v1/healthz", nil)
		req.Header.Set("Authorization", "Bearer tok")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(res.Body).Decode(&body)
		return res.StatusCode, body
	}

	// Atomic rotation from up1 -> up2.
	writeSupervisorInstance(t, runtimeDir, serverPort(t, up1.URL), "tok-1", 0o600)
	if code, body := call(); code != 200 || body["token"] != "tok-1" {
		t.Fatalf("up1 = %d %#v", code, body)
	}
	writeSupervisorInstance(t, runtimeDir, serverPort(t, up2.URL), "tok-2", 0o600)
	if code, body := call(); code != 200 || body["token"] != "tok-2" {
		t.Fatalf("up2 = %d %#v", code, body)
	}

	// Insecure mode rejected on Unix.
	if runtime.GOOS != "windows" {
		instPath := writeSupervisorInstance(t, runtimeDir, serverPort(t, up2.URL), "tok-2", 0o644)
		if code, body := call(); code != http.StatusServiceUnavailable || body["error"] != "supervisor service unavailable" {
			t.Fatalf("0644 instance.json = %d %#v, want 503", code, body)
		}
		_ = os.Remove(instPath)
	}

	// Symlinked instance.json rejected.
	realFile := filepath.Join(t.TempDir(), "real.json")
	if err := os.WriteFile(realFile, []byte(`{"port":`+strconv.Itoa(serverPort(t, up2.URL))+`,"token":"tok-2"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(runtimeDir, "maxa-supervisor")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, filepath.Join(dir, "instance.json")); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(); code != http.StatusServiceUnavailable {
		t.Fatalf("symlinked instance.json = %d, want 503", code)
	}

	// Missing token with no env override rejected when using instance.json discovery.
	_ = os.Remove(filepath.Join(dir, "instance.json"))
	writeSupervisorInstance(t, runtimeDir, serverPort(t, up2.URL), "", 0o600)
	if s.supportsSupervisor() {
		t.Fatal("supportsSupervisor should be false when instance.json token is empty and no env token is set")
	}
	if code, _ := call(); code != http.StatusServiceUnavailable {
		t.Fatalf("empty token instance.json = %d, want 503", code)
	}

	// Explicit URL without token still forwards (e.g. /v1/healthz exempt), pulling token from instance.json if present.
	writeSupervisorInstance(t, runtimeDir, serverPort(t, up1.URL), "discovered-token", 0o600)
	s.mu.Lock()
	s.Config.SupervisorURL = up2.URL
	s.mu.Unlock()
	if code, body := call(); code != 200 || body["token"] != "discovered-token" {
		t.Fatalf("explicit URL + discovered token = %d %#v", code, body)
	}
	_ = os.Remove(filepath.Join(dir, "instance.json"))
	if code, body := call(); code != 200 || body["token"] != "" {
		t.Fatalf("explicit URL without token/instance = %d %#v", code, body)
	}
}

func TestSupervisorProxySSEWebSocketUnixAndIndependence(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	releaseSSE := make(chan struct{})
	sseReady := make(chan struct{}, 1)
	upstream := httptest.NewServer(newMockSupervisorMux(releaseSSE, sseReady))
	defer upstream.Close()

	// Also start a real Unix domain socket upstream.
	sockPath := filepath.Join(t.TempDir(), "supervisor.sock")
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unixLn.Close()
	unixSrv := &http.Server{Handler: newMockSupervisorMux(nil, nil)}
	go func() { _ = unixSrv.Serve(unixLn) }()
	defer unixSrv.Close()

	root := t.TempDir()
	v, err := vault.New(root, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	s := New(v, nil, nil, config.Config{
		VaultPath:       root,
		Bind:            "127.0.0.1:0",
		AuthToken:       "client-tok",
		SupervisorURL:   upstream.URL,
		SupervisorToken: "sup-tok",
	})
	s.extensions.idleWait = 40 * time.Millisecond
	ts := httptest.NewServer(s.Router())
	defer func() { s.Close(); ts.Close() }()

	// SSE flushes immediately even with Accept-Encoding: gzip.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/maxa/supervisor/v1/events/stream", nil)
	sseReq.Header.Set("Authorization", "Bearer client-tok")
	sseReq.Header.Set("Accept-Encoding", "gzip")
	sseRes, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseRes.Body.Close()
	if sseRes.StatusCode != http.StatusOK || sseRes.Header.Get("Content-Encoding") != "" {
		t.Fatalf("SSE response status=%d encoding=%q", sseRes.StatusCode, sseRes.Header.Get("Content-Encoding"))
	}
	reader := bufio.NewReader(sseRes.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil || firstLine != "data: first\n" {
		t.Fatalf("SSE first line = %q err=%v", firstLine, err)
	}

	// Open TCP WebSocket (verifies 101 Switching Protocols + header stripping/injection + echo).
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/maxa/supervisor/v1/terminal?ticket=t1"
	wsHeader := http.Header{
		"Authorization":           []string{"Bearer client-tok"},
		"Cookie":                  []string{"session=secret"},
		"X-Maxa-Supervisor-Token": []string{"evil"},
		"X-Maxa-Project-Slug":     []string{"evil"},
	}
	wsConn, wsResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: wsHeader})
	if err != nil {
		t.Fatalf("TCP websocket dial failed: %v", err)
	}
	defer wsConn.CloseNow()
	if wsResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("WS status = %d, want 101", wsResp.StatusCode)
	}
	_, metaRaw, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta["token"] != "sup-tok" || meta["authorization"] != "" || meta["cookie"] != "" || meta["project_slug"] != "" || meta["ticket"] != "t1" {
		t.Fatalf("unexpected WS upstream meta: %#v", meta)
	}

	// Independence from extensionSupervisor: closing extensions and exceeding idleWait must leave SSE & WS alive.
	s.extensions.close()
	time.Sleep(120 * time.Millisecond)
	close(releaseSSE)
	// Read blank separator line then second event.
	sep, err := reader.ReadString('\n')
	if err != nil || sep != "\n" {
		t.Fatalf("SSE separator = %q err=%v", sep, err)
	}
	secondLine, err := reader.ReadString('\n')
	if err != nil || secondLine != "data: second\n" {
		t.Fatalf("SSE second line = %q err=%v", secondLine, err)
	}
	if err := wsConn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatalf("WS write after extensions close: %v", err)
	}
	_, echo, err := wsConn.Read(ctx)
	if err != nil || string(echo) != "echo:ping" {
		t.Fatalf("WS echo = %q err=%v", echo, err)
	}
	wsConn.Close(websocket.StatusNormalClosure, "")

	// Switch to Unix domain socket upstream and verify HTTP + WebSocket 101.
	s.mu.Lock()
	s.Config.SupervisorURL = "unix://" + sockPath
	s.mu.Unlock()
	unixReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/maxa/supervisor/v1/healthz", nil)
	unixReq.Header.Set("Authorization", "Bearer client-tok")
	unixRes, err := http.DefaultClient.Do(unixReq)
	if err != nil {
		t.Fatal(err)
	}
	var unixBody map[string]any
	_ = json.NewDecoder(unixRes.Body).Decode(&unixBody)
	unixRes.Body.Close()
	if unixRes.StatusCode != http.StatusOK || unixBody["token"] != "sup-tok" {
		t.Fatalf("unix HTTP = %d %#v", unixRes.StatusCode, unixBody)
	}
	unixWS, unixResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: wsHeader})
	if err != nil {
		t.Fatalf("unix WS dial failed: %v", err)
	}
	defer unixWS.CloseNow()
	if unixResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("unix WS status = %d, want 101", unixResp.StatusCode)
	}
	_, _, err = unixWS.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := unixWS.Write(ctx, websocket.MessageText, []byte("unix")); err != nil {
		t.Fatal(err)
	}
	_, unixEcho, err := unixWS.Read(ctx)
	if err != nil || string(unixEcho) != "echo:unix" {
		t.Fatalf("unix WS echo = %q err=%v", unixEcho, err)
	}
	unixWS.Close(websocket.StatusNormalClosure, "")

	// Upstream offline -> 503 JSON without spawning any child process.
	upstream.Close()
	s.mu.Lock()
	s.Config.SupervisorURL = upstream.URL
	s.mu.Unlock()
	offReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/maxa/supervisor/v1/healthz", nil)
	offReq.Header.Set("Authorization", "Bearer client-tok")
	offRes, err := http.DefaultClient.Do(offReq)
	if err != nil {
		t.Fatal(err)
	}
	var offBody map[string]string
	_ = json.NewDecoder(offRes.Body).Decode(&offBody)
	offRes.Body.Close()
	if offRes.StatusCode != http.StatusServiceUnavailable || offBody["error"] != "supervisor service unavailable" {
		t.Fatalf("offline status=%d body=%#v", offRes.StatusCode, offBody)
	}
	s.extensions.mu.Lock()
	slotCount := len(s.extensions.slots)
	s.extensions.mu.Unlock()
	if slotCount != 0 {
		t.Fatalf("supervisor proxy touched extensionSupervisor slots: %d", slotCount)
	}
}

func TestSupervisorProxyMultiProjectFleetProjectHeadersAndClose(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	upstream := httptest.NewServer(newMockSupervisorMux(nil, nil))
	defer upstream.Close()
	writeSupervisorInstance(t, runtimeDir, serverPort(t, upstream.URL), "fleet-token", 0o600)

	makeProject := func(name string) RegisteredProject {
		root := t.TempDir()
		physical, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		v, err := vault.New(filepath.Join(physical, ".maxa"), vault.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(v.Close)
		return RegisteredProject{ProjectID: name, Slug: name, Name: name, ProjectRoot: physical, Enabled: true}
	}
	alpha := makeProject("alpha")
	beta := makeProject("beta")
	reg := &ProjectRegistry{Schema: 1, Projects: []RegisteredProject{alpha, beta}}
	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, reg)

	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>ok</body></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject: true,
		ProjectsFile: regPath,
		AuthToken:    "host-token",
		Bind:         "127.0.0.1:0",
		BasePath:     "/zn",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Router())
	defer ts.Close()

	// Auth enforced on both global Fleet and /p/<slug>/api/maxa/supervisor/*.
	for _, path := range []string{"/zn/api/maxa/supervisor/v1/healthz", "/zn/p/alpha/api/maxa/supervisor/v1/healthz"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", path, res.StatusCode)
		}
	}

	// Capabilities on global and project endpoints report supportsSupervisor=true.
	for _, path := range []string{"/zn/api/capabilities", "/zn/p/alpha/api/capabilities"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer host-token")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var caps map[string]any
		_ = json.NewDecoder(res.Body).Decode(&caps)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || caps["supportsSupervisor"] != true {
			t.Fatalf("%s = %d %#v", path, res.StatusCode, caps)
		}
	}

	// Global Fleet route strips client X-Maxa-* headers and injects NO project headers.
	globalReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/zn/api/maxa/supervisor/v1/healthz", nil)
	globalReq.Header.Set("Authorization", "Bearer host-token")
	globalReq.Header.Set("Cookie", "secret=1")
	globalReq.Header.Set("X-Maxa-Supervisor-Token", "spoof")
	globalReq.Header.Set("X-Maxa-Project-Slug", "spoof-alpha")
	globalReq.Header.Set("X-Maxa-Project-Root", "/spoof")
	globalRes, err := http.DefaultClient.Do(globalReq)
	if err != nil {
		t.Fatal(err)
	}
	var globalBody map[string]any
	_ = json.NewDecoder(globalRes.Body).Decode(&globalBody)
	globalRes.Body.Close()
	if globalRes.StatusCode != http.StatusOK || globalBody["token"] != "fleet-token" || globalBody["project_slug"] != "" || globalBody["project_root"] != "" || globalBody["authorization"] != "" || globalBody["cookie"] != "" {
		t.Fatalf("global Fleet body = %d %#v", globalRes.StatusCode, globalBody)
	}

	// Project routes inject verified slug and canonical project root, overwriting client spoofs.
	for _, p := range []RegisteredProject{alpha, beta} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/zn/p/"+p.Slug+"/api/maxa/supervisor/v1/healthz", nil)
		req.Header.Set("Authorization", "Bearer host-token")
		req.Header.Set("X-Maxa-Supervisor-Token", "spoof")
		req.Header.Set("X-Maxa-Project-Slug", "wrong-slug")
		req.Header.Set("X-Maxa-Project-Root", "/wrong/root")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		_ = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || body["token"] != "fleet-token" || body["project_slug"] != p.Slug || body["project_root"] != p.ProjectRoot || body["authorization"] != "" {
			t.Fatalf("project %s body = %d %#v", p.Slug, res.StatusCode, body)
		}
		// %2520 must not be double-unescaped on project routes.
		encReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/zn/p/"+p.Slug+"/api/maxa/supervisor/v1/a%2520b", nil)
		encReq.Header.Set("Authorization", "Bearer host-token")
		encRes, err := http.DefaultClient.Do(encReq)
		if err != nil {
			t.Fatal(err)
		}
		var encBody map[string]any
		_ = json.NewDecoder(encRes.Body).Decode(&encBody)
		encRes.Body.Close()
		if encRes.StatusCode != http.StatusOK || encBody["path"] != "/v1/a%20b" {
			t.Fatalf("project %s encoded path = %d %#v", p.Slug, encRes.StatusCode, encBody)
		}
	}

	// Open both an SSE stream and a WebSocket on /p/alpha/... and verify
	// project headers on WS upgrade plus prompt s.Close() without killing upstream.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/zn/p/alpha/api/maxa/supervisor/v1/events/stream", nil)
	sseReq.Header.Set("Authorization", "Bearer host-token")
	sseRes, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseRes.Body.Close()
	line, err := bufio.NewReader(sseRes.Body).ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("project SSE first line = %q err=%v", line, err)
	}

	projWSURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/zn/p/alpha/api/maxa/supervisor/v1/terminal?ticket=proj-1"
	projWS, projResp, err := websocket.Dial(ctx, projWSURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization":           []string{"Bearer host-token"},
			"X-Maxa-Supervisor-Token": []string{"spoof"},
			"X-Maxa-Project-Slug":     []string{"wrong-slug"},
			"X-Maxa-Project-Root":     []string{"/wrong"},
		},
	})
	if err != nil {
		t.Fatalf("project WS dial failed: %v", err)
	}
	defer projWS.CloseNow()
	if projResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("project WS status = %d, want 101", projResp.StatusCode)
	}
	_, projMetaRaw, err := projWS.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var projMeta map[string]any
	if err := json.Unmarshal(projMetaRaw, &projMeta); err != nil {
		t.Fatal(err)
	}
	if projMeta["token"] != "fleet-token" || projMeta["project_slug"] != alpha.Slug || projMeta["project_root"] != alpha.ProjectRoot || projMeta["authorization"] != "" || projMeta["ticket"] != "proj-1" {
		t.Fatalf("unexpected project WS meta: %#v", projMeta)
	}

	done := make(chan struct{})
	go func() {
		s.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Close() hung on open project supervisor SSE/WS stream")
	}

	// Upstream supervisor must still be alive and healthy after Server.Close().
	upRes, err := http.Get(upstream.URL + "/v1/healthz")
	if err != nil {
		t.Fatalf("upstream supervisor died after Server.Close(): %v", err)
	}
	upRes.Body.Close()
	if upRes.StatusCode != http.StatusOK {
		t.Fatalf("upstream status after Server.Close() = %d", upRes.StatusCode)
	}
}

func TestSupervisorProxyV2RoutesMethodsEncodingAndQuery(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	upstream := httptest.NewServer(newMockSupervisorMux(nil, nil))
	defer upstream.Close()
	writeSupervisorInstance(t, runtimeDir, serverPort(t, upstream.URL), "v2-token", 0o600)

	makeProject := func(name string) RegisteredProject {
		root := t.TempDir()
		physical, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		v, err := vault.New(filepath.Join(physical, ".maxa"), vault.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(v.Close)
		return RegisteredProject{ProjectID: name, Slug: name, Name: name, ProjectRoot: physical, Enabled: true}
	}
	alpha := makeProject("alpha")
	reg := &ProjectRegistry{Schema: 1, Projects: []RegisteredProject{alpha}}
	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, reg)

	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>ok</body></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject:   true,
		ProjectsFile:   regPath,
		AuthToken:      "host-token",
		Bind:           "192.0.2.10:7878",
		AllowedOrigins: []string{"https://console.example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := httptest.NewServer(s.Router())
	defer ts.Close()

	// CORS preflight allows DELETE (and PUT/POST/GET/PATCH) for ui-v2 routes.
	for _, path := range []string{
		"/api/maxa/supervisor/v1/cron/job-1",
		"/p/alpha/api/maxa/supervisor/v1/channels/telegram/topics/42",
	} {
		preReq, _ := http.NewRequest(http.MethodOptions, ts.URL+path, nil)
		preReq.Header.Set("Origin", "https://console.example.com")
		preReq.Header.Set("Access-Control-Request-Method", http.MethodDelete)
		preRes, err := http.DefaultClient.Do(preReq)
		if err != nil {
			t.Fatalf("preflight %s: %v", path, err)
		}
		preRes.Body.Close()
		if preRes.StatusCode != http.StatusNoContent {
			t.Fatalf("preflight %s status = %d, want 204", path, preRes.StatusCode)
		}
		allowMethods := preRes.Header.Get("Access-Control-Allow-Methods")
		if !strings.Contains(allowMethods, http.MethodDelete) {
			t.Fatalf("preflight %s Allow-Methods = %q, missing DELETE", path, allowMethods)
		}
	}

	// Unauthenticated mutating ui-v2 requests are rejected on both scopes.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/api/maxa/supervisor/v1/cron/job-1"},
		{http.MethodDelete, "/api/maxa/supervisor/v1/cron/job-1"},
		{http.MethodPut, "/p/alpha/api/maxa/supervisor/v1/cron/job-1"},
		{http.MethodDelete, "/p/alpha/api/maxa/supervisor/v1/channels/telegram/topics/42"},
	} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("unauth %s %s: %v", tc.method, tc.path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401", tc.method, tc.path, res.StatusCode)
		}
	}

	// Traversal attempts must be rejected on project routes too.
	for _, bad := range []string{
		"/p/alpha/api/maxa/supervisor/v1/..%2Fsecret",
		"/p/alpha/api/maxa/supervisor/v1/%2e%2e/secret",
	} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+bad, nil)
		req.Header.Set("Authorization", "Bearer host-token")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("traversal %s: %v", bad, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("project traversal %s = %d, want 404", bad, res.StatusCode)
		}
	}

	// Exercise GET, POST, PUT, DELETE, encoded path segments, and query strings on both scopes.
	cases := []struct {
		name     string
		method   string
		reqPath  string
		wantPath string
		rawQuery string
		body     string
	}{
		{
			name:     "get encoded tg thread messages",
			method:   http.MethodGet,
			reqPath:  "/v1/chat/threads/tg%3Aprivate%3Ainbox/messages",
			wantPath: "/v1/chat/threads/tg:private:inbox/messages",
			rawQuery: "limit=50&cursor=a%3Ab",
		},
		{
			name:     "post encoded web thread message",
			method:   http.MethodPost,
			reqPath:  "/v1/chat/threads/web%3Aproj%3A1/messages",
			wantPath: "/v1/chat/threads/web:proj:1/messages",
			rawQuery: "project_id=alpha",
			body:     `{"text":"hello","role_id":"backend-engineer"}`,
		},
		{
			name:     "get literal colon thread messages",
			method:   http.MethodGet,
			reqPath:  "/v1/chat/threads/web:proj:1/messages",
			wantPath: "/v1/chat/threads/web:proj:1/messages",
			rawQuery: "limit=20",
		},
		{
			name:     "get runs filters",
			method:   http.MethodGet,
			reqPath:  "/v1/runs",
			wantPath: "/v1/runs",
			rawQuery: "project_id=alpha&checkout=wt%2Ffeat&source_kind=chat&status=queued&status=running&cron_job_id=job-1&limit=50",
		},
		{
			name:     "put cron job",
			method:   http.MethodPut,
			reqPath:  "/v1/cron/job%3Aalpha%3A1",
			wantPath: "/v1/cron/job:alpha:1",
			rawQuery: "dry_run=1",
			body:     `{"schedule":"0 9 * * 1-5","timezone":"Asia/Shanghai","enabled":true}`,
		},
		{
			name:     "delete cron job",
			method:   http.MethodDelete,
			reqPath:  "/v1/cron/job%3Aalpha%3A1",
			wantPath: "/v1/cron/job:alpha:1",
			rawQuery: "confirm=1",
		},
		{
			name:     "post control pause",
			method:   http.MethodPost,
			reqPath:  "/v1/control/pause",
			wantPath: "/v1/control/pause",
			body:     `{"paused":true,"project_id":"alpha"}`,
		},
		{
			name:     "post project access",
			method:   http.MethodPost,
			reqPath:  "/v1/projects/alpha/access",
			wantPath: "/v1/projects/alpha/access",
			body:     `{"confirm":true,"revision":3,"automation_tier":"supervised","worktree_scope":"listed"}`,
		},
		{
			name:     "get project diff query",
			method:   http.MethodGet,
			reqPath:  "/v1/projects/alpha/diff",
			wantPath: "/v1/projects/alpha/diff",
			rawQuery: "checkout=%2Fhome%2Fuser%2Falpha-wt",
		},
		{
			name:     "get project memory utf8 query",
			method:   http.MethodGet,
			reqPath:  "/v1/projects/alpha/memory",
			wantPath: "/v1/projects/alpha/memory",
			rawQuery: "q=%E8%AE%B0%E5%BF%86&corpus=atoms&kind=Decision&limit=20",
		},
		{
			name:     "post project memory",
			method:   http.MethodPost,
			reqPath:  "/v1/projects/alpha/memory",
			wantPath: "/v1/projects/alpha/memory",
			body:     `{"kind":"Decision","content":"keep static proxy"}`,
		},
		{
			name:     "delete telegram topic",
			method:   http.MethodDelete,
			reqPath:  "/v1/channels/telegram/topics/123456",
			wantPath: "/v1/channels/telegram/topics/123456",
			rawQuery: "reason=cleanup",
		},
		{
			name:     "post channels test receipt",
			method:   http.MethodPost,
			reqPath:  "/v1/channels/test-receipt",
			wantPath: "/v1/channels/test-receipt",
			body:     `{"channel":"telegram","thread_id":123456,"project_id":"alpha"}`,
		},
		{
			name:     "post radar lead inbox",
			method:   http.MethodPost,
			reqPath:  "/v1/radar/leads/lead%3A001/inbox",
			wantPath: "/v1/radar/leads/lead:001/inbox",
			rawQuery: "project_id=alpha",
			body:     `{}`,
		},
		{
			name:     "double encoded colon stays single decoded",
			method:   http.MethodGet,
			reqPath:  "/v1/chat/threads/tg%253Aprivate%253Ainbox/messages",
			wantPath: "/v1/chat/threads/tg%3Aprivate%3Ainbox/messages",
			rawQuery: "limit=5",
		},
	}

	scopes := []struct {
		name      string
		prefix    string
		isProject bool
	}{
		{name: "global", prefix: "/api/maxa/supervisor", isProject: false},
		{name: "project", prefix: "/p/alpha/api/maxa/supervisor", isProject: true},
	}

	for _, sc := range scopes {
		for _, tc := range cases {
			t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
				target := ts.URL + sc.prefix + tc.reqPath
				if tc.rawQuery != "" {
					target += "?" + tc.rawQuery
				}
				var bodyReader io.Reader
				if tc.body != "" {
					bodyReader = strings.NewReader(tc.body)
				}
				req, err := http.NewRequest(tc.method, target, bodyReader)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer host-token")
				req.Header.Set("Cookie", "zennotes_session=secret")
				if tc.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				req.Header.Set("X-Maxa-Supervisor-Token", "spoof-token")
				req.Header.Set("X-Maxa-Project-Slug", "spoof-slug")
				req.Header.Set("X-Maxa-Project-Root", "/spoof/root")
				req.Header.Set("X-Maxa-Bridge-Token", "drop-bridge")
				req.Header.Set("X-Maxa-Channel-Health", "{}")
				req.Header.Set("x-maxa-lower", "drop-lower")

				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("%s %s: %v", tc.method, target, err)
				}
				var got map[string]any
				if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
					res.Body.Close()
					t.Fatalf("decode response: %v", err)
				}
				res.Body.Close()

				if res.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, body = %#v", res.StatusCode, got)
				}
				if got["method"] != tc.method {
					t.Errorf("method = %#v, want %q", got["method"], tc.method)
				}
				if got["path"] != tc.wantPath {
					t.Errorf("path = %#v, want %q", got["path"], tc.wantPath)
				}
				if got["raw_query"] != tc.rawQuery {
					t.Errorf("raw_query = %#v, want %q", got["raw_query"], tc.rawQuery)
				}
				if got["body"] != tc.body {
					t.Errorf("body = %#v, want %q", got["body"], tc.body)
				}
				if tc.body != "" && got["content_type"] != "application/json" {
					t.Errorf("content_type = %#v, want application/json", got["content_type"])
				}
				if got["authorization"] != "" || got["cookie"] != "" {
					t.Errorf("leaked auth/cookie: authorization=%#v cookie=%#v", got["authorization"], got["cookie"])
				}
				allMaxa, _ := got["all_maxa"].(map[string]any)
				if sc.isProject {
					if len(allMaxa) != 3 || allMaxa["X-Maxa-Supervisor-Token"] != "v2-token" || allMaxa["X-Maxa-Project-Slug"] != alpha.Slug || allMaxa["X-Maxa-Project-Root"] != alpha.ProjectRoot {
						t.Errorf("project X-Maxa-* headers = %#v", allMaxa)
					}
				} else {
					if len(allMaxa) != 1 || allMaxa["X-Maxa-Supervisor-Token"] != "v2-token" {
						t.Errorf("global X-Maxa-* headers = %#v", allMaxa)
					}
				}
			})
		}
	}
}
