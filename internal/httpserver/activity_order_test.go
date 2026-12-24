package httpserver

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func activityRequest(t *testing.T, url, method, body, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, strings.TrimSpace(string(raw))
}

func TestActivityOrderReadOnlyAndDeprecatedWrites(t *testing.T) {
	const order = `["beta/main","alpha/main"]`
	cases := []struct{ name, input, wantGet string }{
		{"flow", "# project\nname: 'Keep  quoting' # name\nzennotes: # server\n  port: 7878 # port\n  activity_order: [old/main] # order\n", `{"order":["old/main"]}`},
		{"block", "zennotes:\n  port: 7878\n  activity_order:\n    - beta/main\n    - alpha/main # keep this comment\n  next: 9\n", `{"order":["beta/main","alpha/main"]}`},
		{"missing-key", "# header\nzennotes:\n  port: 7878 # stay\nother: yes\n", `{"order":[]}`},
		{"missing-mapping", "# header\nname: 'keep'\nother: yes\n", `{"order":[]}`},
		{"empty", "", `{"order":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ts, _, _ := extServer(t, "token", "/base")
			path := filepath.Join(s.currentVault().Root(), "_meta.yaml")
			extWrite(t, path, tc.input)
			if err := os.Chmod(path, 0640); err != nil {
				t.Fatal(err)
			}
			url := ts.URL + "/base/api/maxa/activity-order"
			for _, method := range []string{"PUT", "POST"} {
				req, err := http.NewRequest(method, url, strings.NewReader(`{"order":`+order+`}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer token")
				req.Header.Set("Content-Type", "application/json")
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				rawBody, _ := io.ReadAll(res.Body)
				res.Body.Close()
				body := strings.TrimSpace(string(rawBody))
				if res.StatusCode != 200 || body != `{"order":`+order+`,"deprecated":true}` || res.Header.Get("Deprecation") != "true" {
					t.Fatalf("%s %d dep=%q %s", method, res.StatusCode, res.Header.Get("Deprecation"), body)
				}
			}
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != tc.input {
				t.Fatalf("metadata dirtied by retired write path: %v\ngot %q\nwant %q", err, raw, tc.input)
			}
			info, _ := os.Stat(path)
			if info.Mode().Perm() != 0640 {
				t.Fatalf("mode %o", info.Mode().Perm())
			}
			status, body := activityRequest(t, url, "GET", "", "token")
			if status != 200 || body != tc.wantGet {
				t.Fatalf("GET %d %s, want %s", status, body, tc.wantGet)
			}
			if !s.currentVault().IsExcluded("_meta.yaml") {
				t.Fatal("metadata visible as an asset")
			}
		})
	}
}

