package vault

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	MaxProjectMetaBytes     int64 = 128 << 10
	MaxBrandIconBytes       int64 = 2 << 20
	MaxBrandPreviewBytes    int64 = 10 << 20
	DefaultBrandIconPath          = "icon.png"
	DefaultBrandPreviewPath       = "preview.png"
	BrandKindIcon                 = "icon"
	BrandKindPreview              = "preview"
)

var (
	ErrInvalidBrandKind  = errors.New("invalid brand asset kind")
	ErrInvalidBrandAsset = errors.New("invalid brand asset")
)

type BrandAsset struct {
	RelPath string
	MIME    string
	Size    int64
	ModTime time.Time
	Version string
}

type ProjectBrand struct {
	Name    string
	Alias   string
	Icon    *BrandAsset
	Preview *BrandAsset
}

type brandFileFP struct {
	mtimeNS int64
	size    int64
	dev     uint64
	ino     uint64
	hasID   bool
}

func makeBrandFileFP(info fs.FileInfo) brandFileFP {
	dev, ino, hasID := brandFileIdentity(info)
	return brandFileFP{
		mtimeNS: info.ModTime().UnixNano(),
		size:    info.Size(),
		dev:     dev,
		ino:     ino,
		hasID:   hasID,
	}
}

func (a brandFileFP) matches(b brandFileFP) bool {
	return a.hasID && b.hasID && a.mtimeNS == b.mtimeNS && a.size == b.size && a.dev == b.dev && a.ino == b.ino
}

type brandAssetSpec struct {
	explicit bool
	valid    bool
	rel      string
}

type parsedProjectMeta struct {
	ok      bool
	name    string
	alias   string
	icon    brandAssetSpec
	preview brandAssetSpec
}

type cachedBrandAsset struct {
	rel   string
	fp    brandFileFP
	asset *BrandAsset
}

type brandCacheEntry struct {
	vaultFP    brandFileFP
	metaExists bool
	metaFP     brandFileFP
	meta       parsedProjectMeta
	icon       cachedBrandAsset
	preview    cachedBrandAsset
}

// BrandCache caches read-only project .maxa/_meta.yaml brand metadata and
// validated bitmap asset fingerprints keyed by canonical vault directory path.
type BrandCache struct {
	mu      sync.Mutex
	entries map[string]*brandCacheEntry
}

func NewBrandCache() *BrandCache {
	return &BrandCache{entries: map[string]*brandCacheEntry{}}
}

func (c *BrandCache) Prune(keep map[string]bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if !keep[k] {
			delete(c.entries, k)
		}
	}
}

func BrandKindLimits(kind string) (defaultRel string, maxBytes int64, ok bool) {
	switch kind {
	case BrandKindIcon:
		return DefaultBrandIconPath, MaxBrandIconBytes, true
	case BrandKindPreview:
		return DefaultBrandPreviewPath, MaxBrandPreviewBytes, true
	default:
		return "", 0, false
	}
}

func validateBrandLabel(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	if utf8.RuneCountInString(trimmed) > 64 || len(utf16.Encode([]rune(trimmed))) > 64 {
		return "", false
	}
	return trimmed, true
}

func brandExtMIME(rel string) (string, bool) {
	switch strings.ToLower(path.Ext(rel)) {
	case ".png":
		return "image/png", true
	case ".webp":
		return "image/webp", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	default:
		return "", false
	}
}

// ValidateBrandRelPath checks that raw is a canonical vault-relative POSIX path
// pointing to an allowed bitmap extension outside sensitive/runtime locations.
func ValidateBrandRelPath(raw string) (string, string, bool) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", "", false
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "~") {
		return "", "", false
	}
	if strings.ContainsAny(raw, "\\:") {
		return "", "", false
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", "", false
		}
	}
	segs := strings.Split(raw, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", false
		}
	}
	first := segs[0]
	if strings.EqualFold(first, "_meta.yaml") ||
		strings.EqualFold(first, ".git") ||
		strings.EqualFold(first, ".zennotes") ||
		strings.EqualFold(first, "history") ||
		strings.EqualFold(first, "tmp") {
		return "", "", false
	}
	if IsBundlePrivatePath(raw) {
		return "", "", false
	}
	mimeType, ok := brandExtMIME(raw)
	if !ok {
		return "", "", false
	}
	return raw, mimeType, true
}

