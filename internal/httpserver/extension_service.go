package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
)

const extensionLogDir = ".maxa/tmp/web-extensions"

type extensionProcess struct {
	cmd    *exec.Cmd
	done   chan struct{}
	target *url.URL
	ctx    context.Context
}
type extensionFlight struct {
	done chan struct{}
	err  error
}
type extensionSlot struct {
	mu               sync.Mutex
	ctx              context.Context
	cancel           context.CancelFunc
	wake             chan struct{}
	process          *extensionProcess
	identity         string
	flight           *extensionFlight
	active           int
	idle             *time.Timer
	policyRoot, name string
}
type extensionSupervisor struct {
	mu                             sync.Mutex
	slots                          map[string]*extensionSlot
	draining                       map[string]chan struct{}
	ctx                            context.Context
	cancel                         context.CancelFunc
	retiring                       sync.WaitGroup
	policyDone                     chan struct{}
	healthWait, idleWait, killWait time.Duration
}

func newExtensionSupervisor() *extensionSupervisor {
	ctx, cancel := context.WithCancel(context.Background())
	m := &extensionSupervisor{slots: map[string]*extensionSlot{}, draining: map[string]chan struct{}{}, ctx: ctx, cancel: cancel, policyDone: make(chan struct{}), healthWait: 30 * time.Second, idleWait: 10 * time.Minute, killWait: 5 * time.Second}
	go func() {
		defer close(m.policyDone)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				m.reconcilePolicies()
			}
		}
	}()
	return m
}
func processLive(p *extensionProcess) bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}
func stopExtension(p *extensionProcess, grace time.Duration) {
	if !processLive(p) {
		return
	}
	signalExtension(p.cmd, false)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-p.done:
		signalExtension(p.cmd, true)
	case <-timer.C:
		signalExtension(p.cmd, true)
		<-p.done
	}
}
func (m *extensionSupervisor) close() {
	m.cancel()
	<-m.policyDone
	m.mu.Lock()
	slots := make([]*extensionSlot, 0, len(m.slots))
	for _, s := range m.slots {
		slots = append(slots, s)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range slots {
		wg.Add(1)
		go func(s *extensionSlot) {
			defer wg.Done()
			for {
				s.mu.Lock()
				if s.idle != nil {
					s.idle.Stop()
				}
				if s.flight != nil {
					done := s.flight.done
					s.mu.Unlock()
					<-done
					continue
				}
				stopExtension(s.process, m.killWait)
				s.process = nil
				s.mu.Unlock()
				return
			}
		}(s)
	}
	wg.Wait()
	m.retiring.Wait()
}

// Close stops extension services, including services still waiting for health.
func (s *Server) Close() {
	if s.host != nil && s.projectID == "" {
		s.host.close()
	}
	s.extensions.close()
}
func (m *extensionSupervisor) acquire(ctx context.Context, e extension) (*extensionProcess, func(), error) {
	key := e.instanceKey
	if key == "" {
		key = e.project + "\x00" + e.Name
	}
	identity := e.Scope + "\x00" + e.Source + "\x00" + e.OwnerProjectID + "\x00" + e.project + "\x00" + e.root + "\x00" + e.Version
	var lifetimeDone <-chan struct{}
	if e.lifetime != nil {
		lifetimeDone = e.lifetime.Done()
	}
	for {
		if err := checkExtensionPolicy(e); err != nil {
			if e.policyRoot != "" {
				_, _ = m.reconcilePolicy(e.policyRoot)
			}
			return nil, nil, err
		}
		m.mu.Lock()
		if err := ctx.Err(); err != nil {
			m.mu.Unlock()
			return nil, nil, err
		}
		if e.lifetime != nil && e.lifetime.Err() != nil {
			m.mu.Unlock()
			return nil, nil, e.lifetime.Err()
		}
		if m.ctx.Err() != nil {
			m.mu.Unlock()
			return nil, nil, m.ctx.Err()
		}
		if done := m.draining[key]; done != nil {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-lifetimeDone:
				return nil, nil, e.lifetime.Err()
			case <-m.ctx.Done():
				return nil, nil, m.ctx.Err()
			case <-done:
				continue
			}
		}
		slot := m.slots[key]
		if slot == nil {
			parent := m.ctx
			if e.lifetime != nil {
				parent = e.lifetime
			}
			ctx, cancel := context.WithCancel(parent)
			slot = &extensionSlot{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), policyRoot: e.policyRoot, name: e.Name}
			m.slots[key] = slot
		}
		m.mu.Unlock()
		for {
			if err := checkExtensionPolicy(e); err != nil {
				if e.policyRoot != "" {
					_, _ = m.reconcilePolicy(e.policyRoot)
				}
				return nil, nil, err
			}
			slot.mu.Lock()
			if slot.ctx.Err() != nil {
				slot.mu.Unlock()
				return nil, nil, slot.ctx.Err()
			}
			if slot.flight != nil {
				f := slot.flight
				slot.mu.Unlock()
				select {
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				case <-f.done:
					if f.err != nil {
						return nil, nil, f.err
					}
					continue
				}
			}
			if slot.identity == identity && processLive(slot.process) {
				if slot.idle != nil {
					slot.idle.Stop()
				}
				slot.active++
				p := slot.process
				slot.mu.Unlock()
				return p, func() {
					slot.mu.Lock()
					defer slot.mu.Unlock()
					slot.active--
					if slot.active == 0 && slot.ctx.Err() != nil {
						select {
						case slot.wake <- struct{}{}:
						default:
						}
						return
					}
					if slot.active == 0 && slot.process == p {
						slot.idle = time.AfterFunc(m.idleWait, func() {
							slot.mu.Lock()
							defer slot.mu.Unlock()
							if slot.active == 0 && slot.process == p {
								stopExtension(p, m.killWait)
								slot.process = nil
							}
						})
					}
				}, nil
			}
			if e.Scope == "singleton" && slot.identity != "" && slot.identity != identity {
				// Direct identity changes use the same barrier as host revocation.
				// Do not kill a process that still owns accepted finite operations.
				slot.mu.Unlock()
				m.mu.Lock()
				if m.slots[key] == slot && m.ctx.Err() == nil {
					m.retireLocked(key, slot)
				}
				m.mu.Unlock()
				break
			}
			f := &extensionFlight{done: make(chan struct{})}
			slot.flight = f
			old := slot.process
			slot.process = nil
			if slot.idle != nil {
				slot.idle.Stop()
			}
			slot.mu.Unlock()
			go func() {
				stopExtension(old, m.killWait)
				p, err := m.start(slot.ctx, e)
				slot.mu.Lock()
				slot.identity = identity
				slot.process = p
				f.err = err
				slot.flight = nil
				// If the triggering request disconnected, still retire an unused service.
				if p != nil && slot.ctx.Err() == nil {
					slot.idle = time.AfterFunc(m.idleWait, func() {
						slot.mu.Lock()
						defer slot.mu.Unlock()
						if slot.active == 0 && slot.process == p {
							stopExtension(p, m.killWait)
							slot.process = nil
						}
					})
				}
				close(f.done)
				slot.mu.Unlock()
			}()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-f.done:
				if f.err != nil {
					return nil, nil, f.err
				}
			}
		}
	}
}

