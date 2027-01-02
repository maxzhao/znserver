package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

func extWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}
func extPackage(t *testing.T, root, name, title, mode string) string {
	t.Helper()
	pkg := filepath.Join(root, name)
	m := extensionManifest{Schema: 1, Title: title, Module: "main.mjs", Styles: []string{"style.css"}, Views: []extensionView{{ID: "board", Title: "Board"}}}
	if mode != "" {
		m.Service = &extensionService{Command: []string{os.Args[0], "-test.run=^TestExtensionServiceStub$", "--", "{port}", "{root}", "{project_root}", mode}}
	}
	raw, _ := json.Marshal(m)
	extWrite(t, filepath.Join(pkg, "web/extension.json"), string(raw))
	extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({views:{}})")
	extWrite(t, filepath.Join(pkg, "web/style.css"), "body{}")
	return pkg
}
func extServer(t *testing.T, auth, base string) (*Server, *httptest.Server, string, string) {
	t.Helper()
	project := t.TempDir()
	vaultRoot := filepath.Join(project, ".maxa")
	global := t.TempDir()
	v, err := vault.New(vaultRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	extAppliedPolicy(t, project)
	s := New(v, nil, nil, config.Config{VaultPath: vaultRoot, ExtensionsGlobalRoot: global, AuthToken: auth, BasePath: base})
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })
	return s, ts, filepath.Join(vaultRoot, "abilities"), global
}
func extGet(t *testing.T, url string) *http.Response {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
func extList(t *testing.T, url string) []extension {
	t.Helper()
	res := extGet(t, url)
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("list status %d", res.StatusCode)
	}
	var out struct {
		Extensions []extension `json:"extensions"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Extensions
}
func TestExtensionsDiscoveryStatic(t *testing.T) {
	_, ts, project, global := extServer(t, "", "/zn")
	if got := extList(t, ts.URL+"/zn/api/ext"); len(got) != 0 {
		t.Fatal(got)
	}
	extPackage(t, global, "demo", "Global", "")
	pkg := extPackage(t, project, "demo", "Project", "")
	extPackage(t, global, "alpha", "Alpha", "")
	extWrite(t, filepath.Join(project, "broken/web/extension.json"), `{"schema":2}`)
	list := extList(t, ts.URL+"/zn/api/ext")
	if len(list) != 3 || list[0].Name != "alpha" || list[1].Error == nil || list[2].Title != "Project" || list[2].Source != "project" {
		t.Fatalf("list %+v", list)
	}
	e := list[2]
	if len(e.Version) != 12 || e.Module != "/api/ext/demo/web/main.mjs" || e.Service || e.Error != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(list[1])
	if string(raw) != `{"name":"broken","source":"project","error":"invalid schema, title, module or views"}` {
		t.Fatalf("invalid entry shape %s", raw)
	}
	extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({views:{board:null}})")
	if next := extList(t, ts.URL+"/zn/api/ext")[2].Version; next == e.Version {
		t.Fatal("module did not change version")
	}
	before := extList(t, ts.URL+"/zn/api/ext")[2].Version
	extWrite(t, filepath.Join(pkg, "web/style.css"), "body{color:red}")
	if extList(t, ts.URL+"/zn/api/ext")[2].Version == before {
		t.Fatal("style did not change version")
	}
	before = extList(t, ts.URL+"/zn/api/ext")[2].Version
	manifest := filepath.Join(pkg, "web/extension.json")
	data, _ := os.ReadFile(manifest)
	extWrite(t, manifest, string(data)+"\n")
	if extList(t, ts.URL+"/zn/api/ext")[2].Version == before {
		t.Fatal("manifest did not change version")
	}
	outside := filepath.Join(t.TempDir(), "secret")
	extWrite(t, outside, "outside")
	if err := os.Symlink(outside, filepath.Join(pkg, "web/escape")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../extension.json", "%2e%2e/extension.json", "escape", "missing", "subdir"} {
		if path == "subdir" {
			os.Mkdir(filepath.Join(pkg, "web/subdir"), 0700)
		}
		res := extGet(t, ts.URL+"/zn/api/ext/demo/web/"+path)
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	extWrite(t, filepath.Join(pkg, "web/a #.js"), "export default 1")
	resEscaped := extGet(t, ts.URL+"/zn/api/ext/demo/web/a%20%23.js")
	resEscaped.Body.Close()
	if resEscaped.StatusCode != 200 {
		t.Fatal("escaped static path", resEscaped.Status)
	}
	if err := os.Symlink(filepath.Join(pkg, "web/main.mjs"), filepath.Join(pkg, "web/internal.mjs")); err != nil {
		t.Fatal(err)
	}
	inside := extGet(t, ts.URL+"/zn/api/ext/demo/web/internal.mjs")
	inside.Body.Close()
	if inside.StatusCode != 200 {
		t.Fatal("internal symlink", inside.Status)
	}
	for _, path := range []string{"main.mjs", "style.css", "extension.json"} {
		res := extGet(t, ts.URL+"/zn/api/ext/demo/web/"+path)
		res.Body.Close()
		if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-cache" {
			t.Fatal(res.Status, res.Header)
		}
		if path == "main.mjs" && res.Header.Get("Content-Type") != "text/javascript" {
			t.Fatal(res.Header)
		}
	}
	extWrite(t, manifest, `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"board","title":"Board"}],"extra":1}`)
	if extList(t, ts.URL+"/zn/api/ext")[2].Error == nil {
		t.Fatal("invalid project did not shadow global")
	}
	res := extGet(t, ts.URL+"/zn/api/ext/demo/web/main.mjs")
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatal(res.Status)
	}
}
func TestExtensionsManifestValidation(t *testing.T) {
	root := t.TempDir()
	pkg := extPackage(t, root, "demo", "Demo", "")
	manifest := filepath.Join(pkg, "web/extension.json")
	valid, _ := os.ReadFile(manifest)
	cases := []string{
		`[]`, `null`, `{} major`, strings.Replace(string(valid), `"schema":1`, `"Schema":1`, 1), strings.Replace(string(valid), `"id":"board"`, `"ID":"board"`, 1), strings.Replace(string(valid), `"schema":1`, `"schema":1.1`, 1),
		strings.Replace(string(valid), `"title":"Demo"`, `"title":"  "`, 1),
		strings.Replace(string(valid), `"main.mjs"`, `"/main.mjs"`, 1), strings.Replace(string(valid), `"main.mjs"`, `"../main.mjs"`, 1),
		strings.Replace(string(valid), `"main.mjs"`, `"escape.mjs"`, 1),
		`{"schema":1,"title":"Demo","module":"main.mjs","views":[]}`,
		`{"schema":1,"title":"Demo","module":"main.mjs","styles":null,"views":[{"id":"x","title":"X"}]}`,
		`{"schema":1,"title":"Demo","module":"main.mjs","views":[{"id":"BAD","title":"X"}]}`,
		`{"schema":1,"title":"Demo","module":"main.mjs","views":[{"id":"x","title":"X"},{"id":"x","title":"X"}]}`,
		`{"schema":1,"title":"Demo","module":"main.mjs","views":[{"id":"x","title":"X","extra":true}]}`,
		`{"schema":1,"title":"Demo","module":"main.mjs","views":[{"id":"x","title":"X"}],"service":{"command":[]}}`,
		`{"schema":1,"title":"Demo","module":"main.mjs","views":[{"id":"x","title":"X"}],"service":{"command":[" "]}}`,
		`{"schema":1,"title":"Demo","module":"main.mjs","views":[{"id":"x","title":"X"}],"service":{"command":["run"],"health":"//elsewhere"}}`,
	}
	outside := filepath.Join(t.TempDir(), "escape.mjs")
	extWrite(t, outside, "secret")
	os.Symlink(outside, filepath.Join(pkg, "web/escape.mjs"))
	for _, body := range cases {
		extWrite(t, manifest, body)
		if e := readExtension("demo", "project", pkg, t.TempDir()); e.Error == nil {
			t.Errorf("accepted %s", body)
		}
	}
	extWrite(t, manifest, string(valid))
	if e := readExtension("demo", "project", pkg, t.TempDir()); e.Error != nil {
		t.Fatal(*e.Error)
	}
	// Symlinked manifest is also confined.
	os.Remove(manifest)
	os.Symlink(outside, manifest)
	if e := readExtension("demo", "project", pkg, t.TempDir()); e.Error == nil {
		t.Fatal("manifest escaped")
	}
}
func TestExtensionsAuth(t *testing.T) {
	_, ts, project, _ := extServer(t, "test-token", "/base")
	extPackage(t, project, "demo", "Demo", "healthy")
	for _, path := range []string{"/api/ext", "/api/ext/demo/web/main.mjs", "/api/ext/demo/svc/inspect"} {
		res := extGet(t, ts.URL+"/base"+path)
		res.Body.Close()
		if res.StatusCode != 401 {
			t.Fatal(path, res.Status)
		}
		req, _ := http.NewRequest("GET", ts.URL+"/base"+path, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(path, res.Status)
		}
	}
}

// A real subprocess, not an in-process mock: exercises argv/env/cwd and supervision.
func TestExtensionServiceStub(t *testing.T) {
	index := -1
	for i, arg := range os.Args {
		if arg == "--" {
			index = i
			break
		}
	}
	if index < 0 {
		return
	}
	args := os.Args[index+1:]
	port, root, project, mode := args[0], args[1], args[2], args[3]
	if project == "-" {
		project = ""
	}
	if os.Getenv("ZENNOTES_EXT_PORT") != port || os.Getenv("MAXA_PROJECT_ROOT") != project {
		os.Exit(2)
	}
	cwd, _ := os.Getwd()
	if cwd != root {
		os.Exit(3)
	}
	log, _ := os.OpenFile(filepath.Join(root, "starts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	fmt.Fprintln(log, os.Getpid())
	log.Close()
	if mode == "stubborn" {
		signal.Ignore(syscall.SIGTERM)
	}
	if mode == "exit" {
		os.Exit(4)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if mode == "unhealthy" {
			w.WriteHeader(503)
		}
	})
	mux.HandleFunc("/inspect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Extension", "yes")
		writeJSON(w, 200, map[string]string{"auth": r.Header.Get("Authorization"), "cookie": r.Header.Get("Cookie"), "query": r.URL.RawQuery, "method": r.Method, "pid": strconv.Itoa(os.Getpid()), "project_root": os.Getenv("MAXA_PROJECT_ROOT"), "vault": os.Getenv("ZENNOTES_VAULT_PATH")})
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) { w.Header().Set("X-Extension", "yes"); w.WriteHeader(418) })
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: ready\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/finite", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"pid\":%q,\n", strconv.Itoa(os.Getpid()))
		w.(http.Flusher).Flush()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if _, err := os.Stat(filepath.Join(root, "finish-finite")); err == nil {
				fmt.Fprint(w, `"finished":true}`)
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
		}
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			kind, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), kind, data); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/exit", func(w http.ResponseWriter, r *http.Request) { os.Exit(0) })
	if err := http.ListenAndServe("127.0.0.1:"+port, mux); err != nil {
		os.Exit(5)
	}
	os.Exit(0)
}
func extStarts(t *testing.T, pkg string) int {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(pkg, "starts"))
	return len(strings.Fields(string(raw)))
}
func TestExtensionsServiceConcurrencyStreamingRestart(t *testing.T) {
	s, ts, project, _ := extServer(t, "test-token", "/base")
	s.extensions.idleWait = 150 * time.Millisecond
	pkg := extPackage(t, project, "demo", "Demo", "healthy")
	base := ts.URL + "/base/api/ext/demo/svc/"
	request := func(path string) *http.Response {
		req, _ := http.NewRequest("POST", base+path, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Cookie", "private=secret")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return nil
		}
		return res
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := request("inspect?a=1&a=2")
			if res == nil {
				return
			}
			defer res.Body.Close()
			var v map[string]string
			json.NewDecoder(res.Body).Decode(&v)
			if res.StatusCode != 200 || v["auth"] != "" || v["cookie"] != "" || v["query"] != "a=1&a=2" || v["method"] != "POST" || res.Header.Get("X-Extension") != "yes" {
				t.Error(res.Status, v)
			}
		}()
	}
	wg.Wait()
	if extStarts(t, pkg) != 1 {
		t.Fatal("more than one concurrent start")
	}
	res := request("status")
	res.Body.Close()
	if res.StatusCode != 418 || res.Header.Get("X-Extension") != "yes" {
		t.Fatal(res.Status)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"stream", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	started := time.Now()
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stream.Body)
	line, err := reader.ReadString('\n')
	if err != nil || line != "data: ready\n" || time.Since(started) > time.Second {
		t.Fatal("SSE did not flush", line, err)
	}
	time.Sleep(300 * time.Millisecond)
	if extStarts(t, pkg) != 1 {
		t.Fatal("stream restarted")
	}
	s.extensions.mu.Lock()
	slot := s.extensions.slots[filepath.Dir(filepath.Dir(project))+"\x00demo"]
	s.extensions.mu.Unlock()
	// Inspect the only slot independently of path normalization.
	if slot == nil {
		for _, candidate := range s.extensions.slots {
			slot = candidate
		}
	}
	slot.mu.Lock()
	p := slot.process
	slot.mu.Unlock()
	if !processLive(p) {
		t.Fatal("idle timer killed active stream")
	}
	cancel()
	stream.Body.Close()
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle service not stopped")
	}
	res = request("inspect")
	res.Body.Close()
	if extStarts(t, pkg) != 2 {
		t.Fatal("idle restart")
	}
	manifest := filepath.Join(pkg, "web/extension.json")
	raw, _ := os.ReadFile(manifest)
	extWrite(t, manifest, string(raw)+"\n")
	res = request("inspect")
	res.Body.Close()
	if extStarts(t, pkg) != 3 {
		t.Fatal("version change did not restart")
	}
	res = request("exit")
	res.Body.Close()
	res = request("inspect")
	res.Body.Close()
	if extStarts(t, pkg) != 4 {
		t.Fatal("exit did not restart")
	}
	s.Close()
	slot.mu.Lock()
	p = slot.process
	slot.mu.Unlock()
	if processLive(p) {
		t.Fatal("shutdown left process")
	}
}
func TestExtensionsServiceFailure(t *testing.T) {
	for _, mode := range []string{"exit", "unhealthy"} {
		t.Run(mode, func(t *testing.T) {
			s, ts, project, _ := extServer(t, "", "")
			_ = ts
			// Build a fresh router after setting a short, test-only startup deadline.
			s.extensions.healthWait = 150 * time.Millisecond
			s.extensions.killWait = 50 * time.Millisecond
			pkg := extPackage(t, project, "demo", "Demo", mode)
			rec := httptest.NewRecorder()
			s.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/ext/demo/svc/inspect", nil))
			if rec.Code != 502 || strings.TrimSpace(rec.Body.String()) != `{"error":"extension service failed to start","log":".maxa/tmp/web-extensions/demo.log"}` {
				t.Fatal(rec.Code, rec.Body.String())
			}
			if extStarts(t, pkg) != 1 {
				t.Fatal("stub not started")
			}
			logPath := filepath.Join(filepath.Dir(filepath.Dir(project)), extensionLogDir, "demo.log")
			if _, err := os.Stat(logPath); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExtensionsServiceShutdownEscalation(t *testing.T) {
	s, ts, project, _ := extServer(t, "", "")
	s.extensions.killWait = 100 * time.Millisecond
	extPackage(t, project, "demo", "Demo", "stubborn")
	res := extGet(t, ts.URL+"/api/ext/demo/svc/inspect")
	res.Body.Close()
	started := time.Now()
	s.Close()
	if time.Since(started) < s.extensions.killWait {
		t.Fatal("SIGTERM was not followed by grace period and SIGKILL")
	}
	for _, slot := range s.extensions.slots {
		slot.mu.Lock()
		live := processLive(slot.process)
		slot.mu.Unlock()
		if live {
			t.Fatal("shutdown left child alive")
		}
	}
}

func multiProjectFixture(t *testing.T, base string) (*Server, *httptest.Server, *ProjectRegistry, string, string) {
	t.Helper()
	makeProject := func(name string) RegisteredProject {
		root := t.TempDir()
		v, err := vault.New(filepath.Join(root, ".maxa"), vault.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(v.Close)
		extAppliedPolicy(t, root)
		return RegisteredProject{ProjectID: name, Slug: name, Name: name, ProjectRoot: root, Enabled: true}
	}
	reg := &ProjectRegistry{Schema: 1, Projects: []RegisteredProject{makeProject("alpha"), makeProject("beta")}}
	private := t.TempDir()
	path := filepath.Join(private, "projects.json")
	saveTestRegistry(t, path, reg)
	global := t.TempDir()
	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>shell</body></html>")}, "sw.js": {Data: []byte("old-worker")}}
	s, err := NewMultiProject(static, config.Config{MultiProject: true, ProjectsFile: path, ExtensionsGlobalRoot: global, AuthToken: "host-test-token", Bind: "127.0.0.1:7878", BasePath: base, MaxNoteBytes: 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(func() { s.Close(); ts.Close() })
	return s, ts, reg, path, global
}
func saveTestRegistry(t *testing.T, path string, reg *ProjectRegistry) {
	t.Helper()
	raw, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	extWrite(t, path+".new", string(raw))
	if err = os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}
func multiRequest(t *testing.T, client *http.Client, method, url, body string, bearer bool) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer {
		req.Header.Set("Authorization", "Bearer host-test-token")
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
func expectMultiStatus(t *testing.T, res *http.Response, want int) string {
	t.Helper()
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		t.Fatalf("%s: status %d want %d: %s", res.Request.URL, res.StatusCode, want, body)
	}
	return string(body)
}
func TestMultiProjectHTTPIsolationSessionAndRemoval(t *testing.T) {
	s, ts, reg, path, _ := multiProjectFixture(t, "/zn")
	base := ts.URL + "/zn"
	public := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", base+"/p/alpha/", "", false), 200)
	if !strings.Contains(public, `content="/zn/p/alpha"`) {
		t.Fatal(public)
	}
	s.host.mu.Lock()
	opened := s.host.entries["alpha"].runtime != nil
	s.host.mu.Unlock()
	if opened {
		t.Fatal("unauthenticated shell opened a Vault")
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", base+"/p/alpha/api/vault", "", false), 401)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", base+"/p/alpha/api/ext", "", false), 401)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", base+"/api/projects", "", false), 401)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	login := multiRequest(t, client, "POST", base+"/api/session/login", `{"token":"host-test-token"}`, false)
	if got := login.Cookies()[0].Path; got != "/zn/" {
		t.Fatal("cookie path", got)
	}
	expectMultiStatus(t, login, 200)
	var wg sync.WaitGroup
	for _, p := range []string{"alpha", "beta"} {
		p := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			expectMultiStatus(t, multiRequest(t, client, "POST", base+"/p/"+p+"/api/notes/write", `{"path":"inbox/same.md","body":"`+p+`"}`, false), 200)
		}()
	}
	wg.Wait()
	for _, p := range []string{"alpha", "beta"} {
		body := expectMultiStatus(t, multiRequest(t, client, "GET", base+"/p/"+p+"/api/notes/read?path=inbox/same.md", "", false), 200)
		if !strings.Contains(body, `"body":"`+p+`"`) {
			t.Fatal(body)
		}
	}
	for _, url := range []string{"/api/notes", "/notes", "/api/vault", "/api/vault/select", "/p/missing/", "/p/alpha/api/missing"} {
		expectMultiStatus(t, multiRequest(t, client, "GET", base+url, "", false), 404)
	}
	for _, path := range []string{"/sw.js", "/p/alpha/sw.js"} {
		body := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", base+path, "", false), 200)
		if !strings.Contains(body, "unregister") {
			t.Fatal("missing worker retirement", body)
		}
	}
	expectMultiStatus(t, multiRequest(t, client, "POST", base+"/p/alpha/api/vault/select", `{"path":"/tmp"}`, false), 409)
	shell := multiRequest(t, client, "GET", base+"/p/alpha/", "", false)
	if shell.Header.Get("Cache-Control") != "no-store" {
		t.Fatal(shell.Header)
	}
	if body := expectMultiStatus(t, shell, 200); !strings.Contains(body, `name="zn-base-path" content="/zn/p/alpha"`) || !strings.Contains(body, `name="zn-deployment-base" content="/zn"`) {
		t.Fatal(body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer host-test-token")
	ws, _, err := websocket.Dial(ctx, strings.Replace(base, "http:", "ws:", 1)+"/p/alpha/api/watch", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	reg.Projects[0].Enabled = false
	saveTestRegistry(t, path, reg)
	expectMultiStatus(t, multiRequest(t, client, "GET", base+"/p/alpha/api/vault", "", false), 503)
	if _, _, err := ws.Read(ctx); err == nil {
		t.Fatal("removed project kept watch alive")
	}
	expectMultiStatus(t, multiRequest(t, client, "GET", base+"/p/beta/api/vault", "", false), 200)
	reg.Projects[0].Enabled = true
	saveTestRegistry(t, path, reg)
	// A retired runtime is drained before its replacement can acquire the root.
	deadline := time.Now().Add(time.Second)
	for {
		res := multiRequest(t, client, "GET", base+"/p/alpha/api/vault", "", false)
		status := res.StatusCode
		res.Body.Close()
		if status == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("runtime did not drain")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Failed live registry replacement retains all previous effective records.
	reg.Projects[1].Slug = "alpha"
	saveTestRegistry(t, path, reg)
	body := expectMultiStatus(t, multiRequest(t, client, "GET", base+"/api/projects", "", false), 200)
	if !strings.Contains(body, "registry_error") || !strings.Contains(body, `"slug":"beta"`) {
		t.Fatal(body)
	}
	expectMultiStatus(t, multiRequest(t, client, "POST", base+"/api/session/logout", `{}`, false), 200)
	expectMultiStatus(t, multiRequest(t, client, "GET", base+"/p/beta/api/vault", "", false), 401)
	s.host.mu.Lock()
	if len(s.host.entries) != 2 {
		t.Fatal("bad registry")
	}
	s.host.mu.Unlock()
}
func setExtensionScope(t *testing.T, pkg, scope string) {
	t.Helper()
	path := filepath.Join(pkg, "web/extension.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m extensionManifest
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Scope = scope
	out, _ := json.Marshal(m)
	extWrite(t, path, string(out))
}
func TestMultiProjectScopesExportsAndSupervisor(t *testing.T) {
	s, ts, reg, path, global := multiProjectFixture(t, "")
	mother := reg.Projects[0].ProjectRoot
	bot := extPackage(t, filepath.Join(mother, ".maxa/abilities"), "bot-manager", "Bot", "healthy")
	setExtensionScope(t, bot, "singleton")
	local := extPackage(t, filepath.Join(reg.Projects[1].ProjectRoot, ".maxa/abilities"), "bot-manager", "Local", "healthy")
	regular := extPackage(t, global, "regular", "Regular", "healthy")
	_ = regular
	reg.MotherProjectID = "alpha"
	reg.SingletonExports = []string{"bot-manager"}
	saveTestRegistry(t, path, reg)
	getList := func(prefix string) []extension {
		res := multiRequest(t, http.DefaultClient, "GET", ts.URL+prefix+"/api/ext", "", true)
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(res.Status)
		}
		var out struct {
			Extensions []extension `json:"extensions"`
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Extensions
	}
	all := getList("")
	if len(all) != 1 || all[0].Scope != "singleton" || all[0].OwnerProjectID != "alpha" || all[0].Module != "/api/ext/bot-manager/web/main.mjs" {
		t.Fatalf("global %+v", all)
	}
	if entries := getList("/p/alpha"); len(entries) != 1 || entries[0].Name != "regular" {
		t.Fatal(entries)
	}
	entries := getList("/p/beta")
	if len(entries) != 2 || entries[0].Title != "Local" || entries[0].Module != "/p/beta/api/ext/bot-manager/web/main.mjs" {
		t.Fatal(entries)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/bot-manager/svc/inspect", "", true), 200)
		}()
	}
	wg.Wait()
	starts, _ := os.ReadFile(filepath.Join(bot, "starts"))
	if len(strings.Fields(string(starts))) != 1 {
		t.Fatal("singleton duplicated", string(starts))
	}
	for _, p := range []string{"alpha", "beta"} {
		expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/"+p+"/api/ext/regular/svc/inspect", "", true), 200)
	}
	starts, _ = os.ReadFile(filepath.Join(regular, "starts"))
	if len(strings.Fields(string(starts))) != 2 {
		t.Fatal("project service was shared", string(starts))
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "web-extensions/bot-manager.log")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mother, extensionLogDir, "bot-manager.log")); !os.IsNotExist(err) {
		t.Fatal("singleton log leaked into mother")
	}
	setExtensionScope(t, local, "singleton")
	entries = getList("/p/beta")
	if entries[0].Error == nil {
		t.Fatal("ordinary project singleton accepted")
	}
	// Collision rejects an attempted selection, without silently changing source.
	clash := extPackage(t, global, "collision", "Global", "healthy")
	setExtensionScope(t, clash, "singleton")
	motherClash := extPackage(t, filepath.Join(mother, ".maxa/abilities"), "collision", "Mother", "healthy")
	setExtensionScope(t, motherClash, "singleton")
	reg.SingletonExports = append(reg.SingletonExports, "collision")
	saveTestRegistry(t, path, reg)
	body := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	if !strings.Contains(body, "singleton source conflict") {
		t.Fatal(body)
	}
	// Editing an existing global package into a conflict yields an unavailable
	// entry, not a discovery-order fallback to either service.
	clashBot := extPackage(t, global, "bot-manager", "Wrong source", "healthy")
	setExtensionScope(t, clashBot, "singleton")
	all = getList("")
	if len(all) != 2 || all[0].Error == nil {
		t.Fatal(all)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/bot-manager/svc/inspect", "", true), 404)
	reg.SingletonExports = nil
	reg.MotherProjectID = ""
	reg.Projects = reg.Projects[1:]
	saveTestRegistry(t, path, reg)
	// Mother removal must be a separate step after revocation.
	body = expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	if !strings.Contains(body, "revoke singleton exports") {
		t.Fatal(body)
	}
	reg.Projects = append([]RegisteredProject{{ProjectID: "alpha", Slug: "alpha", Name: "alpha", ProjectRoot: mother, Enabled: true}}, reg.Projects...)
	reg.MotherProjectID = "alpha"
	saveTestRegistry(t, path, reg)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	reg.MotherProjectID = ""
	reg.Projects = reg.Projects[1:]
	saveTestRegistry(t, path, reg)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	// No configured fallback to the global source was introduced by revocation.
	_ = s
}

func TestMultiProjectRegistryAndRootGuards(t *testing.T) {
	s, ts, reg, path, _ := multiProjectFixture(t, "")
	root := reg.Projects[0].ProjectRoot
	raw, _ := json.Marshal(reg)
	invalid := []string{
		strings.Replace(string(raw), `"schema":1`, `"Schema":1`, 1),
		strings.Replace(string(raw), `"enabled":true`, `"enabled":null`, 1),
		strings.Replace(string(raw), `"project_id":"alpha"`, `"project_id":"beta"`, 1),
		strings.Replace(string(raw), `"project_root":"`+root+`"`, `"project_root":"relative"`, 1),
	}
	for _, body := range invalid {
		if _, err := parseProjectRegistry([]byte(body)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	// A replaced root cannot be adopted by a stale browser URL or registry read.
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/vault", "", true), 200)
	if err := os.Rename(filepath.Join(root, ".maxa"), filepath.Join(root, "old-vault")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".maxa"), 0700); err != nil {
		t.Fatal(err)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/vault", "", true), 503)
	// A missing registered Vault stays missing; observation never seeds it.
	reg.Projects = append(reg.Projects, RegisteredProject{ProjectID: "missing", Slug: "missing", Name: "missing", ProjectRoot: t.TempDir(), Enabled: true})
	saveTestRegistry(t, path, reg)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/missing/api/vault", "", true), 404)
	if _, err := os.Stat(filepath.Join(reg.Projects[2].ProjectRoot, ".maxa")); !os.IsNotExist(err) {
		t.Fatal("created missing Vault")
	}
	s.host.mu.Lock()
	s.host.mu.Unlock()
}

func TestMultiProjectGlobalSingletonEnvironmentAndRevocation(t *testing.T) {
	t.Setenv("MAXA_PROJECT_ROOT", "must-not-capture")
	t.Setenv("ZENNOTES_VAULT_PATH", "must-not-capture")
	s, ts, reg, path, global := multiProjectFixture(t, "")
	pkg := extPackage(t, global, "console", "Console", "healthy")
	manifest := filepath.Join(pkg, "web/extension.json")
	raw, _ := os.ReadFile(manifest)
	extWrite(t, manifest, strings.ReplaceAll(string(raw), "{project_root}", "-"))
	setExtensionScope(t, pkg, "singleton")
	body := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/console/svc/inspect", "", true), 200)
	if !strings.Contains(body, `"project_root":""`) || !strings.Contains(body, `"vault":""`) {
		t.Fatal(body)
	}
	// Global services do not require any registered/open Vault at all.
	reg.Projects = []RegisteredProject{}
	saveTestRegistry(t, path, reg)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/console/svc/inspect", "", true), 200)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/", "", true), 200)
	if s.Vault != nil {
		t.Fatal("global workspace acquired default Vault")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/ext/console/svc/stream", nil)
	req.Header.Set("Authorization", "Bearer host-test-token")
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: ready\n" {
		t.Fatal(line, err)
	}
	// Removing a global package retires the namespace and closes a live SSE
	// connection on the next discovery; it never falls back to a project.
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	_, err = io.ReadAll(stream.Body)
	if ctx.Err() != nil {
		t.Fatal("revoked stream did not close", err)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/console/svc/inspect", "", true), 404)
}

func TestMultiProjectReloadReadsAfterLock(t *testing.T) {
	s, _, reg, path, _ := multiProjectFixture(t, "")
	pkg := extPackage(t, filepath.Join(reg.Projects[0].ProjectRoot, ".maxa/abilities"), "bot-manager", "Mother", "")
	setExtensionScope(t, pkg, "singleton")
	reg.MotherProjectID = "alpha"
	reg.SingletonExports = []string{"bot-manager"}
	saveTestRegistry(t, path, reg)
	if err := s.host.reload(); err != nil {
		t.Fatal(err)
	}
	s.host.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- s.host.reload() }()
	// Observe the reload actually blocked on the host mutex, rather than relying
	// on a sleep to guess whether an obsolete pre-lock read has completed.
	deadline := time.Now().Add(time.Second)
	for {
		stack := make([]byte, 64<<10)
		n := runtime.Stack(stack, true)
		blocked := false
		for _, g := range strings.Split(string(stack[:n]), "\n\n") {
			if strings.Contains(g, "TestMultiProjectReloadReadsAfterLock.func1") &&
				strings.Contains(g, "(*multiProjectHost).reload") && strings.Contains(g, "SemacquireMutex") {
				blocked = true
				break
			}
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			s.host.mu.Unlock()
			t.Fatal("reload did not reach the host lock")
		}
		runtime.Gosched()
	}
	// The next lock owner must read this revocation, not an earlier captured file.
	reg.SingletonExports = nil
	raw, _ := json.Marshal(reg)
	err := os.WriteFile(path, raw, 0600)
	s.host.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	s.host.mu.Lock()
	exports := append([]string(nil), s.host.registry.SingletonExports...)
	s.host.mu.Unlock()
	if len(exports) != 0 {
		t.Fatal("reload restored a revoked export", exports)
	}
}

func TestMultiProjectExistingExportConflictDoesNotBlockDisable(t *testing.T) {
	_, ts, reg, path, global := multiProjectFixture(t, "")
	pkg := extPackage(t, filepath.Join(reg.Projects[0].ProjectRoot, ".maxa/abilities"), "bot-manager", "Mother", "")
	setExtensionScope(t, pkg, "singleton")
	reg.MotherProjectID = "alpha"
	reg.SingletonExports = []string{"bot-manager"}
	saveTestRegistry(t, path, reg)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	clash := extPackage(t, global, "bot-manager", "Conflict", "")
	setExtensionScope(t, clash, "singleton")
	body := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	if !strings.Contains(body, "singleton source conflict") {
		t.Fatal(body)
	}
	reg.Projects[1].Enabled = false
	saveTestRegistry(t, path, reg)
	body = expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	if strings.Contains(body, "registry_error") {
		t.Fatal("existing export failure blocked unrelated disable", body)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/beta/api/vault", "", true), 503)
	body = expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	if !strings.Contains(body, "singleton source conflict") {
		t.Fatal("existing conflict was not contained", body)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext/bot-manager/web/main.mjs", "", true), 404)
}

func TestMultiProjectExportCannotDowngradeWithoutRevoke(t *testing.T) {
	_, ts, reg, path, global := multiProjectFixture(t, "")
	extPackage(t, global, "bot-manager", "Global project fallback", "")
	pkg := extPackage(t, filepath.Join(reg.Projects[0].ProjectRoot, ".maxa/abilities"), "bot-manager", "Mother", "")
	setExtensionScope(t, pkg, "singleton")
	reg.MotherProjectID = "alpha"
	reg.SingletonExports = []string{"bot-manager"}
	saveTestRegistry(t, path, reg)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/projects", "", true), 200)
	for _, scope := range []string{"project", ""} {
		setExtensionScope(t, pkg, scope)
		body := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/ext", "", true), 200)
		if strings.Contains(body, `"name":"bot-manager"`) {
			t.Fatal("export leaked into project namespace", body)
		}
		body = expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
		if !strings.Contains(body, "exported extension must declare singleton scope") {
			t.Fatal(body)
		}
		for _, prefix := range []string{"/api/ext/", "/p/alpha/api/ext/"} {
			expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+prefix+"bot-manager/web/main.mjs", "", true), 404)
		}
	}
	reg.SingletonExports = nil
	saveTestRegistry(t, path, reg)
	body := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/ext", "", true), 200)
	if !strings.Contains(body, `"title":"Mother"`) {
		t.Fatal("explicit revoke did not permit project scope", body)
	}
}

func TestMultiProjectSingletonReplacementDrainsFiniteOperation(t *testing.T) {
	s, ts, reg, path, _ := multiProjectFixture(t, "")
	pkg := extPackage(t, filepath.Join(reg.Projects[0].ProjectRoot, ".maxa/abilities"), "bot-manager", "Mother", "healthy")
	setExtensionScope(t, pkg, "singleton")
	reg.MotherProjectID = "alpha"
	reg.SingletonExports = []string{"bot-manager"}
	saveTestRegistry(t, path, reg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request := func(path string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/ext/bot-manager/svc/"+path, nil)
		req.Header.Set("Authorization", "Bearer host-test-token")
		return http.DefaultClient.Do(req)
	}
	finite, err := request("finite")
	if err != nil {
		t.Fatal(err)
	}
	defer finite.Body.Close()
	defer extWrite(t, filepath.Join(pkg, "finish-finite"), "done")
	reader := bufio.NewReader(finite.Body)
	prefix, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var first struct {
		PID string `json:"pid"`
	}
	if err = json.Unmarshal([]byte(prefix+`"finished":false}`), &first); err != nil {
		t.Fatal(prefix, err)
	}
	s.extensions.mu.Lock()
	old := s.extensions.slots["singleton\x00bot-manager"]
	s.extensions.mu.Unlock()
	old.mu.Lock()
	process := old.process
	old.mu.Unlock()
	extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({}); // next version")
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true), 200)
	s.extensions.mu.Lock()
	barrier := s.extensions.draining["singleton\x00bot-manager"]
	s.extensions.mu.Unlock()
	if barrier == nil {
		t.Fatal("replacement did not retain a per-key drain barrier")
	}
	type result struct {
		body   string
		status int
		err    error
	}
	next := make(chan result, 1)
	go func() {
		response, err := request("inspect")
		if err != nil {
			next <- result{err: err}
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		next <- result{body: string(body), status: response.StatusCode, err: err}
	}()
	select {
	case got := <-next:
		t.Fatal("replacement ran before the finite operation drained", got)
	case <-time.After(100 * time.Millisecond):
	}
	if extStarts(t, pkg) != 1 || !processLive(process) {
		t.Fatal("old service was lost or a replacement overlapped it")
	}
	extWrite(t, filepath.Join(pkg, "finish-finite"), "done")
	tail, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal("finite operation was interrupted", err)
	}
	var finished struct {
		PID      string `json:"pid"`
		Finished bool   `json:"finished"`
	}
	if err = json.Unmarshal([]byte(prefix+string(tail)), &finished); err != nil || !finished.Finished || finished.PID != first.PID {
		t.Fatal("finite result lost", prefix, string(tail), err)
	}
	got := <-next
	if got.err != nil || got.status != 200 {
		t.Fatal(got)
	}
	var second struct {
		PID string `json:"pid"`
	}
	if err = json.Unmarshal([]byte(got.body), &second); err != nil || second.PID == first.PID {
		t.Fatal("new service did not start after draining", got)
	}
	if extStarts(t, pkg) != 2 || processLive(process) {
		t.Fatal("retired process overlaps its replacement")
	}
}

func setExtensionRequiresMeta(t *testing.T, pkg, scope, requiresMeta string) {
	t.Helper()
	path := filepath.Join(pkg, "web/extension.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m extensionManifest
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Scope = scope
	m.RequiresMeta = requiresMeta
	out, _ := json.Marshal(m)
	extWrite(t, path, string(out))
}

func TestExtensionsRequiresMetaManifestValidation(t *testing.T) {
	root := t.TempDir()
	pkg := extPackage(t, root, "gated", "Gated", "")
	manifest := filepath.Join(pkg, "web/extension.json")
	project := t.TempDir()

	for _, tc := range []struct {
		scope string
		path  string
	}{
		{"", "gallery.dir"},
		{"project", "gallery.dir"},
		{"project", "gallery"},
		{"project", "nested_1.sub-2.dir"},
	} {
		setExtensionRequiresMeta(t, pkg, tc.scope, tc.path)
		if e := readExtension("gated", "project", pkg, project); e.Error != nil {
			t.Fatalf("rejected valid scope=%q requires_meta=%q: %s", tc.scope, tc.path, *e.Error)
		}
	}

	setExtensionRequiresMeta(t, pkg, "singleton", "gallery.dir")
	if e := readExtension("gated", "project", pkg, project); e.Error == nil || !strings.Contains(*e.Error, "project") {
		t.Fatalf("expected singleton requires_meta rejection, got %+v", e)
	}

	invalidCases := []string{
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":""}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"   "}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":null}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":".gallery"}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"gallery."}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"gallery..dir"}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":".."}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"gallery/dir"}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"gallery dir"}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"gallery.dir\n"}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"gallery.*"}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":"gallery[0]"}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":123}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requires_meta":true}`,
		`{"schema":1,"title":"Gated","module":"main.mjs","views":[{"id":"board","title":"Board"}],"requiresMeta":"gallery.dir"}`,
	}
	for _, body := range invalidCases {
		extWrite(t, manifest, body)
		if e := readExtension("gated", "project", pkg, project); e.Error == nil {
			t.Errorf("accepted invalid manifest %s", body)
		}
	}
}

