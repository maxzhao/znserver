package httpserver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// peerProbeTimeout bounds each sibling health probe so the menu stays fast.
const peerProbeTimeout = 700 * time.Millisecond

type peerProject struct {
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Current  bool   `json:"current"`
	Online   bool   `json:"online"`
	Scheme   string `json:"scheme,omitempty"`
	Hostname string `json:"hostname,omitempty"`
}

// listenerPort is the port of the listener that accepted r, not the Host
// header (which may name a reverse proxy).
func (s *Server) listenerPort(r *http.Request) string {
	address := s.currentConfig().Bind
	if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		address = local.String()
	}
	_, port, _ := net.SplitHostPort(address)
	return port
}

// peers lists the sibling servers named by ZENNOTES_PEERS_FILE. Paths and
// credentials never leave the server; clients link by port on their own host.
func (s *Server) peers(w http.ResponseWriter, r *http.Request) {
	projects := []peerProject{}
	path := s.currentConfig().PeersFile
	if path == "" {
		writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
		return
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
		return
	}
	var file struct {
		Projects []struct {
			Name     string `json:"name"`
			Port     int    `json:"port"`
			Scheme   string `json:"scheme"`
			Hostname string `json:"hostname"`
		} `json:"projects"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &file)
	}
	if err != nil {
		http.Error(w, "invalid peers file", http.StatusInternalServerError)
		return
	}
	own, _ := strconv.Atoi(s.listenerPort(r))
	for _, entry := range file.Projects {
		name := strings.TrimSpace(entry.Name)
		if name == "" || entry.Port < 1 || entry.Port > 65535 {
			continue
		}
		scheme := entry.Scheme
		if scheme == "" {
			scheme = "http"
		}
		if scheme != "http" && scheme != "https" {
			continue
		}
		if scheme == "https" && (entry.Hostname == "" || strings.ContainsAny(entry.Hostname, ":/@?#\\\\ \t\r\n")) {
			continue
		}
		projects = append(projects, peerProject{Name: name, Port: entry.Port, Current: entry.Port == own, Scheme: scheme, Hostname: entry.Hostname})
	}
	var wg sync.WaitGroup
	for i := range projects {
		if projects[i].Current {
			projects[i].Online = true
			continue
		}
		wg.Add(1)
		go func(p *peerProject) {
			defer wg.Done()
			address := net.JoinHostPort("127.0.0.1", strconv.Itoa(p.Port))
			host := "127.0.0.1"
			if p.Scheme == "https" {
				host = p.Hostname
			}
			transport := &http.Transport{Proxy: nil,
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: peerProbeTimeout}).DialContext(ctx, network, address)
				},
				TLSClientConfig: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
			}
			defer transport.CloseIdleConnections()
			client := &http.Client{Timeout: peerProbeTimeout, Transport: transport,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := client.Get(p.Scheme + "://" + net.JoinHostPort(host, strconv.Itoa(p.Port)) + "/api/healthz")
			if err == nil {
				p.Online = resp.StatusCode == http.StatusOK
				resp.Body.Close()
			}
		}(&projects[i])
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}