func (m *extensionSupervisor) start(parent context.Context, e extension) (*extensionProcess, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if err := checkExtensionPolicy(e); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	logPath := filepath.Join(e.project, extensionLogDir, e.Name+".log")
	if e.logDir != "" {
		logPath = filepath.Join(e.logDir, e.Name+".log")
	}
	if err = os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	replace := strings.NewReplacer("{root}", e.root, "{project_root}", e.project, "{port}", strconv.Itoa(port))
	argv := make([]string, len(e.manifest.Service.Command))
	for i, arg := range e.manifest.Service.Command {
		argv[i] = replace.Replace(arg)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = e.root
	cmd.Stdout = log
	cmd.Stderr = log
	// exec.Cmd merges duplicate environment keys with the last occurrence winning.
	cmd.Env = os.Environ()
	if e.Scope == "singleton" {
		// Do not inherit a first-visitor/project target from the host environment.
		cmd.Env = nil
		for _, value := range os.Environ() {
			key, _, _ := strings.Cut(value, "=")
			if key == "MAXA_PROJECT_ROOT" || key == "ZENNOTES_VAULT_PATH" || key == "ZENNOTES_DEFAULT_VAULT_PATH" {
				continue
			}
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "ZENNOTES_EXT_PORT="+strconv.Itoa(port))
	if e.project != "" {
		cmd.Env = append(cmd.Env, "MAXA_PROJECT_ROOT="+e.project)
	}
	prepareExtension(cmd)
	// Recheck after preparing argv/logs, immediately before first execution.
	if err = checkExtensionPolicy(e); err == nil {
		err = parent.Err()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		fmt.Fprintln(log, "extension start failed:", err)
		log.Close()
		return nil, err
	}
	target, _ := url.Parse("http://127.0.0.1:" + strconv.Itoa(port))
	p := &extensionProcess{cmd: cmd, done: make(chan struct{}), target: target, ctx: parent}
	go func() {
		err := cmd.Wait()
		signalExtension(cmd, true) // Retire descendants immediately, not on a later PID reuse.
		if err != nil {
			fmt.Fprintln(log, "extension exited:", err)
		}
		log.Close()
		close(p.done)
	}()
	ctx, cancel := context.WithTimeout(parent, m.healthWait)
	defer cancel()
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, _ := http.NewRequestWithContext(ctx, "GET", target.String()+e.manifest.Service.Health, nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 && processLive(p) {
				return p, nil
			}
		}
		select {
		case <-p.done:
			stopExtension(p, m.killWait)
			return nil, errors.New("extension exited before health")
		case <-ctx.Done():
			stopExtension(p, m.killWait)
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
func (s *Server) extensionProxy(w http.ResponseWriter, r *http.Request) {
	e, selectionErr := s.selectedExtension(chi.URLParam(r, "name"))
	if selectionErr != nil {
		extensionUnavailable(w, r, selectionErr)
		return
	}
	if !e.Service {
		http.NotFound(w, r)
		return
	}
	path, err := extensionRoutePath(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// A canceled namespace closes streams, but an already accepted finite
	// service mutation must finish before the process is retired.
	proxyCtx, proxyCancel := context.WithCancel(r.Context())
	defer proxyCancel()
	r = r.WithContext(proxyCtx)
	var streamStop func() bool
	defer func() {
		if streamStop != nil {
			streamStop()
		}
	}()
	p, release, err := s.extensions.acquire(r.Context(), e)
	if err != nil {
		if errors.Is(err, errExtensionPolicy) || errors.Is(err, errExtensionProhibited) {
			extensionUnavailable(w, r, err)
			return
		}
		writeJSON(w, 502, map[string]string{"error": "extension service failed to start", "log": extensionLogReference(e)})
		return
	}
	defer release()
	if err := checkExtensionPolicy(e); err != nil {
		_, _ = s.extensions.reconcilePolicy(e.policyRoot)
		extensionUnavailable(w, r, err)
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(p.target)
			pr.Out.URL.Path = "/" + path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = r.URL.RawQuery
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
		},
		ModifyResponse: func(resp *http.Response) error {
			if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") || resp.StatusCode == http.StatusSwitchingProtocols {
				streamStop = context.AfterFunc(p.ctx, proxyCancel)
			}
			return nil
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeJSON(w, 502, map[string]string{"error": "extension service unavailable"})
		},
	}
	proxy.ServeHTTP(w, r)
}

func extensionLogReference(e extension) string {
	if e.Scope == "singleton" || e.logDir != "" {
		return "host:web-extensions/" + e.Name + ".log"
	}
	return extensionLogDir + "/" + e.Name + ".log"
}

// Removing a namespace cancels health waits and drains only Web service process
// groups. Detached Bot/Worker services remain owned by their own manager.
func (m *extensionSupervisor) revoke(key string) {
	m.revokeMatching(func(k string) bool { return k == key })
}
func (m *extensionSupervisor) revokePrefix(prefix string) {
	m.revokeMatching(func(k string) bool { return strings.HasPrefix(k, prefix) })
}
func (m *extensionSupervisor) revokeMatching(matches func(string) bool) {
	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	for key, slot := range m.slots {
		if !matches(key) {
			continue
		}
		m.retireLocked(key, slot)
	}
	m.mu.Unlock()
}

// m.mu owns publication/removal of a per-key barrier. Keep it published until
// accepted finite operations finish and the old process (including health wait)
// is fully stopped, so a replacement can never overlap it.
func (m *extensionSupervisor) retireLocked(key string, slot *extensionSlot) {
	delete(m.slots, key)
	done := make(chan struct{})
	m.draining[key] = done
	slot.cancel()
	m.retiring.Add(1)
	go func() {
		defer m.retiring.Done()
		defer func() { m.mu.Lock(); delete(m.draining, key); close(done); m.mu.Unlock() }()
		for {
			slot.mu.Lock()
			if slot.idle != nil {
				slot.idle.Stop()
			}
			if slot.flight != nil {
				done := slot.flight.done
				slot.mu.Unlock()
				<-done
				continue
			}
			if slot.active > 0 {
				slot.mu.Unlock()
				<-slot.wake
				continue
			}
			stopExtension(slot.process, m.killWait)
			slot.process = nil
			slot.mu.Unlock()
			return
		}
	}()
}