func TestExtensionsRequiresMetaDiscoveryAndSelection(t *testing.T) {
	s, ts, project, global := extServer(t, "", "")
	vaultRoot := s.currentVault().Root()
	metaPath := filepath.Join(vaultRoot, "_meta.yaml")

	extPackage(t, project, "plain", "Plain", "")
	gatedPkg := extPackage(t, project, "gated", "Gated", "healthy")
	setExtensionRequiresMeta(t, gatedPkg, "project", "gallery.dir")
	otherPkg := extPackage(t, project, "other", "Other", "")
	setExtensionRequiresMeta(t, otherPkg, "project", "other.dir")
	// An ungated global package of the same name must not show through a gated project override.
	extPackage(t, global, "gated", "Global Ungated", "")

	hasName := func(list []extension, name string) bool {
		for _, e := range list {
			if e.Name == name {
				return true
			}
		}
		return false
	}
	assertHidden := func(label string) {
		t.Helper()
		list := extList(t, ts.URL+"/api/ext")
		if len(list) != 1 || !hasName(list, "plain") || list[0].Error != nil {
			t.Fatalf("%s: expected only plain extension, got %+v", label, list)
		}
		if _, err := s.selectedExtension("gated"); !os.IsNotExist(err) {
			t.Fatalf("%s: selectedExtension(gated) err=%v, want ErrNotExist", label, err)
		}
		expectMultiStatus(t, extGet(t, ts.URL+"/api/ext/gated/web/main.mjs"), 404)
		expectMultiStatus(t, extGet(t, ts.URL+"/api/ext/gated/svc/inspect"), 404)
		if extStarts(t, gatedPkg) != 0 {
			t.Fatalf("%s: backend process launched while hidden", label)
		}
	}

	assertHidden("missing _meta.yaml")

	hiddenMeta := []struct {
		label string
		body  string
	}{
		{"empty", ""},
		{"null doc", "null\n"},
		{"invalid yaml", "gallery: [\n"},
		{"sequence root", "- gallery\n"},
		{"multi doc", "gallery:\n  dir: /a\n---\nother: 1\n"},
		{"absent key", "zennotes:\n  activity_order: []\n"},
		{"absent nested key", "gallery:\n  other: /a\n"},
		{"scalar parent", "gallery: /a\n"},
		{"duplicate parent key", "gallery:\n  dir: /a\ngallery:\n  dir: /b\n"},
		{"duplicate leaf key", "gallery:\n  dir: /a\n  dir: /b\n"},
		{"empty string", "gallery:\n  dir: \"\"\n"},
		{"whitespace string", "gallery:\n  dir: \"   \\t  \"\n"},
		{"null value", "gallery:\n  dir: null\n"},
		{"bool value", "gallery:\n  dir: true\n"},
		{"int value", "gallery:\n  dir: 123\n"},
		{"float value", "gallery:\n  dir: 3.14\n"},
		{"sequence value", "gallery:\n  dir: [a, b]\n"},
		{"mapping value", "gallery:\n  dir:\n    nested: /a\n"},
		{"timestamp value", "gallery:\n  dir: 2026-12-19\n"},
	}
	for _, tc := range hiddenMeta {
		extWrite(t, metaPath, tc.body)
		assertHidden(tc.label)
	}

	for _, tc := range []struct {
		label string
		body  string
	}{
		{"plain string", "gallery:\n  dir: /data/gallery\n"},
		{"padded string", "gallery:\n  dir: \"  /data/gallery  \"\n"},
		{"quoted digits", "gallery:\n  dir: \"123\"\n"},
		{"literal block", "gallery:\n  dir: |\n    /data/gallery\n"},
	} {
		extWrite(t, metaPath, tc.body)
		list := extList(t, ts.URL+"/api/ext")
		if len(list) != 2 || !hasName(list, "plain") || !hasName(list, "gated") || hasName(list, "other") {
			t.Fatalf("%s: expected plain and gated only, got %+v", tc.label, list)
		}
		if sel, err := s.selectedExtension("gated"); err != nil || sel.Source != "project" || sel.Title != "Gated" {
			t.Fatalf("%s: selectedExtension(gated) got %+v err=%v", tc.label, sel, err)
		}
	}

	expectMultiStatus(t, extGet(t, ts.URL+"/api/ext/gated/web/main.mjs"), 200)
	expectMultiStatus(t, extGet(t, ts.URL+"/api/ext/gated/svc/inspect"), 200)
	if extStarts(t, gatedPkg) != 1 {
		t.Fatalf("expected gated service to start once, got %d", extStarts(t, gatedPkg))
	}

	extWrite(t, metaPath, "gallery:\n  dir: /data/gallery\nother:\n  dir: /data/other\n")
	list := extList(t, ts.URL+"/api/ext")
	if len(list) != 3 || !hasName(list, "other") {
		t.Fatalf("expected all 3 extensions when both keys set, got %+v", list)
	}
}

