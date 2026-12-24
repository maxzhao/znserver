package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/go-chi/chi/v5"
)

const (
	maxSupervisorInstanceBytes int64 = 64 << 10
	supervisorUnavailableMsg         = "supervisor service unavailable"
)

var (
	errSupervisorUnavailable    = errors.New(supervisorUnavailableMsg)
	defaultSupervisorTransports = newSupervisorTransportPool()
)

type supervisorInstance struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
}

type supervisorEndpoint struct {
	url      *url.URL
	unixPath string
	token    string
}

type supervisorTransportPool struct {
	mu           sync.Mutex
	tcpTransport *http.Transport
	unixPath     string
	unixTrans    *http.Transport
}

func newSupervisorTransportPool() *supervisorTransportPool {
	return &supervisorTransportPool{
		tcpTransport: &http.Transport{
			Proxy:              nil,
			DisableCompression: true,
		},
	}
}

func (p *supervisorTransportPool) forTarget(unixPath string) *http.Transport {
	if unixPath == "" {
		return p.tcpTransport
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unixPath == unixPath && p.unixTrans != nil {
		return p.unixTrans
	}
	old := p.unixTrans
	sock := unixPath
	p.unixPath = sock
	p.unixTrans = &http.Transport{
		Proxy:              nil,
		DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}
	if old != nil {
		old.CloseIdleConnections()
	}
	return p.unixTrans
}

func validSupervisorToken(token string) bool {
	return token != "" && !strings.ContainsAny(token, "\r\n\x00")
}

func parseSupervisorURL(raw string) (*url.URL, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", errSupervisorUnavailable
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, "", errors.New("invalid ZENNOTES_SUPERVISOR_URL")
	}
	switch u.Scheme {
	case "http":
		if u.Path != "" && u.Path != "/" {
			return nil, "", errors.New("ZENNOTES_SUPERVISOR_URL must not contain a path")
		}
		host, portStr, err := net.SplitHostPort(u.Host)
		if err != nil || host != "127.0.0.1" {
			return nil, "", errors.New("ZENNOTES_SUPERVISOR_URL must target 127.0.0.1:<port>")
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr {
			return nil, "", errors.New("ZENNOTES_SUPERVISOR_URL has an invalid port")
		}
		return &url.URL{Scheme: "http", Host: "127.0.0.1:" + portStr}, "", nil
	case "unix":
		if u.Host != "" || u.Path == "" || u.Path == "/" || !filepath.IsAbs(u.Path) {
			return nil, "", errors.New("ZENNOTES_SUPERVISOR_URL unix socket must use an absolute path")
		}
		if strings.ContainsAny(u.Path, "\\\x00") || filepath.Clean(u.Path) != u.Path {
			return nil, "", errors.New("ZENNOTES_SUPERVISOR_URL unix socket path must be canonical")
		}
		return &url.URL{Scheme: "http", Host: "127.0.0.1"}, u.Path, nil
	default:
		return nil, "", errors.New("ZENNOTES_SUPERVISOR_URL must use http://127.0.0.1:<port> or unix://")
	}
}

func readSupervisorInstance() (supervisorInstance, error) {
	path := config.SupervisorInstancePath()
	if path == "" {
		return supervisorInstance{}, errSupervisorUnavailable
	}
	info, err := os.Lstat(path)
	if err != nil {
		return supervisorInstance{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxSupervisorInstanceBytes {
		return supervisorInstance{}, errors.New("invalid supervisor instance metadata file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return supervisorInstance{}, errors.New("supervisor instance metadata permissions must not allow group/other access")
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return supervisorInstance{}, err
	}
	defer root.Close()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return supervisorInstance{}, err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil || !os.SameFile(info, finfo) || !finfo.Mode().IsRegular() || finfo.Size() > maxSupervisorInstanceBytes {
		return supervisorInstance{}, errors.New("supervisor instance metadata changed during read")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSupervisorInstanceBytes+1))
	if err != nil || int64(len(raw)) > maxSupervisorInstanceBytes {
		return supervisorInstance{}, errors.New("supervisor instance metadata unreadable")
	}
	var inst supervisorInstance
	if err := json.Unmarshal(raw, &inst); err != nil {
		return supervisorInstance{}, errors.New("invalid supervisor instance metadata JSON")
	}
	if inst.Port < 1 || inst.Port > 65535 {
		return supervisorInstance{}, errors.New("invalid supervisor instance port")
	}
	inst.Token = strings.TrimSpace(inst.Token)
	if inst.Token != "" && !validSupervisorToken(inst.Token) {
		return supervisorInstance{}, errors.New("invalid supervisor instance token")
	}
	return inst, nil
}

func (s *Server) resolveSupervisorEndpoint() (supervisorEndpoint, error) {
	cfg := s.currentConfig()
	rawURL := strings.TrimSpace(cfg.SupervisorURL)
	rawToken := strings.TrimSpace(cfg.SupervisorToken)
	if rawToken != "" && !validSupervisorToken(rawToken) {
		return supervisorEndpoint{}, errors.New("invalid ZENNOTES_SUPERVISOR_TOKEN")
	}

	if rawURL != "" {
		targetURL, unixPath, err := parseSupervisorURL(rawURL)
		if err != nil {
			return supervisorEndpoint{}, err
		}
		token := rawToken
		if token == "" {
			if inst, err := readSupervisorInstance(); err == nil && inst.Token != "" {
				token = inst.Token
			}
		}
		return supervisorEndpoint{url: targetURL, unixPath: unixPath, token: token}, nil
	}

	inst, err := readSupervisorInstance()
	if err != nil {
		return supervisorEndpoint{}, err
	}
	token := rawToken
	if token == "" {
		if inst.Token == "" {
			return supervisorEndpoint{}, errors.New("supervisor instance token missing")
		}
		token = inst.Token
	}
	return supervisorEndpoint{
		url:   &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(inst.Port)},
		token: token,
	}, nil
}

func (s *Server) supportsSupervisor() bool {
	_, err := s.resolveSupervisorEndpoint()
	return err == nil
}

func supervisorRoutePath(r *http.Request, alreadyDecoded bool) (string, error) {
	path := chi.URLParam(r, "*")
	if !alreadyDecoded && r.URL.RawPath != "" {
		var err error
		path, err = url.PathUnescape(path)
		if err != nil {
			return "", err
		}
	}
	path = strings.TrimPrefix(path, "/")
	if strings.ContainsAny(path, "\\\x00") {
		return "", errors.New("invalid supervisor route path")
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." {
			return "", errors.New("invalid supervisor route path")
		}
	}
	return path, nil
}

func (s *Server) supervisorProxy(w http.ResponseWriter, r *http.Request) {
	endpoint, err := s.resolveSupervisorEndpoint()
	if err != nil {
		if !errors.Is(err, errSupervisorUnavailable) && !errors.Is(err, os.ErrNotExist) {
			log.Printf("supervisor proxy unavailable: %v", err)
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": supervisorUnavailableMsg})
		return
	}
	path, err := supervisorRoutePath(r, s.projectID != "")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.runtimeCtx != nil {
		proxyCtx, proxyCancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(s.runtimeCtx, proxyCancel)
		defer stop()
		defer proxyCancel()
		r = r.WithContext(proxyCtx)
	}
	pool := s.supervisor
	if pool == nil {
		pool = defaultSupervisorTransports
	}
	transport := pool.forTarget(endpoint.unixPath)
	projectSlug := s.projectSlug
	projectRoot := s.projectRoot
	isProject := s.projectID != ""

	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(endpoint.url)
			pr.Out.URL.Path = "/" + path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = r.URL.RawQuery
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			for key := range pr.Out.Header {
				if strings.HasPrefix(strings.ToLower(key), "x-maxa-") {
					delete(pr.Out.Header, key)
				}
			}
			if endpoint.token != "" {
				pr.Out.Header.Set("X-Maxa-Supervisor-Token", endpoint.token)
			}
			if isProject {
				pr.Out.Header.Set("X-Maxa-Project-Slug", projectSlug)
				pr.Out.Header.Set("X-Maxa-Project-Root", projectRoot)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": supervisorUnavailableMsg})
		},
	}
	proxy.ServeHTTP(w, r)
}
