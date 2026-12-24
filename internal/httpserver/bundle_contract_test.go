package httpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/ZenNotes/znserver/internal/watcher"
)

func bundleVector(t *testing.T, name string) bundleObject {
	t.Helper()
	data, e := os.ReadFile(filepath.Join("..", "..", "testdata", "bundles", name))
	if e != nil {
		t.Fatal(e)
	}
	m, e := bundleJSON(data)
	if e != nil {
		t.Fatal(e)
	}
	return m
}
func bundleExpand(v any, constants bundleObject) any {
	switch v := v.(type) {
	case map[string]any:
		if n, ok := v["$const"]; ok {
			return constants[bundleString(n)]
		}
		if n, ok := v["$repeat"].([]any); ok {
			return strings.Repeat(bundleString(n[0]), int(bundleInt(n[1])))
		}
		if n, ok := v["$items"]; ok {
			a := []any{}
			for i := 1; i <= int(bundleInt(n)); i++ {
				id := fmt.Sprintf("i%d", i)
				a = append(a, bundleObject{"id": id, "asset": id + ".wav", "sha256": strings.Repeat("0", 64)})
			}
			return a
		}
		out := bundleObject{}
		for k, a := range v {
			out[k] = bundleExpand(a, constants)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, a := range v {
			out[i] = bundleExpand(a, constants)
		}
		return out
	default:
		return v
	}
}
func bundleEncode(t *testing.T, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func bundleMaterialize(t *testing.T, root string, base, override bundleObject) {
	t.Helper()
	files := bundleObject{}
	for k, v := range base {
		files[k] = v
	}
	for k, v := range override {
		files[k] = v
	}
	for name, value := range files {
		if value == nil {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(name))
		if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
			t.Fatal(e)
		}
		var data []byte
		switch v := value.(type) {
		case string:
			data = []byte(v)
		case map[string]any:
			if link, ok := v["symlink"].(string); ok {
				if e := os.Symlink(link, p); e != nil {
					t.Skipf("symlink unavailable: %v", e)
				}
				continue
			}
			if raw, ok := v["raw_b64"].(string); ok {
				var e error
				data, e = base64.StdEncoding.DecodeString(raw)
				if e != nil {
					t.Fatal(e)
				}
			} else if padded, ok := v["pad_json"]; ok {
				data = bundleEncode(t, padded)
				data = append(data, bytes.Repeat([]byte{' '}, int(bundleInt(v["bytes"]))-len(data))...)
			} else {
				data = bundleEncode(t, v["json"])
			}
		default:
			t.Fatalf("unknown tree value %T", v)
		}
		if e := os.WriteFile(p, data, 0644); e != nil {
			t.Fatal(e)
		}
	}
}
func newBundleTestVault(t *testing.T, root string) *vault.Vault {
	t.Helper()
	v, e := vault.New(root, vault.Options{})
	if e != nil {
		t.Fatal(e)
	}
	return v
}
func bundleInvoke(h http.Handler, method, p string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://bundle.test"+p, bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}
func bundleDecodeResponse(t *testing.T, rr *httptest.ResponseRecorder) bundleObject {
	t.Helper()
	v, e := bundleJSON(rr.Body.Bytes())
	if e != nil {
		t.Fatalf("HTTP %d: %v (%s)", rr.Code, e, rr.Body)
	}
	return v
}
func bundleNoTimestamps(v any) {
	switch v := v.(type) {
	case []any:
		for _, i := range v {
			bundleNoTimestamps(i)
		}
	case map[string]any:
		delete(v, "at")
		for _, i := range v {
			bundleNoTimestamps(i)
		}
	}
}
func bundleWrite(t *testing.T, root, name string, b []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, b, 0644); e != nil {
		t.Fatal(e)
	}
}

func TestBundleManifestVectors(t *testing.T) {
	data := bundleVector(t, "manifest-vectors.json")
	base := data["fixture"].(map[string]any)["tree"].(map[string]any)
	for _, raw := range data["cases"].([]any) {
		c := bundleExpand(raw, nil).(map[string]any)
		t.Run(bundleString(c["name"]), func(t *testing.T) {
			root := t.TempDir()
			override, _ := c["tree_overrides"].(map[string]any)
			bundleMaterialize(t, root, base, override)
			v := newBundleTestVault(t, root)
			id := bundleString(c["manifest"])
			b, code := loadBundle(v, id, true)
			want := c["expect"].(map[string]any)
			if got := b != nil || code != ""; got != want["recognized"] {
				t.Fatalf("recognized=%t; code=%q want %v", got, code, want)
			}
			if code != bundleString(want["error"]) || want["valid"] != nil && (b != nil) != want["valid"] {
				t.Fatalf("bundle=%v code=%q want %v", b != nil, code, want)
			}
			if exists, ok := want["items_exist"].(map[string]any); ok {
				for id, expected := range exists {
					if i := b.item(id); i == nil || (b.live(v, *i) != nil) != expected {
						t.Errorf("%s existence want %v", id, expected)
					}
				}
			}
		})
	}
}
func TestBundleDigestVectors(t *testing.T) {
	data := bundleVector(t, "scope-hash-vectors.json")
	for _, raw := range data["scope"].([]any) {
		c := raw.(map[string]any)
		t.Run(bundleString(c["name"]), func(t *testing.T) {
			var ids []string
			for _, id := range c["required_ids"].([]any) {
				ids = append(ids, bundleString(id))
			}
			canonical := bundleScopeCanonical(bundleString(c["purpose"]), ids)
			if canonical != c["canonical"] || bundleSHA([]byte(canonical)) != c["scopeHash"] {
				t.Fatalf("canonical=%q hash=%s", canonical, bundleSHA([]byte(canonical)))
			}
		})
	}
	for _, raw := range data["file_digests"].([]any) {
		c := raw.(map[string]any)
		t.Run(bundleString(c["name"]), func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "fixture")
			bundleWrite(t, filepath.Dir(p), filepath.Base(p), []byte(bundleString(c["utf8"])))
			f, e := os.Open(p)
			if e != nil {
				t.Fatal(e)
			}
			defer f.Close()
			sum, e := bundleFileSHA(f)
			if e != nil || sum != c["sha256"] || sum[:16] != c["sha16"] {
				t.Fatalf("digest=%q err=%v want %v", sum, e, c)
			}
		})
	}
	for _, raw := range data["manifest_version"].([]any) {
		c := raw.(map[string]any)
		t.Run(bundleString(c["name"]), func(t *testing.T) {
			root := t.TempDir()
			bundleWrite(t, root, "b/zenbundle.json", []byte(bundleString(c["zenbundle_json"])))
			b, code := loadBundle(newBundleTestVault(t, root), "b/zenbundle.json", true)
			if code != "" || b == nil || b.Version != c["manifestVersion"] {
				t.Fatalf("manifest=%v code=%s", b, code)
			}
			if data["no_review"].(map[string]any)["scopeHash"] != nil || b.Scope != nil {
				t.Fatal("no review must have nil scope")
			}
		})
	}
}