func TestExtensionsRequiresMetaMultiProjectIsolation(t *testing.T) {
	_, ts, reg, _, global := multiProjectFixture(t, "")
	pkg := extPackage(t, global, "project-gallery", "Project Gallery", "")
	setExtensionRequiresMeta(t, pkg, "project", "gallery.dir")
	extWrite(t, filepath.Join(reg.Projects[0].ProjectRoot, ".maxa/_meta.yaml"), "gallery:\n  dir: /alpha/gallery\n")

	alphaBody := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/ext", "", true), 200)
	if !strings.Contains(alphaBody, `"name":"project-gallery"`) {
		t.Fatalf("expected project-gallery visible in alpha, got %s", alphaBody)
	}
	betaBody := expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/beta/api/ext", "", true), 200)
	if strings.Contains(betaBody, `"name":"project-gallery"`) {
		t.Fatalf("expected project-gallery hidden in beta, got %s", betaBody)
	}
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/alpha/api/ext/project-gallery/web/main.mjs", "", true), 200)
	expectMultiStatus(t, multiRequest(t, http.DefaultClient, "GET", ts.URL+"/p/beta/api/ext/project-gallery/web/main.mjs", "", true), 404)
}

func TestExtensionsRequiresMetaSymlinkSafety(t *testing.T) {
	s, ts, project, _ := extServer(t, "", "")
	vaultRoot := s.currentVault().Root()
	metaPath := filepath.Join(vaultRoot, "_meta.yaml")
	gatedPkg := extPackage(t, project, "gated", "Gated", "healthy")
	setExtensionRequiresMeta(t, gatedPkg, "project", "gallery.dir")

	assertHidden := func(label string) {
		t.Helper()
		if list := extList(t, ts.URL+"/api/ext"); len(list) != 0 {
			t.Fatalf("%s: expected gated hidden, got %+v", label, list)
		}
		if _, err := s.selectedExtension("gated"); !os.IsNotExist(err) {
			t.Fatalf("%s: selectedExtension err=%v, want ErrNotExist", label, err)
		}
		expectMultiStatus(t, extGet(t, ts.URL+"/api/ext/gated/web/main.mjs"), 404)
		expectMultiStatus(t, extGet(t, ts.URL+"/api/ext/gated/svc/inspect"), 404)
		if extStarts(t, gatedPkg) != 0 {
			t.Fatalf("%s: backend process launched", label)
		}
	}

	outside := filepath.Join(t.TempDir(), "outside-meta.yaml")
	extWrite(t, outside, "gallery:\n  dir: /outside/gallery\n")
	if err := os.Symlink(outside, metaPath); err != nil {
		t.Fatal(err)
	}
	assertHidden("symlink outside root")
	os.Remove(metaPath)

	inside := filepath.Join(vaultRoot, "real-meta.yaml")
	extWrite(t, inside, "gallery:\n  dir: /inside/gallery\n")
	if err := os.Symlink(inside, metaPath); err != nil {
		t.Fatal(err)
	}
	assertHidden("symlink inside root")
	os.Remove(metaPath)

	if err := os.Mkdir(metaPath, 0700); err != nil {
		t.Fatal(err)
	}
	assertHidden("directory _meta.yaml")
	os.Remove(metaPath)

	if os.Geteuid() != 0 {
		extWrite(t, metaPath, "gallery:\n  dir: /unreadable/gallery\n")
		if err := os.Chmod(metaPath, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(metaPath, 0600) })
		assertHidden("unreadable _meta.yaml")
	}
}

