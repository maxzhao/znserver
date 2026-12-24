package httpserver

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

type gzipContextKey struct{}

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, 5)
		return w
	},
}

// gzipMiddleware compresses eligible text/JSON/script responses when the client
// advertises gzip support, while bypassing upgrades, byte-range responses,
// streaming/extension proxies, and already-compressed payloads.
func (s *Server) gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(gzipContextKey{}) != nil || shouldSkipGzipRequest(r) || !acceptsGzip(r.Header.Get("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), gzipContextKey{}, true)
		gw := &gzipResponseWriter{ResponseWriter: w}
		defer gw.close()
		next.ServeHTTP(gw, r.WithContext(ctx))
	})
}

func shouldSkipGzipRequest(r *http.Request) bool {
	if r.Method == http.MethodHead {
		return true
	}
	if r.Header.Get("Upgrade") != "" || r.Header.Get("Range") != "" {
		return true
	}
	p := r.URL.Path
	if strings.HasSuffix(p, "/watch") || strings.HasSuffix(p, "/assets/raw") || strings.Contains(p, "/brand/") {
		return true
	}
	if strings.Contains(p, "/ext/") {
		return true
	}
	if strings.Contains(p, "/maxa/supervisor/") || strings.HasSuffix(p, "/maxa/supervisor") {
		return true
	}
	if p == "/preview" || strings.HasSuffix(p, "/preview") || strings.Contains(p, "/preview/") {
		return true
	}
	return false
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		coding, params, hasParams := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			continue
		}
		if !hasParams {
			return true
		}
		qZero := false
		for _, param := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
				continue
			}
			q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err == nil && q <= 0 {
				qZero = true
			}
		}
		return !qZero
	}
	return false
}

func isCompressibleMIME(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	} else {
		mediaType = strings.ToLower(mediaType)
	}
	if mediaType == "text/event-stream" {
		return false
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json",
		"application/javascript",
		"image/svg+xml",
		"application/wasm",
		"application/manifest+json":
		return true
	default:
		return false
	}
}

func headerAddVary(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	decided     bool
	compress    bool
	hijacked    bool
}

func (gw *gzipResponseWriter) decide(status int, sniff []byte) {
	if gw.decided {
		return
	}
	gw.decided = true
	if status < 200 || status == http.StatusNoContent || status == http.StatusResetContent || status == http.StatusNotModified || status == http.StatusPartialContent {
		return
	}
	h := gw.Header()
	if h.Get("Content-Encoding") != "" {
		return
	}
	ct := h.Get("Content-Type")
	if ct == "" && len(sniff) > 0 {
		ct = http.DetectContentType(sniff)
	}
	if !isCompressibleMIME(ct) {
		return
	}
	headerAddVary(h, "Accept-Encoding")
	h.Set("Content-Encoding", "gzip")
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(gw.ResponseWriter)
	gw.gz = gz
	gw.compress = true
}

func (gw *gzipResponseWriter) WriteHeader(status int) {
	if status >= 100 && status <= 199 {
		gw.ResponseWriter.WriteHeader(status)
		return
	}
	if gw.wroteHeader {
		return
	}
	gw.wroteHeader = true
	gw.decide(status, nil)
	gw.ResponseWriter.WriteHeader(status)
}

func (gw *gzipResponseWriter) Write(b []byte) (int, error) {
	if !gw.wroteHeader {
		gw.wroteHeader = true
		gw.decide(http.StatusOK, b)
		gw.ResponseWriter.WriteHeader(http.StatusOK)
	}
	if gw.compress {
		return gw.gz.Write(b)
	}
	return gw.ResponseWriter.Write(b)
}

func (gw *gzipResponseWriter) Flush() {
	if !gw.wroteHeader {
		gw.WriteHeader(http.StatusOK)
	}
	if gw.compress && gw.gz != nil {
		_ = gw.gz.Flush()
	}
	if f, ok := gw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (gw *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := gw.ResponseWriter.(http.Hijacker); ok {
		gw.hijacked = true
		return h.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

func (gw *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return gw.ResponseWriter
}

func (gw *gzipResponseWriter) close() {
	if gw.gz == nil {
		return
	}
	if !gw.hijacked {
		_ = gw.gz.Close()
	}
	gw.gz.Reset(io.Discard)
	gzipWriterPool.Put(gw.gz)
	gw.gz = nil
}
