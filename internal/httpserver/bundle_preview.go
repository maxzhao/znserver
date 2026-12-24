package httpserver

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ZenNotes/znserver/internal/vault"
)

//go:embed bundle_bridge_v1.js
var bundleBridge []byte

//go:embed bundle_vendor/three@0.186/build/three.module.js
//go:embed bundle_vendor/three@0.186/build/three.core.js
//go:embed bundle_vendor/three@0.186/examples/jsm/loaders/GLTFLoader.js
//go:embed bundle_vendor/three@0.186/examples/jsm/loaders/DRACOLoader.js
//go:embed bundle_vendor/three@0.186/examples/jsm/utils/BufferGeometryUtils.js
//go:embed bundle_vendor/three@0.186/examples/jsm/utils/SkeletonUtils.js
//go:embed bundle_vendor/three@0.186/examples/jsm/controls/OrbitControls.js
//go:embed bundle_vendor/three@0.186/examples/jsm/environments/RoomEnvironment.js
//go:embed bundle_vendor/three@0.186/examples/jsm/libs/draco/gltf/draco_decoder.js
//go:embed bundle_vendor/three@0.186/examples/jsm/libs/draco/gltf/draco_decoder.wasm
//go:embed bundle_vendor/three@0.186/examples/jsm/libs/draco/gltf/draco_wasm_wrapper.js
//go:embed bundle_vendor/postprocessing@6.39/build/index.js
//go:embed bundle_vendor/three.quarks@0.18/three.quarks.esm.js
//go:embed bundle_vendor/three.quarks@0.18/quarks.core.esm.js
//go:embed bundle_vendor/maxa-vfx@1/vfx-kit.mjs
//go:embed bundle_vendor/maxa-vfx@1/vfx-host.mjs
//go:embed bundle_vendor/maxa-vfx@1/presets.mjs
//go:embed bundle_vendor/maxa-vfx@1/textures/soft_glow.png
//go:embed bundle_vendor/maxa-vfx@1/textures/spark_flare.png
//go:embed bundle_vendor/maxa-vfx@1/textures/slash_streak.png
//go:embed bundle_vendor/maxa-vfx@1/textures/smoke_billow.png
//go:embed bundle_vendor/maxa-vfx@1/textures/splash_flipbook_4x4.png
var bundleVendorFS embed.FS

const bundleBridgePath = "__zen/bridge-v1.js"
const bundleVendorPrefix = "__zen/vendor/"

var (
	bundleVendorRoot   fs.FS
	bundleVendorHashes map[string]string
)

func init() {
	sub, err := fs.Sub(bundleVendorFS, "bundle_vendor")
	if err != nil {
		panic(err)
	}
	bundleVendorRoot = sub
	hashes := map[string]string{}
	if err := fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(sub, p)
		if err != nil {
			return err
		}
		hashes[p] = bundleSHA(data)
		return nil
	}); err != nil {
		panic(err)
	}
	bundleVendorHashes = hashes
}

func bundleVendorRel(rel string) (string, bool) {
	sub, ok := strings.CutPrefix(rel, bundleVendorPrefix)
	if !ok || !bundlePath(sub) {
		return "", false
	}
	return sub, true
}
const bundleTokenTTL = 12 * time.Hour
const bundleCSP = "sandbox allow-scripts allow-downloads; default-src 'none'; script-src P 'unsafe-inline' 'unsafe-eval' blob:; style-src P 'unsafe-inline'; img-src P data: blob:; media-src P blob:; connect-src P; font-src P data:; worker-src P blob:; frame-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors A"

var bundleB64 = base64.RawURLEncoding.Strict()
var bundleTokenText = regexp.MustCompile(`^[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]{43}$`)
var errBundleToken = errors.New("invalid preview token")

type bundleToken struct {
	V       int    `json:"v"`
	Kind    string `json:"kind"`
	VID     string `json:"vid,omitempty"`
	PID     string `json:"pid,omitempty"`
	Scope   string `json:"scope"`
	Root    string `json:"root,omitempty"`
	Expires int64  `json:"exp"`
}