func TestExtensionsTitleI18nPassthrough(t *testing.T) {
	_, ts, project, _ := extServer(t, "", "")
	pkg := extPackage(t, project, "bilingual", "Bilingual", "")
	manifestPath := filepath.Join(pkg, "web/extension.json")
	extWrite(t, manifestPath, `{
		"schema": 1,
		"title": "Project Art Library",
		"title_i18n": {"zh-CN": "项目图库", "en-US": "Project Art Library"},
		"module": "main.mjs",
		"views": [{
			"id": "gallery",
			"title": "Gallery",
			"title_i18n": {"zh-CN": "图库", "en-US": "Gallery"}
		}]
	}`)

	list := extList(t, ts.URL+"/api/ext")
	if len(list) != 1 || list[0].Error != nil {
		t.Fatalf("unexpected ext list: %+v", list)
	}
	got := list[0]
	if got.TitleI18n["zh-CN"] != "项目图库" || got.TitleI18n["en-US"] != "Project Art Library" {
		t.Fatalf("top-level title_i18n = %#v", got.TitleI18n)
	}
	if len(got.Views) != 1 || got.Views[0].TitleI18n["zh-CN"] != "图库" || got.Views[0].TitleI18n["en-US"] != "Gallery" {
		t.Fatalf("view title_i18n = %#v", got.Views)
	}

	// Absent title_i18n stays omitted in JSON output.
	extWrite(t, manifestPath, `{"schema":1,"title":"Plain","module":"main.mjs","views":[{"id":"board","title":"Board"}]}`)
	plainRaw, err := json.Marshal(extList(t, ts.URL+"/api/ext")[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plainRaw), `"title_i18n"`) {
		t.Fatalf("absent title_i18n was emitted: %s", plainRaw)
	}

	// Invalid top-level or view-level title_i18n is rejected.
	for _, tc := range []struct {
		name, body string
	}{
		{"top-null", `{"schema":1,"title":"Bad","title_i18n":null,"module":"main.mjs","views":[{"id":"board","title":"Board"}]}`},
		{"top-empty-val", `{"schema":1,"title":"Bad","title_i18n":{"en-US":""},"module":"main.mjs","views":[{"id":"board","title":"Board"}]}`},
		{"top-null-val", `{"schema":1,"title":"Bad","title_i18n":{"en-US":null},"module":"main.mjs","views":[{"id":"board","title":"Board"}]}`},
		{"top-non-string", `{"schema":1,"title":"Bad","title_i18n":{"en-US":123},"module":"main.mjs","views":[{"id":"board","title":"Board"}]}`},
		{"top-empty-key", `{"schema":1,"title":"Bad","title_i18n":{"":"Bad"},"module":"main.mjs","views":[{"id":"board","title":"Board"}]}`},
		{"view-null", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"board","title":"Board","title_i18n":null}]}`},
		{"view-empty-val", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"board","title":"Board","title_i18n":{"zh-CN":"  "}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extWrite(t, manifestPath, tc.body)
			e := extList(t, ts.URL+"/api/ext")[0]
			if e.Error == nil {
				t.Fatalf("%s: expected manifest error, got %+v", tc.name, e)
			}
		})
	}
}

func TestExtensionsViewSlotValidation(t *testing.T) {
	_, ts, project, _ := extServer(t, "", "")
	pkg := extPackage(t, project, "slot-demo", "Slot Demo", "")
	manifestPath := filepath.Join(pkg, "web", "extension.json")

	// Omitted slot remains compatible and omitted from serialized JSON.
	extWrite(t, manifestPath, `{"schema":1,"title":"Slot Demo","module":"main.mjs","views":[{"id":"board","title":"Board"}]}`)
	raw := expectMultiStatus(t, extGet(t, ts.URL+"/api/ext"), 200)
	if strings.Contains(raw, `"slot"`) {
		t.Fatalf("expected omitted slot to stay omitted, got %s", raw)
	}
	e := extList(t, ts.URL+"/api/ext")[0]
	if e.Error != nil || len(e.Views) != 1 || e.Views[0].Slot != "" {
		t.Fatalf("expected valid default view, got %+v", e)
	}

	// Valid tab, sidebar, and workbench slots serialize verbatim.
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"tab", `{"schema":1,"title":"Slot Demo","module":"main.mjs","views":[{"id":"board","title":"Board","slot":"tab"}]}`, `"slot":"tab"`},
		{"sidebar-default-scope", `{"schema":1,"title":"Slot Demo","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"sidebar"}]}`, `"slot":"sidebar"`},
		{"sidebar-project-scope", `{"schema":1,"scope":"project","title":"Slot Demo","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"sidebar"}]}`, `"slot":"sidebar"`},
		{"sidebar-global-vault", `{"schema":1,"scope":"project","global_vault":true,"title":"Slot Demo","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"sidebar"}]}`, `"slot":"sidebar"`},
		{"multiple-sidebar-views", `{"schema":1,"scope":"project","order":15,"title":"ProjectAdmin","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"sidebar"},{"id":"git","title":"Git","slot":"sidebar"}]}`, `"id":"git","title":"Git","slot":"sidebar"`},
		{"workbench-default-scope", `{"schema":1,"title":"Slot Demo","module":"main.mjs","views":[{"id":"workbench","title":"Workbench","slot":"workbench"}]}`, `"slot":"workbench"`},
		{"workbench-project-scope", `{"schema":1,"scope":"project","title":"Slot Demo","module":"main.mjs","views":[{"id":"workbench","title":"Workbench","slot":"workbench"}]}`, `"slot":"workbench"`},
		{"sidebar-and-workbench", `{"schema":1,"scope":"project","order":18,"title":"PipelineAdmin","module":"main.mjs","views":[{"id":"pipelines","title":"Pipelines","slot":"sidebar"},{"id":"workbench","title":"Workbench","slot":"workbench"}]}`, `"id":"workbench","title":"Workbench","slot":"workbench"`},
	} {
		t.Run("valid-"+tc.name, func(t *testing.T) {
			extWrite(t, manifestPath, tc.body)
			body := expectMultiStatus(t, extGet(t, ts.URL+"/api/ext"), 200)
			if !strings.Contains(body, tc.want) {
				t.Fatalf("%s: expected %s in %s", tc.name, tc.want, body)
			}
			got := extList(t, ts.URL+"/api/ext")[0]
			if got.Error != nil {
				t.Fatalf("%s: unexpected error: %+v", tc.name, got)
			}
		})
	}

	// Invalid slots and singleton+sidebar/workbench must fail closed.
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"null-slot", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"files","title":"Files","slot":null}]}`, "invalid view slot"},
		{"empty-slot", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"workbench","title":"Workbench","slot":""}]}`, "invalid view slot"},
		{"uppercase-workbench-slot", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"workbench","title":"Workbench","slot":"Workbench"}]}`, "invalid view slot"},
		{"unknown-slot", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"modal"}]}`, "invalid view slot"},
		{"non-string-slot", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"files","title":"Files","slot":123}]}`, "invalid manifest JSON or fields"},
		{"singleton-sidebar", `{"schema":1,"scope":"singleton","title":"Bad","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"sidebar"}]}`, "sidebar views require project scope"},
		{"singleton-workbench", `{"schema":1,"scope":"singleton","title":"Bad","module":"main.mjs","views":[{"id":"workbench","title":"Workbench","slot":"workbench"}]}`, "workbench views require project scope"},
		{"unknown-view-field", `{"schema":1,"title":"Bad","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"sidebar","extra":true}]}`, "invalid manifest JSON or fields"},
	} {
		t.Run("invalid-"+tc.name, func(t *testing.T) {
			extWrite(t, manifestPath, tc.body)
			got := extList(t, ts.URL+"/api/ext")[0]
			if got.Error == nil || !strings.Contains(*got.Error, tc.want) {
				t.Fatalf("%s: expected error containing %q, got %+v", tc.name, tc.want, got)
			}
		})
	}
}

