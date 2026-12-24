package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Fixtures stand in for legitimate Neovim startup publication. Production Web
// code never creates this file or reads requested _meta.yaml modes.
func extAppliedPolicyMode(t *testing.T, project string, defaultMode string, names ...string) {
	t.Helper()
	sorted := append([]string{}, names...)
	sort.Strings(sorted)
	disabled := []string{}
	enabled := []string{}
	if defaultMode == "disabled" {
		enabled = sorted
	} else {
		disabled = sorted
	}
	value := map[string]any{
		"version":      2,
		"project_root": project,
		"default":      defaultMode,
		"disabled":     disabled,
		"enabled":      enabled,
		"generation":   map[string]any{"id": strings.Repeat("a", 64), "started_at": time.Now().UnixMicro()},
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(project, ".maxa/tmp/ability-policy.json")
	extWrite(t, path+".new", string(raw))
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func extAppliedPolicy(t *testing.T, project string, disabled ...string) {
	t.Helper()
	extAppliedPolicyMode(t, project, "enabled", disabled...)
}

func TestExtensionAppliedPolicySnapshot(t *testing.T) {
	project := t.TempDir()
	if _, err := readAppliedAbilityPolicy(project); !errors.Is(err, errExtensionPolicy) {
		t.Fatal("missing snapshot granted permission", err)
	}
	if _, err := os.Stat(filepath.Join(project, ".maxa")); !os.IsNotExist(err) {
		t.Fatal("policy read created state", err)
	}
	extAppliedPolicy(t, project, "alpha", "beta")
	path := filepath.Join(project, ".maxa/tmp/ability-policy.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	valid := string(raw)
	policy, err := readAppliedAbilityPolicy(project)
	if err != nil || !policy.prohibits("alpha") || policy.prohibits("other") {
		t.Fatal(policy, err)
	}
	// Real Lua encoders may print microseconds using scientific notation.
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["generation"].(map[string]any)["started_at"] = json.RawMessage("1.794900123456789e+15")
	exponent, _ := json.Marshal(fields)
	extWrite(t, path, string(exponent))
	if _, err := readAppliedAbilityPolicy(project); err != nil {
		t.Fatal("Lua exponent timestamp rejected", err)
	}
	// Whitelist mode (default: disabled): only listed names are permitted; empty enabled prohibits all.
	extAppliedPolicyMode(t, project, "disabled", "gamma")
	wlPolicy, err := readAppliedAbilityPolicy(project)
	if err != nil || wlPolicy.prohibits("gamma") || !wlPolicy.prohibits("alpha") {
		t.Fatal("whitelist snapshot evaluation failed", wlPolicy, err)
	}
	extAppliedPolicyMode(t, project, "disabled")
	emptyWL, err := readAppliedAbilityPolicy(project)
	if err != nil || !emptyWL.prohibits("gamma") || !emptyWL.prohibits("alpha") {
		t.Fatal("empty whitelist must prohibit all extensions", emptyWL, err)
	}
	for _, replacement := range []struct{ from, to string }{
		{`"version":2`, `"version":1`},
		{`"default":"enabled"`, `"default":"other"`},
		{`"enabled":[]`, `"enabled":["gamma"]`},
		{`["alpha","beta"]`, `null`},
		{`["alpha","beta"]`, `["beta","alpha"]`},
		{`["alpha","beta"]`, `["alpha","alpha"]`},
		{`["alpha","beta"]`, `["bad/name"]`},
		{project, project + "/."},
	} {
		extWrite(t, path, strings.Replace(valid, replacement.from, replacement.to, 1))
		if _, err := readAppliedAbilityPolicy(project); !errors.Is(err, errExtensionPolicy) {
			t.Fatalf("accepted invalid snapshot %s: %v", replacement.to, err)
		}
	}
	for _, started := range []json.RawMessage{json.RawMessage(`"123"`), json.RawMessage(`null`), json.RawMessage(`1.5`), json.RawMessage(`-1`)} {
		fields["generation"].(map[string]any)["started_at"] = started
		invalid, _ := json.Marshal(fields)
		extWrite(t, path, string(invalid))
		if _, err := readAppliedAbilityPolicy(project); !errors.Is(err, errExtensionPolicy) {
			t.Fatalf("accepted invalid generation %s: %v", started, err)
		}
	}
	extWrite(t, path, valid+" {}")
	if _, err := readAppliedAbilityPolicy(project); !errors.Is(err, errExtensionPolicy) {
		t.Fatal("accepted extra JSON document", err)
	}
}

func TestExtensionAppliedPolicyLegacySymlink(t *testing.T) {
	s, ts, _, global := extServer(t, "", "")
	extPackage(t, global, "demo", "Global", "")
	root := s.currentVault().Root()
	moved := filepath.Join(filepath.Dir(root), "moved-vault")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, root); err != nil {
		t.Fatal(err)
	}
	expectMultiStatus(t, extGet(t, ts.URL+"/api/ext"), 503)
	expectMultiStatus(t, extGet(t, ts.URL+"/api/ext/demo/web/main.mjs"), 503)
}

func TestExtensionAppliedPolicyProjectEntrancesAndRetirement(t *testing.T) {
	s, ts, local, global := extServer(t, "", "")
	project := filepath.Dir(filepath.Dir(local))
	pkg := extPackage(t, local, "demo", "Project", "healthy")
	fallback := extPackage(t, global, "demo", "Must not fall back", "healthy")
	extPackage(t, global, "other", "Other", "")
	manifest := filepath.Join(pkg, "web/extension.json")
	original, _ := os.ReadFile(manifest)
	base := ts.URL + "/api/ext/demo/"
	expectMultiStatus(t, extGet(t, base+"svc/inspect"), 200)
	selected, err := s.selectedExtension("demo")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, "GET", base+"svc/stream", nil)
	stream, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	if line, err := reader.ReadString('\n'); line != "data: ready\n" || err != nil {
		t.Fatal(line, err)
	}
	ws, _, err := websocket.Dial(ctx, strings.Replace(base, "http:", "ws:", 1)+"svc/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageText, []byte("ready")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.Read(ctx); err != nil {
		t.Fatal(err)
	}
	finiteReq, _ := http.NewRequestWithContext(ctx, "GET", base+"svc/finite", nil)
	finite, err := http.DefaultClient.Do(finiteReq)
	if err != nil {
		t.Fatal(err)
	}
	defer finite.Body.Close()
	defer extWrite(t, filepath.Join(pkg, "finish-finite"), "done")
	finiteReader := bufio.NewReader(finite.Body)
	if _, err := finiteReader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	s.extensions.mu.Lock()
	slot := s.extensions.slots[project+"\x00demo"]
	s.extensions.mu.Unlock()
	slot.mu.Lock()
	process := slot.process
	slot.mu.Unlock()
	// Requested edits alone do not change the applied policy.
	extWrite(t, filepath.Join(project, ".maxa/_meta.yaml"), "abilities: {disabled: [demo]}\n")
	expectMultiStatus(t, extGet(t, base+"web/main.mjs"), 200)
	extAppliedPolicy(t, project, "demo")
	// No discovery/HTTP traffic is needed to revoke already accepted streams.
	streamDone := make(chan error, 1)
	go func() { _, err := io.ReadAll(reader); streamDone <- err }()
	select {
	case <-streamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("applied prohibition did not close SSE without new requests")
	}
	wsCtx, wsCancel := context.WithTimeout(ctx, time.Second)
	defer wsCancel()
	if _, _, err := ws.Read(wsCtx); err == nil || wsCtx.Err() != nil {
		t.Fatal("applied prohibition did not close upgraded WebSocket", err)
	}
	if !processLive(process) {
		t.Fatal("accepted finite operation was killed instead of drained")
	}
	extWrite(t, manifest, "malformed prohibited manifest")
	for _, e := range extList(t, ts.URL+"/api/ext") {
		if e.Name == "demo" {
			t.Fatal("prohibited package/error/fallback appeared", e)
		}
	}
	for _, route := range []string{"web/main.mjs", "web/style.css", "web/extension.json", "svc/inspect"} {
		expectMultiStatus(t, extGet(t, base+route), 404)
	}
	request, _ = http.NewRequest("POST", base+"svc/inspect", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	expectMultiStatus(t, response, 404)
	if _, _, err := s.extensions.acquire(ctx, selected); !errors.Is(err, errExtensionProhibited) {
		t.Fatal("stale selection bypassed policy before acquisition", err)
	}
	_, handshake, err := websocket.Dial(ctx, strings.Replace(base, "http:", "ws:", 1)+"svc/ws", nil)
	if err == nil || handshake == nil || handshake.StatusCode != 404 {
		t.Fatal("new WebSocket bypassed prohibition", handshake, err)
	}
	handshake.Body.Close()
	if extStarts(t, pkg) != 1 || extStarts(t, fallback) != 0 {
		t.Fatal("prohibited first start/restart or source fallback")
	}
	extWrite(t, filepath.Join(project, ".maxa/_meta.yaml"), "abilities: {}\n")
	// A new Web supervisor still consumes the old applied prohibition.
	second := New(s.currentVault(), nil, nil, s.currentConfig())
	webOnly := httptest.NewServer(second.Router())
	expectMultiStatus(t, extGet(t, webOnly.URL+"/api/ext/demo/svc/inspect"), 404)
	second.Close()
	webOnly.Close()
	extWrite(t, filepath.Join(pkg, "finish-finite"), "done")
	if body, err := io.ReadAll(finiteReader); err != nil || !strings.Contains(string(body), `"finished":true`) {
		t.Fatal("accepted finite result lost", string(body), err)
	}
	select {
	case <-process.done:
	case <-time.After(2 * time.Second):
		t.Fatal("owned process not retired after draining")
	}
	extWrite(t, manifest, string(original))
	extAppliedPolicy(t, project)
	expectMultiStatus(t, extGet(t, base+"svc/inspect"), 200)
	if extStarts(t, pkg) != 2 {
		t.Fatal("fresh applied activation did not resume on-demand start")
	}
}

func TestExtensionAppliedPolicyOwnershipAndMissingSnapshot(t *testing.T) {
	s, ts, reg, path, global := multiProjectFixture(t, "")
	mother, visitor := reg.Projects[0].ProjectRoot, reg.Projects[1].ProjectRoot
	owned := extPackage(t, filepath.Join(mother, ".maxa/abilities"), "owned", "Mother", "healthy")
	setExtensionScope(t, owned, "singleton")
	local := extPackage(t, filepath.Join(visitor, ".maxa/abilities"), "owned", "Visitor", "healthy")
	regular := extPackage(t, global, "regular", "Regular", "healthy")
	console := extPackage(t, global, "console", "Ownerless", "healthy")
	raw, _ := os.ReadFile(filepath.Join(console, "web/extension.json"))
	extWrite(t, filepath.Join(console, "web/extension.json"), strings.ReplaceAll(string(raw), "{project_root}", "-"))
	setExtensionScope(t, console, "singleton")
	reg.MotherProjectID, reg.SingletonExports = "alpha", []string{"owned"}
	saveTestRegistry(t, path, reg)
	request := func(route string) *http.Response {
		return multiRequest(t, http.DefaultClient, "GET", ts.URL+route, "", true)
	}
	expectMultiStatus(t, request("/api/ext/owned/svc/inspect"), 200)
	expectMultiStatus(t, request("/p/beta/api/ext/owned/svc/inspect"), 200)
	expectMultiStatus(t, request("/p/alpha/api/ext/regular/svc/inspect"), 200)
	expectMultiStatus(t, request("/p/beta/api/ext/regular/svc/inspect"), 200)
	extAppliedPolicy(t, visitor, "console", "owned")
	expectMultiStatus(t, request("/p/beta/api/ext/owned/svc/inspect"), 404)
	expectMultiStatus(t, request("/api/ext/owned/svc/inspect"), 200) // fixed mother, not visitor
	expectMultiStatus(t, request("/api/ext/console/svc/inspect"), 200)
	extAppliedPolicy(t, mother, "owned", "regular")
	// Neither a conflicting global source nor malformed mother code may leak.
	extPackage(t, global, "owned", "Forbidden fallback", "healthy")
	extWrite(t, filepath.Join(owned, "web/extension.json"), "malformed")
	body := expectMultiStatus(t, request("/api/ext"), 200)
	if strings.Contains(body, `"name":"owned"`) || !strings.Contains(body, `"name":"console"`) {
		t.Fatal(body)
	}
	for _, route := range []string{"/api/ext/owned/web/main.mjs", "/api/ext/owned/svc/inspect", "/p/alpha/api/ext/owned/web/main.mjs", "/p/alpha/api/ext/regular/svc/inspect"} {
		expectMultiStatus(t, request(route), 404)
	}
	expectMultiStatus(t, request("/p/beta/api/ext/regular/svc/inspect"), 200)
	if extStarts(t, regular) != 2 || extStarts(t, owned) != 1 || extStarts(t, local) != 1 {
		t.Fatal("project prohibition affected independent instance/start counts")
	}
	policyPath := filepath.Join(mother, ".maxa/tmp/ability-policy.json")
	if err := os.Remove(policyPath); err != nil {
		t.Fatal(err)
	}
	body = expectMultiStatus(t, request("/p/alpha/api/ext"), 503)
	if !strings.Contains(body, "applied Ability policy unavailable") {
		t.Fatal(body)
	}
	expectMultiStatus(t, request("/p/alpha/api/ext/regular/web/main.mjs"), 503)
	body = expectMultiStatus(t, request("/api/ext"), 200)
	if !strings.Contains(body, `"errors"`) || !strings.Contains(body, `"name":"console"`) || strings.Contains(body, `"name":"owned"`) {
		t.Fatal("policy error must be explicit without hiding unrelated singletons", body)
	}
	expectMultiStatus(t, request("/api/ext/owned/svc/inspect"), 503)
	expectMultiStatus(t, request("/api/ext/console/svc/inspect"), 200)
	expectMultiStatus(t, request("/p/beta/api/ext/regular/svc/inspect"), 200)
	if _, err := os.Stat(policyPath); !os.IsNotExist(err) {
		t.Fatal("Web discovery recreated the missing policy", err)
	}
	_ = s
}