func bundleVaultID(v *vault.Vault) (string, error) {
	if v == nil {
		return "", errBundleToken
	}
	root, e := filepath.EvalSymlinks(v.Root())
	if e != nil {
		return "", e
	}
	root, e = filepath.Abs(root)
	if e != nil {
		return "", e
	}
	return bundleSHA([]byte(root))[:32], nil
}
func (s *Server) bundleBase() string {
	if s.routeBase != "" {
		return s.routeBase
	}
	return s.currentConfig().BasePath
}
func bundleKeyDir() (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, e := os.UserHomeDir()
		if e != nil {
			return "", e
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "maxa", "zennotes", "preview-keys"), nil
}
func bundlePathWithin(root, abs string) bool {
	rel, err := filepath.Rel(root, abs)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func bundleKeyOutsideVault(dir, vaultRoot string) bool {
	if vaultRoot == "" {
		return true
	}
	v, e := filepath.EvalSymlinks(vaultRoot)
	if e != nil {
		return false
	}
	// Resolve the existing prefix even when the final key directory isn't present.
	for p := dir; ; p = filepath.Dir(p) {
		actual, e := filepath.EvalSymlinks(p)
		if e == nil {
			suffix, e := filepath.Rel(p, dir)
			return e == nil && !bundlePathWithin(v, filepath.Join(actual, suffix))
		}
		if !errors.Is(e, os.ErrNotExist) || filepath.Dir(p) == p {
			return false
		}
	}
}

type bundleKeyMode int

const (
	bundleKeyRead bundleKeyMode = iota
	bundleKeyIssue
	bundleKeyRotate
)

func bundleKey(vid, pid, vaultRoot string, mode bundleKeyMode) ([]byte, error) {
	dir, e := bundleKeyDir()
	if e != nil {
		return nil, e
	}
	if !bundleKeyOutsideVault(dir, vaultRoot) {
		return nil, errors.New("preview key directory must be outside vault")
	}
	if mode == bundleKeyIssue {
		if e = os.MkdirAll(dir, 0700); e != nil {
			return nil, e
		}
	}
	root, e := os.OpenRoot(dir)
	if errors.Is(e, os.ErrNotExist) && mode == bundleKeyRotate {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	defer root.Close()
	name := bundleSHA([]byte("vid:"+vid+"\x00pid:"+pid)) + ".key"
	read := func() ([]byte, error) {
		st, e := root.Lstat(name)
		if e != nil {
			return nil, e
		}
		if !st.Mode().IsRegular() || st.Size() != 32 {
			return nil, errBundleToken
		}
		key, e := root.ReadFile(name)
		if e == nil && len(key) != 32 {
			return nil, errBundleToken
		}
		return key, e
	}
	key, e := read()
	if mode == bundleKeyRead || mode == bundleKeyIssue && !errors.Is(e, os.ErrNotExist) {
		return key, e
	}
	if mode == bundleKeyRotate && errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	lock, e := bundleStoreFile(root, name+".lock", os.O_CREATE|os.O_RDWR)
	if e != nil {
		return nil, e
	}
	defer lock.Close()
	if e = bundleLock(lock); e != nil {
		return nil, e
	}
	if mode == bundleKeyIssue {
		if key, e = read(); !errors.Is(e, os.ErrNotExist) {
			return key, e
		}
	}
	key = make([]byte, 32)
	if _, e = rand.Read(key); e != nil {
		return nil, e
	}
	if e = vault.WriteFileAtomicRoot(root, name, key, 0600); e != nil {
		return nil, e
	}
	return key, nil
}
func bundleSign(p bundleToken, key []byte) string {
	b, _ := json.Marshal(p)
	body := bundleB64.EncodeToString(b)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	return body + "." + bundleB64.EncodeToString(mac.Sum(nil))
}
func verifyBundleToken(raw, vid, pid, vaultRoot string, now time.Time) (bundleToken, error) {
	var p bundleToken
	if len(raw) > 8192 || !bundleTokenText.MatchString(raw) {
		return p, errBundleToken
	}
	body, sig, _ := strings.Cut(raw, ".")
	provided, e := bundleB64.DecodeString(sig)
	if e != nil {
		return p, errBundleToken
	}
	key, e := bundleKey(vid, pid, vaultRoot, bundleKeyRead)
	if e != nil {
		return p, errBundleToken
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return p, errBundleToken
	}
	b, e := bundleB64.DecodeString(body)
	if e != nil {
		return p, errBundleToken
	}
	m, e := bundleJSON(b)
	identity := "vid"
	if pid != "" {
		identity = "pid"
	}
	if e != nil || !bundleFields(m, "v kind scope exp "+identity, "root") || json.Unmarshal(b, &p) != nil || p.V != 1 || p.VID != vid || p.PID != pid || p.Expires <= now.Unix() || !bundlePath(p.Scope) || !bundleEnum(p.Kind, "file", "bundle") || p.Kind == "file" && !strings.Contains(p.Scope, "/") || p.Root != "" && p.Root != "project" {
		return p, errBundleToken
	}
	return p, nil
}

func findContainingBundle(v *vault.Vault, dir string) *bundleManifest {
	for d := dir; d != "."; d = path.Dir(d) {
		if b, _ := loadBundle(v, d+"/"+bundleName, true); b != nil {
			return b
		}
	}
	return nil
}
func findContainingProjectBundle(v *vault.Vault, realVault, realProject, dir string) (*bundleManifest, string) {
	for d := dir; d != "."; d = path.Dir(d) {
		if b, _ := loadProjectBundle(v, realVault, realProject, d+"/"+bundleName, true); b != nil {
			return b, d
		}
	}
	return nil, ""
}
func bundleRealScope(v *vault.Vault, scope string) (string, error) {
	if !bundleVisible(v, scope) {
		return "", os.ErrNotExist
	}
	root, e := filepath.EvalSymlinks(v.Root())
	if e != nil {
		return "", e
	}
	dir, e := bundleContained(root, scope)
	if e != nil {
		return "", e
	}
	realDir, e := filepath.EvalSymlinks(dir)
	if e != nil {
		return "", e
	}
	rel, e := filepath.Rel(root, realDir)
	if e != nil || !bundleVisible(v, filepath.ToSlash(rel)) {
		return "", os.ErrNotExist
	}
	st, e := os.Stat(realDir)
	if e != nil || !st.IsDir() {
		return "", os.ErrNotExist
	}
	return realDir, nil
}
func bundleRealScopeProject(realVault, realProject, scope string) (string, string, error) {
	if realProject == "" || !bundlePath(scope) {
		return "", "", os.ErrNotExist
	}
	dir, e := bundleContained(realProject, scope)
	if e != nil {
		return "", "", e
	}
	realDir, e := filepath.EvalSymlinks(dir)
	if e != nil {
		return "", "", e
	}
	if !bundlePathWithin(realProject, realDir) || realDir == realProject || bundlePathWithin(realVault, realDir) {
		return "", "", os.ErrNotExist
	}
	rel, e := filepath.Rel(realProject, realDir)
	if e != nil {
		return "", "", e
	}
	canonical := filepath.ToSlash(rel)
	if !bundlePath(canonical) {
		return "", "", os.ErrNotExist
	}
	st, e := os.Stat(realDir)
	if e != nil || !st.IsDir() {
		return "", "", os.ErrNotExist
	}
	return realDir, canonical, nil
}
func (s *Server) resolveHTMLPreview(w http.ResponseWriter, v *vault.Vault, html string, p *bundleToken) (rel, digest string, ok bool) {
	realVault, e := filepath.EvalSymlinks(v.Root())
	if e != nil {
		bundleError(w, 404, "not_found")
		return "", "", false
	}
	realProject := resolveBundleProjectRoot(realVault, s.bundleProjectRoot())
	resolveVaultHTML := func(vh string) (string, string, bool) {
		if !bundleVisible(v, vh) {
			bundleError(w, 404, "not_found")
			return "", "", false
		}
		if !strings.EqualFold(path.Ext(vh), ".html") {
			bundleError(w, 422, "not_html")
			return "", "", false
		}
		dir := path.Dir(vh)
		var r, d string
		if b := findContainingBundle(v, dir); b != nil {
			p.Scope = b.Dir
			r = strings.TrimPrefix(vh, b.Dir+"/")
			if hash := b.live(v, bundleItem{Asset: r}); hash != nil {
				d = *hash
			}
		} else {
			if dir == "." || !strings.Contains(dir, "/") {
				abs, e := v.AssetAbsPath(vh)
				if e == nil {
					var st os.FileInfo
					st, e = os.Stat(abs)
					if e == nil && !st.Mode().IsRegular() {
						e = os.ErrNotExist
					}
				}
				if e != nil {
					bundleError(w, 404, "not_found")
					return "", "", false
				}
				bundleError(w, 422, "scope_too_broad")
				return "", "", false
			}
			p.Kind, p.Scope, r = "file", dir, path.Base(vh)
			if real, e := bundleRealScope(v, dir); e == nil {
				if hash := (&bundleManifest{Dir: dir, RealDir: real, InVault: true}).live(v, bundleItem{Asset: r}); hash != nil {
					d = *hash
				}
			}
		}
		if d == "" {
			bundleError(w, 404, "not_found")
			return "", "", false
		}
		return r, d, true
	}
	if vh, isMaxa := strings.CutPrefix(html, ".maxa/"); isMaxa {
		if realProject == "" || filepath.Join(realProject, ".maxa") != realVault {
			bundleError(w, 404, "not_found")
			return "", "", false
		}
		return resolveVaultHTML(vh)
	}
	if !bundlePath(html) {
		bundleError(w, 404, "not_found")
		return "", "", false
	}
	if realProject == "" {
		return resolveVaultHTML(html)
	}
	if abs, err := vault.SafeJoin(realVault, html); err == nil {
		if _, statErr := os.Lstat(abs); statErr == nil {
			return resolveVaultHTML(html)
		}
	} else {
		bundleError(w, 404, "not_found")
		return "", "", false
	}
	if !strings.EqualFold(path.Ext(html), ".html") {
		bundleError(w, 422, "not_html")
		return "", "", false
	}
	dir := path.Dir(html)
	if b, matchedDir := findContainingProjectBundle(v, realVault, realProject, dir); b != nil {
		rel = strings.TrimPrefix(html, matchedDir+"/")
		if b.InVault {
			p.Scope = b.Dir
		} else {
			p.Scope = b.RelDir
			p.Root = "project"
		}
		if hash := b.live(v, bundleItem{Asset: rel}); hash != nil {
			digest = *hash
		}
	} else {
		if dir == "." || !strings.Contains(dir, "/") {
			abs, err := bundleContained(realProject, html)
			if err == nil {
				resolved, err2 := filepath.EvalSymlinks(abs)
				if err2 == nil && bundlePathWithin(realProject, resolved) && !bundlePathWithin(realVault, resolved) {
					if st, err3 := os.Stat(resolved); err3 == nil && st.Mode().IsRegular() {
						bundleError(w, 422, "scope_too_broad")
						return "", "", false
					}
				}
			}
			bundleError(w, 404, "not_found")
			return "", "", false
		}
		if real, canonical, err := bundleRealScopeProject(realVault, realProject, dir); err == nil {
			p.Kind, p.Scope, p.Root, rel = "file", canonical, "project", path.Base(html)
			if hash := (&bundleManifest{Dir: canonical, RealDir: real, InVault: false}).live(v, bundleItem{Asset: rel}); hash != nil {
				digest = *hash
			}
		}
	}
	if digest == "" {
		bundleError(w, 404, "not_found")
		return "", "", false
	}
	return rel, digest, true
}
func (s *Server) bundlePreviewURL(w http.ResponseWriter, r *http.Request) {
	if !s.bundleGuard(w, r, false) {
		return
	}
	m, ok := bundleRequest(w, r)
	if !ok {
		return
	}
	if !bundleFields(m, "", "manifest html") || len(m) != 1 {
		bundleError(w, 400, "bad_request")
		return
	}
	v := s.currentVault()
	p := bundleToken{V: 1, Kind: "bundle", PID: s.projectID, Expires: time.Now().Add(bundleTokenTTL).Unix()}
	if p.PID == "" {
		var e error
		p.VID, e = bundleVaultID(v)
		if e != nil {
			bundleError(w, 500, "preview_unavailable")
			return
		}
	}
	var rel, digest string
	if id, ok := m["manifest"]; ok {
		name, ok := id.(string)
		if !ok {
			bundleError(w, 400, "bad_request")
			return
		}
		b := s.checkedBundle(w, name)
		if b == nil {
			return
		}
		if b.InVault {
			p.Scope = b.Dir
		} else {
			p.Scope = b.RelDir
			p.Root = "project"
		}
		if rel = bundleString(b.Doc["entry"]); rel != "" {
			if hash := b.live(v, bundleItem{Asset: rel}); hash != nil {
				digest = *hash
			}
		}
	} else {
		html, ok := m["html"].(string)
		if !ok {
			bundleError(w, 400, "bad_request")
			return
		}
		var resolved bool
		rel, digest, resolved = s.resolveHTMLPreview(w, v, html, &p)
		if !resolved {
			return
		}
	}
	key, e := bundleKey(p.VID, p.PID, v.Root(), bundleKeyIssue)
	if e != nil {
		bundleError(w, 500, "preview_unavailable")
		return
	}
	root := escapeExtensionPath(s.bundleBase()) + "/preview/" + bundleSign(p, key) + "/"
	var entry any
	if digest != "" {
		entry = root + escapeExtensionPath(rel) + "?v=" + digest[:16]
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, bundleObject{"root": root, "url": entry, "expiresAt": p.Expires * 1000})
}
func bundlePreviewParts(r *http.Request, base string) (string, string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return "", ""
	}
	suffix, ok := strings.CutPrefix(r.URL.Path, base+"/preview/")
	if !ok {
		return "", ""
	}
	rawPath := strings.ToLower(r.URL.EscapedPath())
	if strings.Contains(rawPath, "%2f") || strings.Contains(rawPath, "%5c") {
		return "", ""
	}
	token, rel, ok := strings.Cut(suffix, "/")
	if !ok {
		return "", ""
	}
	if rel != bundleBridgePath && !bundlePath(rel) {
		if _, ok := bundleVendorRel(rel); !ok {
			return "", ""
		}
	}
	return token, rel
}
func (s *Server) bundlePreview(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	vid, e := bundleVaultID(v)
	if e != nil {
		w.WriteHeader(404)
		return
	}
	token, rel := bundlePreviewParts(r, s.bundleBase())
	p, e := verifyBundleToken(token, vid, "", v.Root(), time.Now())
	if e != nil {
		w.WriteHeader(404)
		return
	}
	s.serveBundlePreview(w, r, v, token, rel, p)
}
func (s *Server) serveBundlePreview(w http.ResponseWriter, r *http.Request, v *vault.Vault, token, rel string, p bundleToken) {
	origin := bundleHTTPOrigin(s.requestOrigin(r))
	if origin == "" {
		w.WriteHeader(404)
		return
	}
	var real string
	inVault := p.Root != "project"
	if inVault {
		if p.Kind == "bundle" {
			b, _ := loadBundle(v, p.Scope+"/"+bundleName, true)
			if b == nil {
				w.WriteHeader(404)
				return
			}
			real = b.RealDir
		} else {
			var e error
			real, e = bundleRealScope(v, p.Scope)
			if e != nil {
				w.WriteHeader(404)
				return
			}
		}
	} else {
		projectRoot := s.bundleProjectRoot()
		realVault, e := filepath.EvalSymlinks(v.Root())
		realProject := resolveBundleProjectRoot(realVault, projectRoot)
		if e != nil || realProject == "" {
			w.WriteHeader(404)
			return
		}
		if p.Kind == "bundle" {
			b, _ := loadBundleFromRoots(v, projectRoot, p.Scope+"/"+bundleName, true, false, true)
			if b == nil || b.InVault {
				w.WriteHeader(404)
				return
			}
			real = b.RealDir
		} else {
			var e error
			real, _, e = bundleRealScopeProject(realVault, realProject, p.Scope)
			if e != nil {
				w.WriteHeader(404)
				return
			}
		}
	}
	var content interface {
		Read([]byte) (int, error)
		Seek(int64, int) (int64, error)
	}
	var hash string
	var mod time.Time
	query := r.URL.Query()
	versions, pinned := query["v"]
	if rel == bundleBridgePath {
		if p.Kind != "bundle" {
			w.WriteHeader(404)
			return
		}
		content = bytes.NewReader(bundleBridge)
		if pinned {
			hash = bundleSHA(bundleBridge)
		}
	} else if sub, ok := bundleVendorRel(rel); ok {
		f, e := bundleVendorRoot.Open(sub)
		if e != nil {
			w.WriteHeader(404)
			return
		}
		defer f.Close()
		info, e := f.Stat()
		if e != nil || !info.Mode().IsRegular() {
			w.WriteHeader(404)
			return
		}
		rs, ok := f.(io.ReadSeeker)
		if !ok {
			w.WriteHeader(404)
			return
		}
		content = rs
		if pinned {
			hash, ok = bundleVendorHashes[sub]
			if !ok {
				w.WriteHeader(404)
				return
			}
		}
	} else {
		f, e := bundleOpenInDir(v, inVault, p.Scope, real, rel)
		if e != nil {
			w.WriteHeader(404)
			return
		}
		defer f.Close()
		info, e := f.Stat()
		if e != nil {
			w.WriteHeader(404)
			return
		}
		mod = info.ModTime()
		content = f
		if pinned {
			hash, e = bundleFileSHA(f)
			if e != nil {
				w.WriteHeader(404)
				return
			}
		}
	}
	h := w.Header()
	prefix := origin + escapeExtensionPath(s.bundleBase()) + "/preview/" + token + "/"
	// A single pass prevents inserted host strings from being substituted again.
	h.Set("Content-Security-Policy", strings.NewReplacer(" P", " "+prefix, " A", " "+origin).Replace(bundleCSP))
	h.Set("Access-Control-Allow-Origin", "*")
	h.Del("Access-Control-Allow-Credentials")
	h.Set("Access-Control-Expose-Headers", "Content-Range, Accept-Ranges")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if pinned && (len(versions) != 1 || versions[0] != hash[:16]) {
		bundleError(w, 409, "asset_version_mismatch")
		return
	}
	mime := bundleMIME[strings.ToLower(path.Ext(rel))]
	if mime == "" {
		mime = "application/octet-stream"
	}
	h.Set("Content-Type", mime)
	http.ServeContent(bundlePreviewWriter{w}, r, rel, mod, content)
}

// ServeContent strips Cache-Control on range errors unless restored at write.
type bundlePreviewWriter struct{ http.ResponseWriter }

func (w bundlePreviewWriter) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(status)
}

