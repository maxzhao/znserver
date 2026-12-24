package httpserver

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

func TestRawAssetActiveDocumentsDownloadInSandbox(t *testing.T) {
	root := t.TempDir()
	h := New(newBundleTestVault(t, root), nil, nil, config.Config{}).Router()
	for _, tc := range []struct{ name, body string }{
		{"entry.HTML", "<!doctype html><title>Entry</title>"},
		{"entry.htm", "<!-- Declared HTML -->"},
		{"entry.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><title>Entry</title></html>`},
		{"entry.svg", `<svg xmlns="http://www.w3.org/2000/svg"/>`},
		{"sniffed.dat", "<!doctype html><title>Sniffed</title>"},
		{"sniffed.txt", "<!doctype html><title>Sniffed</title>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel := "drafts/" + tc.name
			bundleWrite(t, root, rel, []byte(tc.body))
			rr := bundleInvoke(h, http.MethodGet, "/api/assets/raw?path="+url.QueryEscape(rel), nil, nil)
			if rr.Code != http.StatusOK || rr.Body.String() != tc.body {
				t.Fatalf("raw document not accessible: HTTP %d, body %q", rr.Code, rr.Body)
			}
			if got := rr.Header().Values("Content-Security-Policy"); len(got) != 1 || got[0] != "sandbox; default-src 'none'" {
				t.Errorf("raw document CSP = %q", got)
			}
			if got := rr.Header().Get("Content-Disposition"); got != "attachment" {
				t.Errorf("raw document disposition = %q", got)
			}
			if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("raw document content-type options = %q", got)
			}
		})
	}
}

func TestRawPassiveAssetsAndVisibility(t *testing.T) {
	root := t.TempDir()
	v := newBundleTestVault(t, root)
	h := New(v, nil, nil, config.Config{}).Router()
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+j/csAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mediaType string
		body            []byte
	}{
		{"image.png", "image/png", png},
		{"document.pdf", "application/pdf", []byte("%PDF-1.4\n")},
		{"sound.wav", "audio/", []byte("RIFF\x24\x00\x00\x00WAVEfmt ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel := "drafts/" + tc.name
			bundleWrite(t, root, rel, tc.body)
			rr := bundleInvoke(h, http.MethodGet, "/api/assets/raw?path="+url.QueryEscape(rel), nil, map[string]string{"Range": "bytes=0-3"})
			if rr.Code != http.StatusPartialContent || rr.Body.String() != string(tc.body[:4]) {
				t.Fatalf("raw range response: HTTP %d, body %q", rr.Code, rr.Body)
			}
			if got := rr.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.mediaType) {
				t.Errorf("passive asset MIME = %q, expected prefix %q", got, tc.mediaType)
			}
			if rr.Header().Get("Content-Disposition") != "" || rr.Header().Get("Content-Security-Policy") != contentSecurityPolicy() {
				t.Error("passive asset unexpectedly uses the raw-document download policy")
			}
		})
	}
	bundleWrite(t, root, "drafts/excluded.html", []byte("<!doctype html>"))
	if _, err := v.SetSettings(vault.VaultSettings{ExcludedPaths: []string{"drafts/excluded.html"}}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"drafts/excluded.html", "drafts/missing.html"} {
		rr := bundleInvoke(h, http.MethodGet, "/api/assets/raw?path="+url.QueryEscape(rel), nil, nil)
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s: HTTP %d, want 404", rel, rr.Code)
		}
	}
}

func TestPreviewActiveDocumentRemainsInlineWithScopedSandbox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	seedBundlePreview(t, root)
	const bearer = "test-preview-token"
	h := New(newBundleTestVault(t, root), nil, nil, config.Config{AuthToken: bearer}).Router()
	issued := bundleIssue(t, h, "", bearer, `{"manifest":"r/zenbundle.json"}`, http.StatusOK)
	prefix := "http://bundle.test" + bundleString(issued["root"])
	rr := bundleInvoke(h, http.MethodGet, bundleString(issued["url"]), nil, map[string]string{"Origin": "null"})
	if rr.Code != http.StatusOK {
		t.Fatalf("preview returned HTTP %d: %s", rr.Code, rr.Body)
	}
	values := rr.Header().Values("Content-Security-Policy")
	if len(values) != 1 {
		t.Fatalf("expected one preview CSP header, got %q", values)
	}
	for _, directive := range []string{"sandbox allow-scripts allow-downloads", "default-src 'none'", "connect-src " + prefix, "frame-ancestors http://bundle.test"} {
		if !strings.Contains("; "+values[0]+";", "; "+directive+";") {
			t.Errorf("preview CSP missing exact directive %q: %s", directive, values[0])
		}
	}
	if rr.Header().Get("Content-Disposition") != "" || rr.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Error("sandboxed preview must remain inline HTML")
	}
	if rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("sandboxed preview missing nosniff")
	}
}