func TestExtensionsViewGlobalVaultFiltering(t *testing.T) {
	globalVaultRoot := t.TempDir()
	globalExtRoot := t.TempDir()
	alphaRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(alphaRoot, ".maxa"), 0o755); err != nil {
		t.Fatal(err)
	}
	reg := &ProjectRegistry{
		Schema:   1,
		Projects: []RegisteredProject{{ProjectID: "alpha", Slug: "alpha", Name: "Alpha", ProjectRoot: alphaRoot, Enabled: true}},
	}
	regPath := filepath.Join(t.TempDir(), "projects.json")
	saveTestRegistry(t, regPath, reg)

	// Extension with files (global_vault: false) and git (default visible in global vault).
	paPkg := extPackage(t, globalExtRoot, "project-admin", "ProjectAdmin", "")
	extWrite(t, filepath.Join(paPkg, "web", "extension.json"), `{"schema":1,"scope":"project","global_vault":true,"title":"ProjectAdmin","module":"main.mjs","views":[{"id":"files","title":"Files","slot":"sidebar","global_vault":false},{"id":"git","title":"Git","slot":"sidebar"}]}`)

	// Extension where every view opts out of global vault should be omitted entirely.
	hiddenPkg := extPackage(t, globalExtRoot, "hidden-gv", "HiddenGV", "")
	extWrite(t, filepath.Join(hiddenPkg, "web", "extension.json"), `{"schema":1,"scope":"project","global_vault":true,"title":"HiddenGV","module":"main.mjs","views":[{"id":"only","title":"Only","slot":"sidebar","global_vault":false}]}`)

	// Invalid view global_vault declarations fail closed.
	badNullPkg := extPackage(t, globalExtRoot, "bad-null-gv", "BadNull", "")
	extWrite(t, filepath.Join(badNullPkg, "web", "extension.json"), `{"schema":1,"scope":"project","global_vault":true,"title":"BadNull","module":"main.mjs","views":[{"id":"v1","title":"V1","global_vault":null}]}`)
	badSingletonPkg := extPackage(t, globalExtRoot, "bad-single-gv", "BadSingle", "")
	extWrite(t, filepath.Join(badSingletonPkg, "web", "extension.json"), `{"schema":1,"scope":"singleton","title":"BadSingle","module":"main.mjs","views":[{"id":"v1","title":"V1","global_vault":false}]}`)

	t.Setenv("ZENNOTES_GLOBAL_VAULT_PATH", globalVaultRoot)
	static := fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>shell</body></html>")}}
	s, err := NewMultiProject(static, config.Config{
		MultiProject:          true,
		ProjectsFile:          regPath,
		GlobalVaultPath:       globalVaultRoot,
		ExtensionsGlobalRoots: []string{globalExtRoot},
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

	res := multiRequest(t, http.DefaultClient, "GET", ts.URL+"/api/ext", "", true)
	body := expectMultiStatus(t, res, 200)
	var list struct {
		Extensions []extension `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	byName := map[string]extension{}
	for _, e := range list.Extensions {
		byName[e.Name] = e
	}
	pa, ok := byName["project-admin"]
	if !ok || pa.Error != nil {
		t.Fatalf("expected valid project-admin in global extensions, got %+v", byName)
	}
	if len(pa.Views) != 1 || pa.Views[0].ID != "git" {
		t.Fatalf("expected only git view in global mode, got %+v", pa.Views)
	}
	if _, ok := byName["hidden-gv"]; ok {
		t.Fatalf("expected extension with all views hidden to be omitted, got %+v", byName["hidden-gv"])
	}
	if bad := byName["bad-null-gv"]; bad.Error == nil || !strings.Contains(*bad.Error, "invalid view global_vault") {
		t.Fatalf("expected null view global_vault error, got %+v", bad)
	}
	if bad := byName["bad-single-gv"]; bad.Error == nil || !strings.Contains(*bad.Error, "view global_vault is only allowed for project scope") {
		t.Fatalf("expected singleton view global_vault error, got %+v", bad)
	}
}

func TestExtensionsHomeCardsValidation(t *testing.T) {
	global := t.TempDir()
	mk := func(name, manifest string) {
		pkg := filepath.Join(global, name)
		extWrite(t, filepath.Join(pkg, "web/extension.json"), manifest)
		extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({views:{}})")
	}
	mk("ok-gv", `{"schema":1,"scope":"project","global_vault":true,"title":"OK","module":"main.mjs","views":[{"id":"board","title":"Board"}],"home_cards":[{"id":"summary_1","title":"Summary","workspaces":["global","project"],"size":"md","order":10,"default_visible":true,"target_view":"board"}]}`)
	mk("bad-unknown", `{"schema":1,"title":"U","module":"main.mjs","views":[{"id":"board","title":"Board"}],"home_cards":[{"id":"c1","title":"C","workspaces":["project"],"target_view":"board","extra":1}]}`)
	mk("bad-null", `{"schema":1,"title":"N","module":"main.mjs","views":[{"id":"board","title":"Board"}],"home_cards":null}`)
	mk("bad-singleton-proj", `{"schema":1,"scope":"singleton","title":"S","module":"main.mjs","views":[{"id":"board","title":"Board"}],"home_cards":[{"id":"c1","title":"C","workspaces":["project"],"target_view":"board"}]}`)
	mk("bad-proj-global", `{"schema":1,"scope":"project","title":"P","module":"main.mjs","views":[{"id":"board","title":"Board"}],"home_cards":[{"id":"c1","title":"C","workspaces":["global"],"target_view":"board"}]}`)
	mk("bad-target", `{"schema":1,"title":"T","module":"main.mjs","views":[{"id":"board","title":"Board"}],"home_cards":[{"id":"c1","title":"C","workspaces":["project"],"target_view":"missing"}]}`)
	mk("bad-size", `{"schema":1,"title":"Z","module":"main.mjs","views":[{"id":"board","title":"Board"}],"home_cards":[{"id":"c1","title":"C","workspaces":["project"],"size":"xl","target_view":"board"}]}`)

	got := discoverExtensionRoot(global, "global", "")
	if e := got["ok-gv"]; e.Error != nil || len(e.HomeCards) != 1 || e.HomeCards[0].ID != "summary_1" || e.HomeCards[0].TargetView != "board" {
		t.Fatalf("expected valid home_cards passthrough, got %+v", e)
	}
	if e := got["bad-unknown"]; e.Error == nil {
		t.Fatalf("expected unknown home_card field error, got %+v", e)
	}
	if e := got["bad-null"]; e.Error == nil {
		t.Fatalf("expected null home_cards error, got %+v", e)
	}
	if e := got["bad-singleton-proj"]; e.Error == nil || !strings.Contains(*e.Error, "singleton home_cards cannot target project workspace") {
		t.Fatalf("expected singleton->project rejection, got %+v", e)
	}
	if e := got["bad-proj-global"]; e.Error == nil || !strings.Contains(*e.Error, "project home_cards without global_vault cannot target global workspace") {
		t.Fatalf("expected project(no global_vault)->global rejection, got %+v", e)
	}
	if e := got["bad-target"]; e.Error == nil || !strings.Contains(*e.Error, "target_view") {
		t.Fatalf("expected target_view validation error, got %+v", e)
	}
	if e := got["bad-size"]; e.Error == nil || !strings.Contains(*e.Error, "home_card size") {
		t.Fatalf("expected size validation error, got %+v", e)
	}
}

func TestExtensionsCreateItemsValidation(t *testing.T) {
	global := t.TempDir()
	mk := func(name, manifest string) {
		pkg := filepath.Join(global, name)
		extWrite(t, filepath.Join(pkg, "web/extension.json"), manifest)
		extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({views:{}})")
	}
	mk("ok-defaults", `{"schema":1,"title":"Def","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"new-item","title":"Item","workspaces":["project"],"action":{"kind":"open_view","view":"board","query":{"create":"1"}}}]}`)
	mk("ok-full", `{"schema":1,"scope":"project","global_vault":true,"title":"Full","module":"main.mjs","views":[{"id":"board","title":"Board"},{"id":"files","title":"Files","global_vault":false}],"create_items":[{"id":"new-board","title":"Board Item","title_i18n":{"zh-CN":"看板项"},"description":"desc","description_i18n":{"zh-CN":"说明"},"group":"automation","icon":"board","workspaces":["global","project"],"order":20,"when":"git_repo","action":{"kind":"open_view","view":"board","query":{"create":"1"}}},{"id":"new-draft","title":"Draft","workspaces":["project"],"action":{"kind":"chat_draft","prompt":"Create item","require_primary_checkout":true,"view":"files","query":{"create":"file"}}}]}`)
	mk("ok-singleton", `{"schema":1,"scope":"singleton","title":"Sing","module":"main.mjs","views":[{"id":"home","title":"Home"}],"create_items":[{"id":"sched","title":"Schedule","group":"collaboration","workspaces":["global"],"when":"always","action":{"kind":"chat_draft","prompt":"Draft"}}],"home_cards":[]}`)
	mk("ok-empty", `{"schema":1,"title":"Empty","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[]}`)
	mk("bad-null", `{"schema":1,"title":"N","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":null}`)
	mk("bad-unknown", `{"schema":1,"title":"U","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"extra":1,"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-id", `{"schema":1,"title":"ID","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"Bad_ID","title":"C","workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-dup-id", `{"schema":1,"title":"Dup","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"A","workspaces":["project"],"action":{"kind":"open_view","view":"board"}},{"id":"c1","title":"B","workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-group", `{"schema":1,"title":"G","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","group":"misc","workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-icon", `{"schema":1,"title":"I","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","icon":"missing","workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-order", `{"schema":1,"title":"O","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","order":10001,"workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-when", `{"schema":1,"title":"W","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","when":"never","workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-ws-dup", `{"schema":1,"title":"WD","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project","project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-singleton-proj", `{"schema":1,"scope":"singleton","title":"S","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-proj-global", `{"schema":1,"scope":"project","title":"P","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["global"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-gv-view-false", `{"schema":1,"scope":"project","global_vault":true,"title":"GV","module":"main.mjs","views":[{"id":"files","title":"Files","global_vault":false}],"create_items":[{"id":"c1","title":"C","workspaces":["global"],"action":{"kind":"open_view","view":"files"}}]}`)
	mk("bad-gv-draft-false", `{"schema":1,"scope":"project","global_vault":true,"title":"GVD","module":"main.mjs","views":[{"id":"files","title":"Files","global_vault":false}],"create_items":[{"id":"c1","title":"C","workspaces":["global","project"],"action":{"kind":"chat_draft","prompt":"x","view":"files"}}]}`)
	mk("bad-action-view", `{"schema":1,"title":"V","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"action":{"kind":"open_view","view":"missing"}}]}`)
	mk("bad-action-prompt", `{"schema":1,"title":"Pr","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"action":{"kind":"chat_draft","prompt":"  "}}]}`)
	mk("bad-action-query-null", `{"schema":1,"title":"Q","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"action":{"kind":"open_view","view":"board","query":{"a":null}}}]}`)
	mk("bad-action-query-no-view", `{"schema":1,"title":"QV","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"action":{"kind":"chat_draft","prompt":"hi","query":{"a":"1"}}}]}`)
	mk("bad-open-view-prompt", `{"schema":1,"title":"OP","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"action":{"kind":"open_view","view":"board","prompt":"nope"}}]}`)
	mk("bad-action-kind", `{"schema":1,"title":"K","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","workspaces":["project"],"action":{"kind":"shell","view":"board"}}]}`)
	mk("bad-desc-null", `{"schema":1,"title":"DN","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","description":null,"workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-desc-i18n", `{"schema":1,"title":"DI","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"c1","title":"C","description_i18n":{"zh-CN":""},"workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)
	mk("bad-long-id", `{"schema":1,"title":"LID","module":"main.mjs","views":[{"id":"board","title":"Board"}],"create_items":[{"id":"`+strings.Repeat("a", 65)+`","title":"C","workspaces":["project"],"action":{"kind":"open_view","view":"board"}}]}`)

	got := discoverExtensionRoot(global, "global", "")
	if e := got["ok-defaults"]; e.Error != nil || len(e.CreateItems) != 1 || e.CreateItems[0].Group != "domain" || e.CreateItems[0].When != "writable" || e.CreateItems[0].Order == nil || *e.CreateItems[0].Order != 1000 {
		t.Fatalf("expected valid defaults on create_items, got %+v", e)
	}
	if e := got["ok-full"]; e.Error != nil || len(e.CreateItems) != 2 || e.CreateItems[0].Group != "automation" || e.CreateItems[0].Icon != "board" || *e.CreateItems[0].Order != 20 || e.CreateItems[0].When != "git_repo" || e.CreateItems[1].Action.Kind != "chat_draft" || e.CreateItems[1].Action.RequirePrimaryCheckout == nil || !*e.CreateItems[1].Action.RequirePrimaryCheckout {
		t.Fatalf("expected full valid create_items, got %+v", e)
	}
	if e := got["ok-singleton"]; e.Error != nil || len(e.CreateItems) != 1 || e.CreateItems[0].Action.Prompt != "Draft" {
		t.Fatalf("expected valid singleton create_items, got %+v", e)
	}
	if e := got["ok-empty"]; e.Error != nil || len(e.CreateItems) != 0 {
		t.Fatalf("expected valid empty create_items, got %+v", e)
	}
	expectErr := func(name, substr string) {
		t.Helper()
		e := got[name]
		if e.Error == nil || !strings.Contains(*e.Error, substr) {
			t.Fatalf("%s: expected error containing %q, got %+v", name, substr, e)
		}
	}
	expectErr("bad-null", "invalid create_items")
	expectErr("bad-unknown", "invalid manifest JSON or fields")
	expectErr("bad-id", "invalid or duplicate create_item")
	expectErr("bad-dup-id", "invalid or duplicate create_item")
	expectErr("bad-group", "invalid create_item group")
	expectErr("bad-icon", "create_item icon must match a declared view")
	expectErr("bad-order", "create_item order")
	expectErr("bad-when", "invalid create_item when")
	expectErr("bad-ws-dup", "duplicate create_item workspace")
	expectErr("bad-singleton-proj", "singleton create_items cannot target project workspace")
	expectErr("bad-proj-global", "project create_items without global_vault cannot target global workspace")
	expectErr("bad-gv-view-false", "global_vault=false")
	expectErr("bad-gv-draft-false", "global_vault=false")
	expectErr("bad-action-view", "action view must match a declared view")
	expectErr("bad-action-prompt", "invalid create_item action prompt")
	expectErr("bad-action-query-null", "invalid create_item action query")
	expectErr("bad-action-query-no-view", "query requires view")
	expectErr("bad-open-view-prompt", "invalid create_item action fields")
	expectErr("bad-action-kind", "invalid create_item action kind")
	expectErr("bad-desc-null", "invalid create_item description")
	expectErr("bad-desc-i18n", "invalid create_item description_i18n")
	expectErr("bad-long-id", "invalid or duplicate create_item")
}

func TestExtensionsSettingsManifestValidationAndListing(t *testing.T) {
	_, ts, projRoot, global := extServer(t, "", "")
	writeExt := func(root, name, manifest string) {
		pkg := filepath.Join(root, name)
		extWrite(t, filepath.Join(pkg, "web/extension.json"), manifest)
		extWrite(t, filepath.Join(pkg, "web/main.mjs"), "export const activate = () => ({views:{}})")
	}

	validFull := `{
		"schema": 1,
		"title": "Radar",
		"module": "main.mjs",
		"views": [{"id": "board", "title": "Board"}],
		"settings": {
			"custom": true,
			"groups": [
				{"id": "views", "title": "Views", "title_i18n": {"zh-CN": "视图"}, "description": "View prefs", "description_i18n": {"zh-CN": "视图偏好"}}
			],
			"fields": [
				{"key": "enabled", "group": "views", "type": "boolean", "title": "Enabled", "default": true},
				{"key": "leadsView", "group": "views", "type": "select", "control": "segmented", "title": "Leads View", "default": "list", "options": [{"value": "list", "label": "List", "label_i18n": {"zh-CN": "列表"}}, {"value": "card", "label": "Card"}]},
				{"key": "ratio", "group": "views", "type": "number", "title": "Ratio", "default": 1.5, "min": 0.5, "max": 3.0, "step": 0.5},
				{"key": "leadsCardSize", "group": "views", "type": "range", "title": "Width", "default": 340, "min": 260, "max": 560, "step": 20, "unit": "px", "integer": true},
				{"key": "prefix", "type": "string", "title": "Prefix", "default": "sr", "max_length": 16, "placeholder": "sr"},
				{"key": "notes", "type": "text", "title": "Notes", "default": "", "max_length": 200, "placeholder_i18n": {"zh-CN": "备注"}},
				{"key": "layout", "type": "json", "title": "Layout", "hidden": true, "scope": "global", "default": {"cols": [1, 2]}}
			]
		}
	}`
	writeExt(projRoot, "ok-full", validFull)
	writeExt(projRoot, "ok-empty", `{"schema":1,"title":"Empty","module":"main.mjs","views":[{"id":"board","title":"Board"}],"settings":{}}`)
	writeExt(projRoot, "ok-custom-only", `{"schema":1,"title":"Custom","module":"main.mjs","views":[{"id":"board","title":"Board"}],"settings":{"custom":true}}`)
	writeExt(global, "ok-singleton", `{"schema":1,"scope":"singleton","title":"S","module":"main.mjs","views":[{"id":"board","title":"Board"}],"settings":{"fields":[{"key":"flag","type":"boolean","title":"F","default":false}]}}`)

	// Verify GET /api/ext exposes settings and sets default scopes.
	list := extList(t, ts.URL+"/api/ext")
	byName := map[string]extension{}
	for _, e := range list {
		byName[e.Name] = e
	}
	full := byName["ok-full"]
	if full.Error != nil || full.Settings == nil || full.Settings.Custom == nil || !*full.Settings.Custom || len(full.Settings.Groups) != 1 || len(full.Settings.Fields) != 7 {
		t.Fatalf("expected valid full settings from /api/ext, got %+v", full)
	}
	if full.Settings.Fields[0].Scope != "both" || full.Settings.Fields[6].Scope != "global" {
		t.Fatalf("unexpected default/explicit scopes: %+v / %+v", full.Settings.Fields[0], full.Settings.Fields[6])
	}
	if empty := byName["ok-empty"]; empty.Error != nil || empty.Settings == nil {
		t.Fatalf("expected valid empty settings, got %+v", empty)
	}
	if cust := byName["ok-custom-only"]; cust.Error != nil || cust.Settings == nil || cust.Settings.Custom == nil || !*cust.Settings.Custom {
		t.Fatalf("expected valid custom-only settings, got %+v", cust)
	}

	// Verify singleton extension defaults omitted field scope to global and rejects both/project.
	sPkg := filepath.Join(global, "ok-singleton")
	if se := readExtension("ok-singleton", "global", sPkg, ""); se.Error != nil || se.Settings == nil || se.Settings.Fields[0].Scope != "global" {
		t.Fatalf("expected singleton field scope defaulted to global, got %+v", se)
	}

	// Build 65 fields to test the 64-field ceiling.
	many := make([]string, 65)
	for i := range many {
		many[i] = fmt.Sprintf(`{"key":"f_%d","type":"boolean","title":"F","default":false}`, i)
	}
	manyJSON := strings.Join(many, ",")

	invalidCases := []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{"null-settings", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":null}`, "invalid settings"},
		{"unknown-settings-key", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"extra":1}}`, "invalid manifest JSON or fields"},
		{"null-custom", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"custom":null}}`, "invalid settings custom"},
		{"null-group-entry", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"groups":[null]}}`, "invalid settings group fields"},
		{"bad-group-id", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"groups":[{"id":"BAD","title":"G"}]}}`, "invalid or duplicate settings group"},
		{"dup-group-id", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"groups":[{"id":"g1","title":"G1"},{"id":"g1","title":"G2"}]}}`, "invalid or duplicate settings group"},
		{"null-field-entry", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[null]}}`, "invalid settings field"},
		{"too-many-fields", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[` + manyJSON + `]}}`, "exceed maximum of 64"},
		{"bad-key", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"bad-key","type":"boolean","title":"B","default":false}]}}`, "invalid or duplicate settings field"},
		{"dup-key", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B","default":false},{"key":"k","type":"boolean","title":"B2","default":true}]}}`, "invalid or duplicate settings field"},
		{"missing-group", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","group":"nope","type":"boolean","title":"B","default":false}]}}`, "must match a declared group"},
		{"unknown-type-key", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B","default":false,"min":0}]}}`, "invalid settings field keys"},
		{"null-default", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B","default":null}]}}`, "invalid settings field default"},
		{"missing-default", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B"}]}}`, "default is required"},
		{"bool-bad-default", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B","default":"true"}]}}`, "boolean default"},
		{"select-bad-control", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"select","control":"radio","title":"S","default":"a","options":[{"value":"a","label":"A"}]}]}}`, "invalid settings select control"},
		{"select-no-options", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"select","title":"S","default":"a"}]}}`, "options are required"},
		{"select-dup-option", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"select","title":"S","default":"a","options":[{"value":"a","label":"A"},{"value":"a","label":"B"}]}]}}`, "invalid or duplicate settings select option"},
		{"select-bad-default", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"select","title":"S","default":"z","options":[{"value":"a","label":"A"}]}]}}`, "must match an option value"},
		{"range-min-gt-max", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"range","title":"R","default":5,"min":10,"max":2}]}}`, "strictly less than max"},
		{"range-min-eq-max", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"range","title":"R","default":5,"min":5,"max":5}]}}`, "strictly less than max"},
		{"range-bad-step", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"range","title":"R","default":5,"min":0,"max":10,"step":0}]}}`, "step must be positive"},
		{"range-below-min", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"range","title":"R","default":1,"min":5,"max":10}]}}`, ">= min"},
		{"range-above-max", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"range","title":"R","default":12,"min":5,"max":10}]}}`, "<= max"},
		{"number-min-gt-max", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"number","title":"N","default":5,"min":10,"max":2}]}}`, "min must not exceed max"},
		{"number-integer-min", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"number","title":"N","default":2,"min":1.5,"integer":true}]}}`, "min must be a whole number"},
		{"number-integer-max", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"number","title":"N","default":2,"max":10.5,"integer":true}]}}`, "max must be a whole number"},
		{"range-integer-step", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"range","title":"R","default":4,"min":0,"max":10,"step":0.5,"integer":true}]}}`, "step must be a whole number"},
		{"number-non-integer", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"number","title":"N","default":1.5,"integer":true}]}}`, "whole number"},
		{"number-string-default", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"number","title":"N","default":"1"}]}}`, "finite number"},
		{"string-bad-max-len", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"string","title":"S","default":"","max_length":0}]}}`, "max_length must be positive"},
		{"string-over-max-len", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"string","title":"S","default":"abcdef","max_length":5}]}}`, "exceeds max_length"},
		{"json-primitive", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"json","title":"J","default":"str"}]}}`, "object or array"},
		{"json-too-large", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"json","title":"J","default":{"a":"` + strings.Repeat("x", 4200) + `"}}]}}`, "4 KiB limit"},
		{"singleton-both", `{"schema":1,"scope":"singleton","title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B","scope":"both","default":false}]}}`, "only allow global scope"},
		{"singleton-project", `{"schema":1,"scope":"singleton","title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B","scope":"project","default":false}]}}`, "only allow global scope"},
		{"bad-field-scope", `{"schema":1,"title":"X","module":"main.mjs","views":[{"id":"v","title":"V"}],"settings":{"fields":[{"key":"k","type":"boolean","title":"B","scope":"invalid","default":false}]}}`, "invalid settings field scope"},
	}

	tmp := t.TempDir()
	for _, tc := range invalidCases {
		writeExt(tmp, tc.name, tc.manifest)
		got := readExtension(tc.name, "project", filepath.Join(tmp, tc.name), "")
		if got.Error == nil || !strings.Contains(*got.Error, tc.wantErr) {
			t.Errorf("%s: expected error containing %q, got %+v", tc.name, tc.wantErr, got)
		}
	}
}
