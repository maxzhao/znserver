package httpserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ZenNotes/znserver/internal/vault"
)

const bundleName = "zenbundle.json"
const bundleMaxManifest = 256 << 10

var bundleID = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
var bundleHex = regexp.MustCompile(`^[0-9a-f]{64}$`)
var bundleUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var errBundleJSON = errors.New("invalid strict JSON")

type bundleObject = map[string]any

// Preserve number spelling and reject duplicate keys at all levels before validation.
func bundleJSON(b []byte) (bundleObject, error) {
	if !utf8.Valid(b) {
		return nil, errBundleJSON
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := bundleJSONValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, errBundleJSON
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errBundleJSON
	}
	return m, nil
}
func bundleJSONValue(d *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, errBundleJSON
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t {
	case json.Delim('{'):
		m := bundleObject{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return nil, e
			}
			key, ok := k.(string)
			if !ok {
				return nil, errBundleJSON
			}
			if _, found := m[key]; found {
				return nil, errBundleJSON
			}
			v, e := bundleJSONValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			m[key] = v
		}
		t, err = d.Token()
		if err != nil || t != json.Delim('}') {
			return nil, errBundleJSON
		}
		return m, nil
	case json.Delim('['):
		a := []any{}
		for d.More() {
			v, e := bundleJSONValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		t, err = d.Token()
		if err != nil || t != json.Delim(']') {
			return nil, errBundleJSON
		}
		return a, nil
	default:
		return t, nil
	}
}
func bundleFields(m bundleObject, required, optional string) bool {
	if m == nil {
		return false
	}
	req, opt := strings.Fields(required), strings.Fields(optional)
	for _, k := range req {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	for k, v := range m {
		if v == nil && k != "scope" || !slices.Contains(req, k) && !slices.Contains(opt, k) {
			return false
		}
	}
	return true
}
func bundleString(v any) string { s, _ := v.(string); return s }
func bundleText(v any, min, max int) bool {
	s, ok := v.(string)
	n := utf8.RuneCountInString(s)
	return ok && min <= n && n <= max
}
func bundleInt(v any) int64 {
	n, ok := v.(json.Number)
	if !ok {
		return -1
	}
	i, e := n.Int64()
	if e != nil || i < 0 {
		return -1
	}
	return i
}
func bundleEnum(v any, options ...string) bool { return slices.Contains(options, bundleString(v)) }
func bundleOptional(m bundleObject, k string, valid func(any) bool) bool {
	v, ok := m[k]
	return !ok || valid(v)
}
func bundleSHA(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func bundleScopeCanonical(purpose string, required []string) string {
	ids := slices.Clone(required)
	slices.Sort(ids)
	return purpose + "\n" + strings.Join(ids, "\n")
}
func bundlePath(rel string) bool {
	if len(rel) == 0 || len(rel) > 1024 || !utf8.ValidString(rel) {
		return false
	}
	for _, s := range strings.Split(rel, "/") {
		if s == "" || strings.HasPrefix(s, ".") || s == "__zen" || strings.ContainsAny(s, `\:`) {
			return false
		}
		for _, c := range s {
			if c < 32 || c == 127 {
				return false
			}
		}
	}
	return true
}

// Project-relative safe path for optional manifest doc links.
// Allows a leading ".maxa/" segment while forbidding "..", leading "/", and hidden/reserved segments.
func bundleDocPath(rel string) bool {
	if len(rel) == 0 || len(rel) > 1024 || !utf8.ValidString(rel) {
		return false
	}
	segs := strings.Split(rel, "/")
	if len(segs) == 1 && segs[0] == ".maxa" {
		return false
	}
	for i, s := range segs {
		if s == "" || s == "." || s == ".." || s == "__zen" || strings.ContainsAny(s, `\:`) {
			return false
		}
		if strings.HasPrefix(s, ".") && !(i == 0 && s == ".maxa") {
			return false
		}
		for _, c := range s {
			if c < 32 || c == 127 {
				return false
			}
		}
	}
	return true
}

func bundleValidTags(v any) bool {
	a, ok := v.([]any)
	if !ok || len(a) > 32 {
		return false
	}
	for _, raw := range a {
		s, ok := raw.(string)
		if !ok || s != strings.TrimSpace(s) {
			return false
		}
		n := utf8.RuneCountInString(s)
		if n < 1 || n > 64 {
			return false
		}
	}
	return true
}

var bundleMIME = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".json": "application/json", ".txt": "text/plain; charset=utf-8", ".md": "text/markdown; charset=utf-8",
	".wav": "audio/wav", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".mp3": "audio/mpeg", ".flac": "audio/flac", ".m4a": "audio/mp4",
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif", ".svg": "image/svg+xml",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".glb": "model/gltf-binary", ".gltf": "model/gltf+json", ".wasm": "application/wasm", ".woff2": "font/woff2", ".woff": "font/woff", ".ttf": "font/ttf",
}

func bundleKind(asset string) string {
	ext := strings.ToLower(path.Ext(asset))
	switch ext {
	case ".glb", ".gltf":
		return "model"
	}
	kind, _, _ := strings.Cut(bundleMIME[ext], "/")
	switch kind {
	case "audio", "video", "image":
		return kind
	}
	return "file"
}

type bundleItem struct {
	ID       string `json:"id"`
	Asset    string `json:"asset"`
	SHA      string `json:"sha256"`
	Kind     string `json:"kind"`
	Review   string `json:"review"`
	Duration *int64 `json:"duration_ms"`
}
type bundleReviewConfig struct {
	Purpose      string   `json:"purpose"`
	Decisions    []string `json:"decisions"`
	NoteRequired []string `json:"note_required"`
}
type bundleManifest struct {
	Items                 []bundleItem        `json:"items"`
	Review                *bundleReviewConfig `json:"review"`
	Dir, RealDir, Version string              `json:"-"`
	Doc                   bundleObject        `json:"-"`
	Scope                 *string             `json:"-"`
	InVault               bool                `json:"-"`
	VaultRealRoot         string              `json:"-"`
	ProjectRealRoot       string              `json:"-"`
	RelDir                string              `json:"-"`
}

func (b *bundleManifest) item(id string) *bundleItem {
	for i := range b.Items {
		if b.Items[i].ID == id {
			return &b.Items[i]
		}
	}
	return nil
}

func bundleValidateFields(m bundleObject) bool {
	text120 := func(v any) bool { return bundleText(v, 1, 120) }
	text := func(v any) bool { return bundleText(v, 0, len(bundleString(v))) }
	text500 := func(v any) bool { return bundleText(v, 0, 500) }
	imagePath := func(v any) bool { return bundleKind(bundleString(v)) == "image" }
	nonneg := func(v any) bool { return bundleInt(v) >= 0 }
	if !bundleFields(m, "schema title", "items entry source review description icon preview tags doc") ||
		!text120(m["title"]) ||
		!bundleOptional(m, "entry", func(v any) bool { return strings.EqualFold(path.Ext(bundleString(v)), ".html") }) ||
		!bundleOptional(m, "source", text) ||
		!bundleOptional(m, "description", text500) ||
		!bundleOptional(m, "icon", imagePath) ||
		!bundleOptional(m, "preview", imagePath) ||
		!bundleOptional(m, "tags", bundleValidTags) ||
		!bundleOptional(m, "doc", text) {
		return false
	}
	review, hasReview := m["review"]
	if hasReview {
		r, _ := review.(map[string]any)
		if !bundleFields(r, "purpose label decisions note_required", "") || !bundleEnum(r["purpose"], "release", "final") || !text120(r["label"]) {
			return false
		}
		decisions, ok := r["decisions"].([]any)
		if !ok {
			return false
		}
		notes, ok := r["note_required"].([]any)
		if !ok {
			return false
		}
		ds := map[string]bool{}
		for _, d := range decisions {
			s := bundleString(d)
			if !bundleEnum(d, "approve", "revise", "reject") || ds[s] {
				return false
			}
			ds[s] = true
		}
		if !ds["approve"] {
			return false
		}
		for _, n := range notes {
			s := bundleString(n)
			if !ds[s] {
				return false
			}
			delete(ds, s)
		}
	}
	hasEntry := bundleString(m["entry"]) != ""
	rawItems, hasItems := m["items"]
	if !hasItems {
		return hasEntry && !hasReview
	}
	items, ok := rawItems.([]any)
	if !ok || len(items) > 200 {
		return false
	}
	if len(items) == 0 {
		return hasEntry && !hasReview
	}
	ids := map[string]bool{}
	required := false
	for _, x := range items {
		i, _ := x.(map[string]any)
		if !bundleFields(i, "id asset sha256", "label kind review duration_ms cues") || !text(i["asset"]) || !bundleHex.MatchString(bundleString(i["sha256"])) || !bundleOptional(i, "label", text120) || !bundleOptional(i, "duration_ms", nonneg) {
			return false
		}
		id := bundleString(i["id"])
		if !bundleID.MatchString(id) || ids[id] {
			return false
		}
		ids[id] = true
		kind := bundleString(i["kind"])
		if _, ok := i["kind"]; ok {
			if !bundleEnum(kind, "audio", "image", "video", "sprite", "model", "file") {
				return false
			}
		} else {
			kind = bundleKind(bundleString(i["asset"]))
		}
		if r, ok := i["review"]; ok && (!hasReview || !bundleEnum(r, "required", "reference")) {
			return false
		}
		if bundleString(i["review"]) != "reference" {
			required = true
		}
		if cues, ok := i["cues"]; ok {
			a, ok := cues.([]any)
			if !ok || len(a) < 1 || len(a) > 16 || !bundleEnum(kind, "audio", "video") {
				return false
			}
			for _, c := range a {
				cue, _ := c.(map[string]any)
				s := bundleInt(cue["start_ms"])
				d := bundleInt(i["duration_ms"])
				if !bundleFields(cue, "start_ms label", "") || s < 0 || d >= 0 && s > d || !bundleText(cue["label"], 1, 60) {
					return false
				}
			}
		}
	}
	return !hasReview || required
}

// Paths may be missing, but a symlink may never leave the scope or resolve
// to a hidden/reserved component. SafeJoin verifies existing components.
func bundleContained(realDir, rel string) (string, error) {
	if !bundlePath(rel) {
		return "", vault.ErrPathEscape
	}
	abs, err := vault.SafeJoin(realDir, rel)
	if err != nil {
		return "", err
	}
	// Inspect the nearest existing prefix even if the file is missing.
	for p := abs; p != realDir; p = filepath.Dir(p) {
		actual, e := filepath.EvalSymlinks(p)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return "", e
		}
		r, e := filepath.Rel(realDir, actual)
		if e != nil || r != "." && !bundlePath(filepath.ToSlash(r)) {
			return "", vault.ErrPathEscape
		}
		break
	}
	return abs, nil
}
func bundleVisible(v *vault.Vault, rel string) bool { return bundlePath(rel) && !v.IsExcluded(rel) }
func bundleOpen(v *vault.Vault, dir, realDir, rel string) (*os.File, error) {
	return bundleOpenInDir(v, true, dir, realDir, rel)
}
func bundleOpenInDir(v *vault.Vault, inVault bool, dir, realDir, rel string) (*os.File, error) {
	if inVault {
		if !bundleVisible(v, dir+"/"+rel) {
			return nil, os.ErrNotExist
		}
	} else if !bundlePath(rel) {
		return nil, os.ErrNotExist
	}
	abs, err := bundleContained(realDir, rel)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(realDir, resolved)
	if err != nil || !bundlePath(filepath.ToSlash(relative)) {
		return nil, os.ErrNotExist
	}
	if inVault {
		if !bundleVisible(v, dir+"/"+filepath.ToSlash(relative)) {
			return nil, os.ErrNotExist
		}
		vr, err := filepath.EvalSymlinks(v.Root())
		if err != nil {
			return nil, err
		}
		vrRel, err := filepath.Rel(vr, resolved)
		if err != nil || !bundleVisible(v, filepath.ToSlash(vrRel)) {
			return nil, os.ErrNotExist
		}
	}
	root, err := os.OpenRoot(realDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Stat(relative)
	if err != nil || !info.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	f, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	if info, err = f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, os.ErrNotExist
	}
	return f, nil
}
func bundleFileSHA(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func (b *bundleManifest) openFile(v *vault.Vault, rel string) (*os.File, error) {
	return bundleOpenInDir(v, b.InVault, b.Dir, b.RealDir, rel)
}
func (b *bundleManifest) live(v *vault.Vault, i bundleItem) *string {
	f, err := b.openFile(v, i.Asset)
	if err != nil {
		return nil
	}
	defer f.Close()
	hash, err := bundleFileSHA(f)
	if err != nil {
		return nil
	}
	return &hash
}
func (b *bundleManifest) manifestID() string {
	if !b.InVault && b.RelDir != "" {
		return b.RelDir + "/" + bundleName
	}
	return b.Dir + "/" + bundleName
}

func (s *Server) bundleProjectRoot() string {
	if s.projectRoot != "" {
		return s.projectRoot
	}
	v := s.currentVault()
	if v == nil {
		return ""
	}
	realVault, err := filepath.EvalSymlinks(v.Root())
	if err != nil {
		return ""
	}
	if filepath.Base(realVault) == ".maxa" {
		return filepath.Dir(realVault)
	}
	return ""
}
func (s *Server) loadBundle(id string, checkAncestors bool) (*bundleManifest, string) {
	return loadBundleFromRoots(s.currentVault(), s.bundleProjectRoot(), id, checkAncestors, true, true)
}

func resolveBundleProjectRoot(realVault, projectRoot string) string {
	if projectRoot == "" {
		return ""
	}
	rp, err := filepath.EvalSymlinks(projectRoot)
	if err != nil || rp == realVault || !bundlePathWithin(rp, realVault) {
		return ""
	}
	return rp
}

// Empty code with a nil manifest means not recognized/visible.
func loadBundle(v *vault.Vault, id string, checkAncestors bool) (*bundleManifest, string) {
	return loadBundleFromRoots(v, "", id, checkAncestors, true, false)
}

func loadBundleFromRoots(v *vault.Vault, projectRoot, id string, checkAncestors, allowVault, allowProject bool) (*bundleManifest, string) {
	if v == nil || path.Base(id) != bundleName {
		return nil, ""
	}
	realVault, e := filepath.EvalSymlinks(v.Root())
	if e != nil {
		return nil, ""
	}
	realProject := resolveBundleProjectRoot(realVault, projectRoot)
	if vaultID, ok := strings.CutPrefix(id, ".maxa/"); ok {
		if !allowVault || realProject == "" || filepath.Join(realProject, ".maxa") != realVault {
			return nil, ""
		}
		return loadVaultBundle(v, realVault, realProject, vaultID, checkAncestors)
	}
	if !bundlePath(id) {
		return nil, ""
	}
	if allowVault {
		abs, err := vault.SafeJoin(realVault, id)
		if err != nil {
			return nil, ""
		}
		if _, err = os.Lstat(abs); err == nil {
			return loadVaultBundle(v, realVault, realProject, id, checkAncestors)
		}
	}
	if allowProject && realProject != "" {
		return loadProjectBundle(v, realVault, realProject, id, checkAncestors)
	}
	return nil, ""
}

func loadVaultBundle(v *vault.Vault, realVault, realProject, id string, checkAncestors bool) (*bundleManifest, string) {
	if v == nil || path.Base(id) != bundleName || !bundleVisible(v, id) {
		return nil, ""
	}
	dir := path.Dir(id)
	if dir != "." && !bundleVisible(v, dir) {
		return nil, ""
	}
	abs, e := vault.SafeJoin(realVault, id)
	if e != nil {
		return nil, ""
	}
	st, e := os.Lstat(abs)
	if e != nil || !st.Mode().IsRegular() {
		return nil, ""
	}
	if dir == "." {
		return nil, "bad_path"
	}
	realDir, e := filepath.EvalSymlinks(filepath.Dir(abs))
	if e != nil {
		return nil, ""
	}
	r, e := filepath.Rel(realVault, realDir)
	if e != nil || !bundleVisible(v, filepath.ToSlash(r)) || !bundleVisible(v, filepath.ToSlash(r)+"/"+bundleName) {
		return nil, ""
	}
	f, e := bundleOpenInDir(v, true, dir, realDir, bundleName)
	if e != nil {
		return nil, "bad_schema"
	}
	defer f.Close()
	b, code := parseBundleManifest(f, dir, realDir, true, realVault, realProject, "")
	if code != "" {
		return nil, code
	}
	if checkAncestors {
		for p := path.Dir(dir); p != "."; p = path.Dir(p) {
			if a, _ := loadVaultBundle(v, realVault, realProject, p+"/"+bundleName, false); a != nil {
				return nil, "nested_bundle"
			}
		}
	}
	return b, ""
}

func loadProjectBundle(v *vault.Vault, realVault, realProject, id string, checkAncestors bool) (*bundleManifest, string) {
	if v == nil || realProject == "" || path.Base(id) != bundleName || !bundlePath(id) {
		return nil, ""
	}
	abs, e := vault.SafeJoin(realProject, id)
	if e != nil {
		return nil, ""
	}
	st, e := os.Lstat(abs)
	if e != nil || !st.Mode().IsRegular() {
		return nil, ""
	}
	dir := path.Dir(id)
	if dir == "." {
		return nil, "bad_path"
	}
	realDir, e := filepath.EvalSymlinks(filepath.Dir(abs))
	if e != nil {
		return nil, ""
	}
	if !bundlePathWithin(realProject, realDir) || realDir == realProject {
		return nil, ""
	}
	if bundlePathWithin(realVault, realDir) {
		vrRel, e := filepath.Rel(realVault, realDir)
		if e != nil {
			return nil, ""
		}
		vrPosix := filepath.ToSlash(vrRel)
		if vrPosix == "." {
			return nil, "bad_path"
		}
		return loadVaultBundle(v, realVault, realProject, vrPosix+"/"+bundleName, checkAncestors)
	}
	rel, e := filepath.Rel(realProject, realDir)
	if e != nil {
		return nil, ""
	}
	canonicalRel := filepath.ToSlash(rel)
	if !bundlePath(canonicalRel) {
		return nil, ""
	}
	f, e := bundleOpenInDir(v, false, dir, realDir, bundleName)
	if e != nil {
		return nil, "bad_schema"
	}
	defer f.Close()
	b, code := parseBundleManifest(f, dir, realDir, false, realVault, realProject, canonicalRel)
	if code != "" {
		return nil, code
	}
	if checkAncestors {
		for _, base := range []string{dir, canonicalRel} {
			for p := path.Dir(base); p != "."; p = path.Dir(p) {
				if a, _ := loadProjectBundle(v, realVault, realProject, p+"/"+bundleName, false); a != nil {
					return nil, "nested_bundle"
				}
			}
		}
	}
	return b, ""
}

func parseBundleManifest(f *os.File, dir, realDir string, inVault bool, realVault, realProject, canonicalRel string) (*bundleManifest, string) {
	data, e := io.ReadAll(io.LimitReader(f, bundleMaxManifest+1))
	if e != nil || len(data) > bundleMaxManifest {
		return nil, "bad_schema"
	}
	doc, e := bundleJSON(data)
	if e != nil || doc["schema"] != "zennotes.bundle/v1" {
		return nil, "bad_schema"
	}
	if !bundleValidateFields(doc) {
		return nil, "bad_field"
	}
	b := &bundleManifest{
		Dir:             dir,
		RealDir:         realDir,
		Version:         bundleSHA(data),
		Doc:             doc,
		InVault:         inVault,
		VaultRealRoot:   realVault,
		ProjectRealRoot: realProject,
		RelDir:          canonicalRel,
	}
	if e = json.Unmarshal(data, b); e != nil {
		return nil, "bad_field"
	}
	var paths []string
	for _, k := range []string{"entry", "source", "icon", "preview"} {
		if q, ok := doc[k]; ok {
			paths = append(paths, bundleString(q))
		}
	}
	var required []string
	for j := range b.Items {
		i := &b.Items[j]
		paths = append(paths, i.Asset)
		if i.Kind == "" {
			i.Kind = bundleKind(i.Asset)
		}
		if b.Review != nil {
			if i.Review == "" {
				i.Review = "required"
			}
			if i.Review == "required" {
				required = append(required, i.ID)
			}
		}
	}
	for _, p := range paths {
		if _, e = bundleContained(realDir, p); e != nil {
			return nil, "bad_path"
		}
	}
	if q, ok := doc["doc"]; ok {
		if !bundleDocPath(bundleString(q)) {
			return nil, "bad_path"
		}
	}
	if b.Review != nil {
		hash := bundleSHA([]byte(bundleScopeCanonical(b.Review.Purpose, required)))
		b.Scope = &hash
	}
	return b, ""
}