// Keep field names and requiredness aligned with both published schemas. The
// vector tests below exercise semantic constraints beyond JSON Schema.
func TestBundlePublishedSchemas(t *testing.T) {
	for _, c := range []struct {
		name               string
		required, optional string
	}{
		{"zenbundle.schema.json", "schema title items", "entry source review"}, {"review.schema.json", "v rev scope note items drafts", ""},
	} {
		s := bundleVector(t, c.name)
		p := s["properties"].(map[string]any)
		if len(p) != len(strings.Fields(c.required+" "+c.optional)) {
			t.Fatalf("%s properties drifted", c.name)
		}
		for _, k := range strings.Fields(c.required + " " + c.optional) {
			if _, ok := p[k]; !ok {
				t.Fatalf("%s missing %s", c.name, k)
			}
		}
		req := s["required"].([]any)
		m := bundleObject{}
		for _, k := range req {
			m[bundleString(k)] = true
		}
		if len(m) != len(strings.Fields(c.required)) || !bundleFields(m, c.required, "") {
			t.Fatalf("%s required drifted", c.name)
		}
	}
}

func TestBundleMutationVectors(t *testing.T) {
	data := bundleVector(t, "review-marks-vectors.json")
	data = bundleExpand(data, data["constants"].(map[string]any)).(map[string]any)
	base := data["fixture"].(map[string]any)["tree"].(map[string]any)
	defaults := data["defaults"].(map[string]any)["context"].(map[string]any)
	for _, route := range []string{"review", "marks"} {
		t.Run(route, func(t *testing.T) {
			for _, raw := range data[route].([]any) {
				c := raw.(map[string]any)
				t.Run(bundleString(c["name"]), func(t *testing.T) {
					root := t.TempDir()
					override, _ := c["tree_overrides"].(map[string]any)
					bundleMaterialize(t, root, base, override)
					const reviewPath = "r/.zenbundle/review.json"
					const logPath = "r/.zenbundle/log.jsonl"
					var before []byte
					if v := c["review_before"]; v != nil {
						m := v.(map[string]any)
						if raw, ok := m["raw"].(string); ok {
							before = []byte(raw)
						} else {
							before = bundleEncode(t, v)
						}
						bundleWrite(t, root, reviewPath, before)
					}
					cfg := config.Config{AuthToken: "fixture-token"}
					context, _ := c["context"].(map[string]any)
					if context["auth_mode"] == "noauth" {
						cfg.AuthToken = ""
					}
					watch := watcher.Disabled(root)
					t.Cleanup(watch.Close)
					s := New(newBundleTestVault(t, root), watch, nil, cfg)
					headers := map[string]string{}
					for k, v := range defaults["headers"].(map[string]any) {
						headers[k] = bundleString(v)
					}
					if overrides, ok := context["headers"].(map[string]any); ok {
						for k, v := range overrides {
							if v == nil {
								delete(headers, k)
							} else {
								headers[k] = bundleString(v)
							}
						}
					}
					if headers["Origin"] == "$self" {
						headers["Origin"] = "http://bundle.test"
					}
					if cfg.AuthToken != "" {
						credential := context["credential"]
						if credential == nil {
							credential = defaults["credential"]
						}
						if credential == "bearer" {
							headers["Authorization"] = "Bearer " + cfg.AuthToken
						} else {
							token, expiry, e := s.sessions.create()
							if e != nil {
								t.Fatal(e)
							}
							req := httptest.NewRequest("POST", "http://bundle.test/api/bundles/"+route, nil)
							headers["Cookie"] = s.sessionCookie(req, token, expiry).Name + "=" + token
						}
					}
					rr := bundleInvoke(s.Router(), "POST", "/api/bundles/"+route, bundleEncode(t, c["request"]), headers)
					got := bundleDecodeResponse(t, rr)
					want := c["expect"].(map[string]any)
					if int64(rr.Code) != bundleInt(want["status"]) {
						t.Fatalf("HTTP %d want %v: %s", rr.Code, want["status"], rr.Body)
					}
					after, _ := os.ReadFile(filepath.Join(root, reviewPath))
					audit, _ := os.ReadFile(filepath.Join(root, logPath))
					if want["store_unchanged"] == true && (!bytes.Equal(before, after) || len(audit) != 0) {
						t.Fatal("rejected or idempotent mutation wrote state")
					}
					if route == "marks" && len(audit) != 0 {
						t.Error("mark mutation appended audit")
					}
					if route == "review" && rr.Code == 200 && bytes.Count(audit, []byte{'\n'}) != 1 {
						t.Error("review mutation did not append exactly one audit line")
					}
					if rev, ok := want["review_rev"]; ok {
						m, e := bundleJSON(after)
						if len(after) == 0 && bundleInt(rev) == 0 {
							e = nil
							m = bundleObject{"rev": rev}
						}
						if e != nil || m["rev"] != rev {
							t.Fatalf("stored rev want %v: %s", rev, after)
						}
					}
					bundleNoTimestamps(want)
					bundleNoTimestamps(got)
					for _, k := range []string{"code", "error", "reason", "rev", "review", "item", "marksRev", "marks"} {
						if expected, ok := want[k]; ok && !reflect.DeepEqual(expected, got[k]) {
							t.Errorf("%s want %v got %v", k, expected, got[k])
						}
					}
				})
			}
		})
	}
}