func sniffBrandMIME(hdr []byte) string {
	if len(hdr) >= 8 && bytes.Equal(hdr[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png"
	}
	if len(hdr) >= 3 && hdr[0] == 0xff && hdr[1] == 0xd8 && hdr[2] == 0xff {
		return "image/jpeg"
	}
	if len(hdr) >= 12 && bytes.Equal(hdr[:4], []byte("RIFF")) && bytes.Equal(hdr[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	return ""
}

func brandVersion(info fs.FileInfo) string {
	return fmt.Sprintf("%x-%x", uint64(info.ModTime().UnixNano()), info.Size())
}

func (s brandAssetSpec) candidate(defaultRel string) string {
	if !s.explicit {
		return defaultRel
	}
	if !s.valid {
		return ""
	}
	return s.rel
}

func parseProjectMetaYAML(raw []byte) parsedProjectMeta {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc, extra yaml.Node
	err := dec.Decode(&doc)
	if errors.Is(err, io.EOF) {
		return parsedProjectMeta{ok: true}
	}
	if err != nil || dec.Decode(&extra) != io.EOF {
		return parsedProjectMeta{ok: false}
	}
	if len(doc.Content) == 0 || doc.Content[0].Tag == "!!null" {
		return parsedProjectMeta{ok: true}
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return parsedProjectMeta{ok: false}
	}
	out := parsedProjectMeta{ok: true}
	seen := map[string]bool{}
	for i := 0; i < len(mapping.Content); i += 2 {
		keyNode := mapping.Content[i]
		valNode := mapping.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" {
			continue
		}
		key := keyNode.Value
		if key != "name" && key != "alias" && key != "icon" && key != "preview" {
			continue
		}
		if seen[key] {
			return parsedProjectMeta{ok: false}
		}
		seen[key] = true
		switch key {
		case "name":
			if valNode.Kind == yaml.ScalarNode && valNode.Tag == "!!str" {
				if v, ok := validateBrandLabel(valNode.Value); ok {
					out.name = v
				}
			}
		case "alias":
			if valNode.Kind == yaml.ScalarNode && valNode.Tag == "!!str" {
				if v, ok := validateBrandLabel(valNode.Value); ok {
					out.alias = v
				}
			}
		case "icon":
			out.icon.explicit = true
			if valNode.Kind == yaml.ScalarNode && valNode.Tag == "!!str" {
				if rel, _, ok := ValidateBrandRelPath(valNode.Value); ok {
					out.icon.valid = true
					out.icon.rel = rel
				}
			}
		case "preview":
			out.preview.explicit = true
			if valNode.Kind == yaml.ScalarNode && valNode.Tag == "!!str" {
				if rel, _, ok := ValidateBrandRelPath(valNode.Value); ok {
					out.preview.valid = true
					out.preview.rel = rel
				}
			}
		}
	}
	return out
}

func openVaultRootNoSymlink(vaultDir string) (*os.Root, brandFileFP, error) {
	info, err := os.Lstat(vaultDir)
	if err != nil {
		return nil, brandFileFP{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, brandFileFP{}, ErrInvalidBrandAsset
	}
	root, err := os.OpenRoot(vaultDir)
	if err != nil {
		return nil, brandFileFP{}, err
	}
	return root, makeBrandFileFP(info), nil
}

func statMetaFile(root *os.Root) (exists bool, info fs.FileInfo, ok bool) {
	st, err := root.Lstat("_meta.yaml")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, true
	}
	if err != nil {
		return true, nil, false
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() || st.Size() > MaxProjectMetaBytes {
		return true, st, false
	}
	return true, st, true
}

func readMetaFile(root *os.Root, linfo fs.FileInfo) parsedProjectMeta {
	f, err := root.Open("_meta.yaml")
	if err != nil {
		return parsedProjectMeta{ok: false}
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil || !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() || finfo.Size() > MaxProjectMetaBytes {
		return parsedProjectMeta{ok: false}
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxProjectMetaBytes+1))
	if err != nil || int64(len(raw)) > MaxProjectMetaBytes {
		return parsedProjectMeta{ok: false}
	}
	return parseProjectMetaYAML(raw)
}

func lstatBrandChain(root *os.Root, rel string, maxBytes int64) (fs.FileInfo, bool) {
	if _, _, ok := ValidateBrandRelPath(rel); !ok {
		return nil, false
	}
	segs := strings.Split(rel, "/")
	prefix := ""
	for i, seg := range segs {
		if i == 0 {
			prefix = seg
		} else {
			prefix += "/" + seg
		}
		info, err := root.Lstat(prefix)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, false
		}
		if i < len(segs)-1 {
			if !info.IsDir() {
				return nil, false
			}
			continue
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
			return nil, false
		}
		return info, true
	}
	return nil, false
}

func openBrandFileStrict(root *os.Root, rel string, maxBytes int64) (*os.File, BrandAsset, error) {
	cleanRel, expectedMIME, ok := ValidateBrandRelPath(rel)
	if !ok {
		return nil, BrandAsset{}, ErrInvalidBrandAsset
	}
	linfo, ok := lstatBrandChain(root, cleanRel, maxBytes)
	if !ok {
		return nil, BrandAsset{}, os.ErrNotExist
	}
	f, err := root.Open(cleanRel)
	if err != nil {
		return nil, BrandAsset{}, err
	}
	finfo, err := f.Stat()
	if err != nil || !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() || finfo.Size() <= 0 || finfo.Size() > maxBytes {
		_ = f.Close()
		return nil, BrandAsset{}, ErrInvalidBrandAsset
	}
	var hdr [16]byte
	n, err := f.ReadAt(hdr[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = f.Close()
		return nil, BrandAsset{}, err
	}
	if sniffBrandMIME(hdr[:n]) != expectedMIME {
		_ = f.Close()
		return nil, BrandAsset{}, ErrInvalidBrandAsset
	}
	return f, BrandAsset{
		RelPath: cleanRel,
		MIME:    expectedMIME,
		Size:    finfo.Size(),
		ModTime: finfo.ModTime(),
		Version: brandVersion(finfo),
	}, nil
}

func resolveCachedAsset(root *os.Root, spec brandAssetSpec, defaultRel string, maxBytes int64, prev cachedBrandAsset) cachedBrandAsset {
	rel := spec.candidate(defaultRel)
	if rel == "" {
		return cachedBrandAsset{}
	}
	linfo, ok := lstatBrandChain(root, rel, maxBytes)
	if !ok {
		return cachedBrandAsset{}
	}
	fp := makeBrandFileFP(linfo)
	if prev.rel == rel && prev.fp.matches(fp) {
		return prev
	}
	f, asset, err := openBrandFileStrict(root, rel, maxBytes)
	if err != nil {
		return cachedBrandAsset{rel: rel, fp: fp, asset: nil}
	}
	_ = f.Close()
	a := asset
	return cachedBrandAsset{rel: rel, fp: fp, asset: &a}
}

func (c *BrandCache) Get(vaultDir string) ProjectBrand {
	cleaned := filepath.Clean(vaultDir)
	root, vaultFP, err := openVaultRootNoSymlink(cleaned)
	if err != nil {
		if c != nil {
			c.mu.Lock()
			delete(c.entries, cleaned)
			c.mu.Unlock()
		}
		return ProjectBrand{}
	}
	defer root.Close()

	metaExists, metaInfo, metaSafe := statMetaFile(root)
	var metaFP brandFileFP
	if metaExists && metaInfo != nil {
		metaFP = makeBrandFileFP(metaInfo)
	}

	var prev brandCacheEntry
	var hasPrev bool
	if c != nil {
		c.mu.Lock()
		if existing, ok := c.entries[cleaned]; ok {
			prev = *existing
			hasPrev = true
		}
		c.mu.Unlock()
	}

	var meta parsedProjectMeta
	reuseMeta := hasPrev && prev.vaultFP.matches(vaultFP) && prev.metaExists == metaExists
	if reuseMeta && metaExists {
		reuseMeta = prev.metaFP.matches(metaFP)
	}
	if reuseMeta {
		meta = prev.meta
	} else if !metaExists {
		meta = parsedProjectMeta{ok: true}
	} else if !metaSafe {
		meta = parsedProjectMeta{ok: false}
	} else {
		meta = readMetaFile(root, metaInfo)
	}

	if !meta.ok {
		next := &brandCacheEntry{
			vaultFP:    vaultFP,
			metaExists: metaExists,
			metaFP:     metaFP,
			meta:       meta,
		}
		if c != nil {
			c.mu.Lock()
			c.entries[cleaned] = next
			c.mu.Unlock()
		}
		return ProjectBrand{}
	}

	var prevIcon, prevPreview cachedBrandAsset
	if hasPrev && prev.vaultFP.matches(vaultFP) {
		prevIcon = prev.icon
		prevPreview = prev.preview
	}
	iconEntry := resolveCachedAsset(root, meta.icon, DefaultBrandIconPath, MaxBrandIconBytes, prevIcon)
	previewEntry := resolveCachedAsset(root, meta.preview, DefaultBrandPreviewPath, MaxBrandPreviewBytes, prevPreview)

	next := &brandCacheEntry{
		vaultFP:    vaultFP,
		metaExists: metaExists,
		metaFP:     metaFP,
		meta:       meta,
		icon:       iconEntry,
		preview:    previewEntry,
	}
	if c != nil {
		c.mu.Lock()
		c.entries[cleaned] = next
		c.mu.Unlock()
	}
	return ProjectBrand{
		Name:    meta.name,
		Alias:   meta.alias,
		Icon:    iconEntry.asset,
		Preview: previewEntry.asset,
	}
}

// ReadProjectBrand parses .maxa/_meta.yaml and validates optional icon/preview
// bitmap assets without a persistent cache.
func ReadProjectBrand(vaultDir string) ProjectBrand {
	return (*BrandCache)(nil).Get(vaultDir)
}

// OpenBrandAsset validates .maxa/_meta.yaml and opens the requested brand bitmap
// ("icon" or "preview") strictly inside vaultDir with symlink and magic-byte checks.
func OpenBrandAsset(vaultDir, kind string) (*os.File, BrandAsset, error) {
	defaultRel, maxBytes, ok := BrandKindLimits(kind)
	if !ok {
		return nil, BrandAsset{}, ErrInvalidBrandKind
	}
	root, _, err := openVaultRootNoSymlink(filepath.Clean(vaultDir))
	if err != nil {
		return nil, BrandAsset{}, err
	}
	defer root.Close()

	metaExists, metaInfo, metaSafe := statMetaFile(root)
	var meta parsedProjectMeta
	if !metaExists {
		meta = parsedProjectMeta{ok: true}
	} else if !metaSafe {
		return nil, BrandAsset{}, ErrInvalidBrandAsset
	} else {
		meta = readMetaFile(root, metaInfo)
		if !meta.ok {
			return nil, BrandAsset{}, ErrInvalidBrandAsset
		}
	}

	var spec brandAssetSpec
	if kind == BrandKindIcon {
		spec = meta.icon
	} else {
		spec = meta.preview
	}
	rel := spec.candidate(defaultRel)
	if rel == "" {
		return nil, BrandAsset{}, os.ErrNotExist
	}
	return openBrandFileStrict(root, rel, maxBytes)
}