func (s *Server) rotateBundleKeys() error {
	if s.host == nil {
		v := s.currentVault()
		if v == nil {
			return nil
		}
		id, e := bundleVaultID(v)
		if e != nil {
			return e
		}
		_, e = bundleKey(id, "", v.Root(), bundleKeyRotate)
		return e
	}
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	for _, e := range s.host.entries {
		root := filepath.Join(e.ProjectRoot, ".maxa")
		if _, err := os.Stat(root); err != nil {
			continue
		}
		if _, err := bundleKey("", e.ProjectID, root, bundleKeyRotate); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) isBundlePreviewPath(p string) bool {
	p = strings.TrimPrefix(p, s.bundleBase())
	if s.host != nil && s.projectID == "" && strings.HasPrefix(p, "/p/") {
		_, p, _ = strings.Cut(strings.TrimPrefix(p, "/p/"), "/")
		p = "/" + p
	}
	return p == "/preview" || strings.HasPrefix(p, "/preview/")
}

func (s *Server) serveProjectBundlePreview(w http.ResponseWriter, r *http.Request, slug, base string) {
	t, rel := bundlePreviewParts(r, base)
	if t == "" {
		w.WriteHeader(404)
		return
	}
	h := s.host
	_ = h.reload()
	h.mu.Lock()
	var e *projectEntry
	for _, candidate := range h.entries {
		if candidate.Slug == slug {
			e = candidate
			break
		}
	}
	if h.closed || e == nil || !e.Enabled {
		h.mu.Unlock()
		w.WriteHeader(404)
		return
	}
	root := filepath.Join(e.ProjectRoot, ".maxa")
	// Authenticate the capability before calling openLocked or creating a watcher.
	p, err := verifyBundleToken(t, "", e.ProjectID, "", time.Now())
	if err != nil || projectAvailable(e) != "" {
		h.mu.Unlock()
		w.WriteHeader(404)
		return
	}
	keyDir, err := bundleKeyDir()
	if err != nil || !bundleKeyOutsideVault(keyDir, root) {
		h.mu.Unlock()
		w.WriteHeader(404)
		return
	}
	rt, err := h.openLocked(e)
	if err != nil {
		h.mu.Unlock()
		w.WriteHeader(404)
		return
	}
	rt.requests.Add(1)
	h.mu.Unlock()
	defer rt.requests.Done()
	rt.server.serveBundlePreview(w, r, rt.server.currentVault(), t, rel, p)
}