func TestActivityOrderMissingValidationAndAuth(t *testing.T) {
	s, ts, _, _ := extServer(t, "token", "/zn")
	path := filepath.Join(s.currentVault().Root(), "_meta.yaml")
	url := ts.URL + "/zn/api/maxa/activity-order"
	if status, body := activityRequest(t, url, "GET", "", "token"); status != 200 || body != `{"order":[]}` {
		t.Fatal(status, body)
	}
	for _, method := range []string{"PUT", "POST"} {
		if status, body := activityRequest(t, url, method, `{"order":[]}`, "token"); status != 200 || body != `{"order":[],"deprecated":true}` {
			t.Fatalf("%s missing _meta.yaml: %d %s", method, status, body)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("PUT/POST created missing metadata", err)
	}
	for _, method := range []string{"GET", "PUT", "POST"} {
		if status, _ := activityRequest(t, url, method, `{"order":[]}`, ""); status != 401 {
			t.Fatal(method, status)
		}
	}
	const original = "name: 'keep' # comment\nzennotes:\n  port: 7878\n"
	extWrite(t, path, original)
	if status, body := activityRequest(t, url, "GET", "", "token"); status != 200 || body != `{"order":[]}` {
		t.Fatal(status, body)
	}
	tooMany := make([]string, 257)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("demo/view-%d", i)
	}
	large, _ := json.Marshal(activityOrderResponse{Order: tooMany})
	for _, body := range []string{`{}`, `{"order":null}`, `{"order":{}}`, `{"order":[null]}`, `{"order":[5]}`, `{"order":["bad"]}`, `{"order":["a/b/c"]}`, `{"order":["UPPER/main"]}`, `{"order":["a/main","a/main"]}`, `{"order":["../main"]}`, `{"order":["a/` + strings.Repeat("x", 65) + `"]}`, `{"order":[],"extra":1}`, `{"order":[]} {}`, string(large)} {
		for _, method := range []string{"PUT", "POST"} {
			if status, response := activityRequest(t, url, method, body, "token"); status != 400 {
				t.Fatalf("%s accepted %s: %d %s", method, body, status, response)
			}
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != original {
			t.Fatal("invalid PUT/POST modified metadata")
		}
	}
	for _, malformed := range []string{"zennotes: wrong\n", "zennotes: {}\nzennotes: {}\n"} {
		extWrite(t, path, malformed)
		if status, body := activityRequest(t, url, "PUT", `{"order":[]}`, "token"); status != 200 || body != `{"order":[],"deprecated":true}` {
			t.Fatalf("PUT malformed: %d %s", status, body)
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != malformed {
			t.Fatal("PUT modified malformed metadata")
		}
	}
}

func TestExtensionsOrderManifestAndListing(t *testing.T) {
	_, ts, project, _ := extServer(t, "", "")
	pkg := extPackage(t, project, "demo", "Demo", "")
	path := filepath.Join(pkg, "web/extension.json")
	original, _ := os.ReadFile(path)
	for _, value := range []string{"0", "5", "10000", "-1", "10001", "1.5", "\"5\"", "true", "null", "{}"} {
		body := strings.TrimSuffix(string(original), "}") + `,"order":` + value + `}`
		extWrite(t, path, body)
		e := extList(t, ts.URL+"/api/ext")[0]
		valid := value == "0" || value == "5" || value == "10000"
		if valid != (e.Error == nil) {
			t.Fatalf("order=%s: %+v", value, e)
		}
		raw, _ := json.Marshal(e)
		var fields map[string]json.RawMessage
		json.Unmarshal(raw, &fields)
		if valid && string(fields["order"]) != value {
			t.Fatalf("order omitted/wrong: %s", raw)
		}
		if !valid && len(fields) != 3 {
			t.Fatalf("invalid shape: %s", raw)
		}
	}
	extWrite(t, path, string(original))
	raw, _ := json.Marshal(extList(t, ts.URL+"/api/ext")[0])
	var fields map[string]json.RawMessage
	json.Unmarshal(raw, &fields)
	if _, ok := fields["order"]; ok {
		t.Fatal("absent order was emitted", string(raw))
	}
}

func TestActivityOrderBuiltInIDs(t *testing.T) {
	s, ts, _, _ := extServer(t, "token", "/zn")
	path := filepath.Join(s.currentVault().Root(), "_meta.yaml")
	url := ts.URL + "/zn/api/maxa/activity-order"
	const initial = "zennotes:\n  activity_order: [knowledge, beta/main, schedule, alpha/main]\n"
	extWrite(t, path, initial)

	mixed := `["knowledge","beta/main","schedule","alpha/main"]`
	if status, body := activityRequest(t, url, "GET", "", "token"); status != 200 || body != `{"order":`+mixed+`}` {
		t.Fatalf("GET mixed %d %s", status, body)
	}

	reordered := `["schedule","knowledge","schedule/extra"]`
	if status, body := activityRequest(t, url, "PUT", `{"order":`+reordered+`}`, "token"); status != 200 || body != `{"order":`+reordered+`,"deprecated":true}` {
		t.Fatalf("PUT reordered %d %s", status, body)
	}
	if status, body := activityRequest(t, url, "GET", "", "token"); status != 200 || body != `{"order":`+mixed+`}` {
		t.Fatalf("GET after deprecated PUT %d %s", status, body)
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != initial {
		t.Fatalf("PUT dirtied _meta.yaml: %v %q", err, saved)
	}

	invalid := []string{
		`{"order":["schedule","schedule"]}`,
		`{"order":["knowledge","knowledge"]}`,
		`{"order":["foo"]}`,
		`{"order":["unknown"]}`,
		`{"order":[""]}`,
		`{"order":["Schedule"]}`,
		`{"order":["Knowledge"]}`,
		`{"order":["schedule "]}`,
		`{"order":[" schedule"]}`,
		`{"order":["knowledge\n"]}`,
		`{"order":["schedule/"]}`,
		`{"order":["/schedule"]}`,
		`{"order":["schedule/a/b"]}`,
	}
	for _, body := range invalid {
		if status, response := activityRequest(t, url, "PUT", body, "token"); status != 400 {
			t.Fatalf("accepted %s: %d %s", body, status, response)
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != string(saved) {
			t.Fatalf("invalid PUT %s modified metadata", body)
		}
	}

	for _, stored := range []string{
		"zennotes:\n  activity_order: [unknown]\n",
		"zennotes:\n  activity_order: [schedule, schedule]\n",
	} {
		extWrite(t, path, stored)
		if status, body := activityRequest(t, url, "GET", "", "token"); status != 409 {
			t.Fatalf("GET accepted invalid stored %q: %d %s", stored, status, body)
		}
		if status, body := activityRequest(t, url, "PUT", `{"order":["schedule"]}`, "token"); status != 200 || body != `{"order":["schedule"],"deprecated":true}` {
			t.Fatalf("PUT no-op failed for invalid stored %q: %d %s", stored, status, body)
		}
	}
}
