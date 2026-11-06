package httpserver

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
)

func TestPeersDeployedProtocolsAndRedirectBoundary(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted peer reached handler") }))
	defer secure.Close()
	redirects := 0
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirects++; w.WriteHeader(200) }))
	defer destination.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, 302) }))
	defer redirect.Close()
	port := func(s *httptest.Server) int {
		_, p, _ := net.SplitHostPort(s.Listener.Addr().String())
		n, _ := strconv.Atoi(p)
		return n
	}
	data := map[string]any{"projects": []any{
		map[string]any{"name": "legacy", "port": port(plain)},
		map[string]any{"name": "tls", "port": port(secure), "scheme": "https", "hostname": "example.com"},
		map[string]any{"name": "redirect", "port": port(redirect)},
	}}
	raw, _ := json.Marshal(data)
	path := filepath.Join(t.TempDir(), "peers.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	v, err := vault.New(t.TempDir(), vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	s := New(v, nil, nil, config.Config{Bind: "127.0.0.1:1", PeersFile: path})
	defer s.Close()
	recorder := httptest.NewRecorder()
	s.peers(recorder, httptest.NewRequest("GET", "http://localhost/api/peers", nil))
	var got struct {
		Projects []peerProject `json:"projects"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Projects) != 3 || !got.Projects[0].Online || got.Projects[0].Scheme != "http" || got.Projects[1].Online || got.Projects[1].Scheme != "https" || got.Projects[1].Hostname != "example.com" || got.Projects[2].Online || redirects != 0 {
		t.Fatalf("unexpected peers: %+v redirects=%d", got.Projects, redirects)
	}
}