func bundleWaitIndex(t *testing.T, handler http.Handler, accept func([]any) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		rr := bundleInvoke(handler, "GET", "/api/bundles", nil, nil)
		m := bundleDecodeResponse(t, rr)
		if m["status"] == "ready" && accept(m["bundles"].([]any)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("bundle index did not converge: %s", rr.Body)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func TestBundleWatcherVisibilityAndPrivateStore(t *testing.T) {
	root := t.TempDir()
	v := newBundleTestVault(t, root)
	w, e := watcher.Start(root)
	if e != nil {
		t.Fatal(e)
	}
	defer w.Close()
	s := New(v, w, nil, config.Config{})
	h := s.Router()
	expect := func(names ...string) func([]any) bool {
		return func(a []any) bool {
			if len(a) != len(names) {
				return false
			}
			for i, n := range names {
				if a[i].(map[string]any)["manifest"] != n {
					return false
				}
			}
			return true
		}
	}
	bundleWaitIndex(t, h, expect())
	bundleWrite(t, root, "other/x/zenbundle.json", basicBundleManifest())
	bundleWaitIndex(t, h, expect("other/x/zenbundle.json"))
	bundleWrite(t, root, "other/x/sub/zenbundle.json", basicBundleManifest())
	bundleWaitIndex(t, h, func(a []any) bool {
		return expect("other/x/sub/zenbundle.json", "other/x/zenbundle.json")(a) && a[0].(map[string]any)["error"] == "nested_bundle"
	})
	if e = os.Remove(filepath.Join(root, "other/x/zenbundle.json")); e != nil {
		t.Fatal(e)
	}
	bundleWaitIndex(t, h, func(a []any) bool {
		return expect("other/x/sub/zenbundle.json")(a) && a[0].(map[string]any)["valid"] == true
	})
	if e = os.Rename(filepath.Join(root, "other/x"), filepath.Join(root, "other/y")); e != nil {
		t.Fatal(e)
	}
	bundleWaitIndex(t, h, expect("other/y/sub/zenbundle.json"))
	events, unsubscribe := w.Subscribe()
	defer unsubscribe()
	bundleWrite(t, root, "other/y/sub/.zenbundle/review.json", []byte(`{}`))
	bundleWrite(t, root, "inbox/visible.md", []byte("event barrier"))
	timeout := time.After(2 * time.Second)
loop:
	for {
		select {
		case evt := <-events:
			if strings.Contains(evt.Path, ".zenbundle") {
				t.Fatal("private state event broadcast")
			}
			if strings.HasSuffix(evt.Path, "visible.md") {
				break loop
			}
		case <-timeout:
			t.Fatal("watcher event barrier not received")
		}
	}
	if e = os.Symlink(".zenbundle/review.json", filepath.Join(root, "other/y/sub/test.json")); e == nil {
		rr := bundleInvoke(h, "GET", "/api/assets/raw?path="+url.QueryEscape("other/y/sub/test.json"), nil, nil)
		if rr.Code != 404 {
			t.Errorf("private alias responded %d", rr.Code)
		}
	}
	rr := bundleInvoke(h, "GET", "/api/assets/raw?path="+url.QueryEscape("other/y/sub/.zenbundle/review.json"), nil, nil)
	if rr.Code != 404 {
		t.Errorf("private raw responded %d", rr.Code)
	}
	assets, e := v.ListAssets()
	if e != nil {
		t.Fatal(e)
	}
	for _, a := range assets {
		if strings.Contains(a.Path, ".zenbundle") || strings.HasSuffix(a.Path, "/test.json") {
			t.Errorf("private path in assets: %s", a.Path)
		}
	}
	if _, e = v.SetSettings(vault.VaultSettings{ExcludedPaths: []string{"other/**"}}); e != nil {
		t.Fatal(e)
	}
	bundleWaitIndex(t, h, expect())
	if _, e = v.SetSettings(vault.VaultSettings{}); e != nil {
		t.Fatal(e)
	}
	bundleWaitIndex(t, h, expect("other/y/sub/zenbundle.json"))
}

func basicBundleManifest() []byte {
	return []byte(`{"schema":"zennotes.bundle/v1","title":"Demo","entry":"index.html","items":[{"id":"a","asset":"a.wav","sha256":"` + strings.Repeat("0", 64) + `"}]}`)
}
