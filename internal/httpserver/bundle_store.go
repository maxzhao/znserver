package httpserver

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"

	"github.com/ZenNotes/znserver/internal/vault"
)

const bundleStoreDir = ".zenbundle"
const bundleReviewFile = "review.json"
const bundleMetaFile = "meta.json"
const bundleMarkPositions = "start_ms end_ms compareWith frame x y z w h"

var errBundleMeta = errors.New("invalid bundle store metadata")

type bundleStoreMeta struct {
	V      int    `json:"v"`
	RelDir string `json:"rel_dir"`
}

func bundleRedirectKey(canonicalRelDir string) string {
	return bundleSHA([]byte("v1:" + canonicalRelDir))[:32]
}

type bundleScope struct {
	Hash    string `json:"hash"`
	Purpose string `json:"purpose"`
}
type bundleDecision struct {
	Decision string       `json:"decision"`
	SHA      string       `json:"sha256"`
	Note     string       `json:"note,omitempty"`
	Via      string       `json:"via"`
	AskRef   string       `json:"ask_ref,omitempty"`
	At       int64        `json:"at"`
	Marks    []bundleMark `json:"marks"`
}
type bundleDraft struct {
	Rev   int64        `json:"marksRev"`
	Marks []bundleMark `json:"marks"`
}
type bundleStore struct {
	V      int                       `json:"v"`
	Rev    int64                     `json:"rev"`
	Scope  *bundleScope              `json:"scope"`
	Note   string                    `json:"note"`
	Items  map[string]bundleDecision `json:"items"`
	Drafts map[string]bundleDraft    `json:"drafts"`
}
type bundleMark struct {
	ID      string   `json:"id"`
	By      string   `json:"by"`
	Note    string   `json:"note"`
	At      int64    `json:"at"`
	Start   *int64   `json:"start_ms,omitempty"`
	End     *int64   `json:"end_ms,omitempty"`
	Compare *string  `json:"compareWith,omitempty"`
	Frame   *int64   `json:"frame,omitempty"`
	X       *float64 `json:"x,omitempty"`
	Y       *float64 `json:"y,omitempty"`
	Z       *float64 `json:"z,omitempty"`
	W       *float64 `json:"w,omitempty"`
	H       *float64 `json:"h,omitempty"`
}

func emptyBundleStore() *bundleStore {
	return &bundleStore{V: 1, Items: map[string]bundleDecision{}, Drafts: map[string]bundleDraft{}}
}
func bundleStoreShape(m bundleObject) bool {
	if !bundleFields(m, "v rev scope note items drafts", "") || bundleInt(m["v"]) != 1 || bundleInt(m["rev"]) < 0 || !bundleText(m["note"], 0, 500) {
		return false
	}
	if m["scope"] != nil {
		q, _ := m["scope"].(map[string]any)
		if !bundleFields(q, "hash purpose", "") || !bundleHex.MatchString(bundleString(q["hash"])) || !bundleEnum(q["purpose"], "release", "final") {
			return false
		}
	}
	items, ok := m["items"].(map[string]any)
	if !ok {
		return false
	}
	drafts, ok := m["drafts"].(map[string]any)
	if !ok {
		return false
	}
	for id, raw := range items {
		d, _ := raw.(map[string]any)
		if !bundleID.MatchString(id) || !bundleFields(d, "decision sha256 via at marks", "note ask_ref") || !bundleEnum(d["decision"], "approve", "revise", "reject") || !bundleHex.MatchString(bundleString(d["sha256"])) || bundleInt(d["at"]) < 0 || !bundleOptional(d, "note", func(v any) bool { return bundleText(v, 1, 500) }) || !bundleStoredMarks(d["marks"]) {
			return false
		}
		switch d["via"] {
		case "ask":
			if !bundleText(d["ask_ref"], 1, 200) {
				return false
			}
		case "host":
			if _, ok := d["ask_ref"]; ok {
				return false
			}
		default:
			return false
		}
	}
	for id, raw := range drafts {
		d, _ := raw.(map[string]any)
		if !bundleID.MatchString(id) || !bundleFields(d, "marksRev marks", "") || bundleInt(d["marksRev"]) < 0 || !bundleStoredMarks(d["marks"]) {
			return false
		}
	}
	return true
}
func bundleStoredMarks(v any) bool {
	a, ok := v.([]any)
	if !ok || len(a) > 8 {
		return false
	}
	for _, raw := range a {
		m, _ := raw.(map[string]any)
		if !bundleFields(m, "id by note at", bundleMarkPositions) || !bundleUUID.MatchString(bundleString(m["id"])) || !bundleEnum(m["by"], "user", "page") || !bundleText(m["note"], 1, 200) || bundleInt(m["at"]) < 0 || !bundleMarkTypes(m) {
			return false
		}
	}
	return true
}
func bundleMarkTypes(m bundleObject) bool {
	for _, key := range []string{"start_ms", "end_ms", "frame"} {
		if val, ok := m[key]; ok && bundleInt(val) < 0 {
			return false
		}
	}
	if v, ok := m["compareWith"]; ok && !bundleID.MatchString(bundleString(v)) {
		return false
	}
	for _, key := range []string{"x", "y", "z", "w", "h"} {
		if v, ok := m[key]; ok {
			n, ok := v.(json.Number)
			if !ok {
				return false
			}
			if _, e := n.Float64(); e != nil {
				return false
			}
		}
	}
	return true
}
func openBundleStoreSubdir(parent *os.Root, name string, create bool, mode os.FileMode) (*os.Root, error) {
	if create {
		if e := parent.Mkdir(name, mode); e != nil && !errors.Is(e, os.ErrExist) {
			return nil, e
		}
	}
	st, e := parent.Lstat(name)
	if e != nil {
		return nil, e
	}
	if !st.IsDir() {
		return nil, errors.New("invalid review directory")
	}
	return parent.OpenRoot(name)
}
func openBundleStore(dir *os.Root, create bool) (*os.Root, error) {
	return openBundleStoreSubdir(dir, bundleStoreDir, create, 0700)
}
func (b *bundleManifest) openStoreRoot(create bool) (*os.Root, error) {
	if b.InVault {
		dir, e := os.OpenRoot(b.RealDir)
		if e != nil {
			return nil, e
		}
		defer dir.Close()
		return openBundleStore(dir, create)
	}
	if b.VaultRealRoot == "" || b.RelDir == "" || !bundlePath(b.RelDir) {
		return nil, errors.New("invalid redirected bundle store")
	}
	vaultRoot, e := os.OpenRoot(b.VaultRealRoot)
	if e != nil {
		return nil, e
	}
	defer vaultRoot.Close()
	artifactsRoot, e := openBundleStoreSubdir(vaultRoot, "artifacts", create, 0755)
	if e != nil {
		return nil, e
	}
	defer artifactsRoot.Close()
	bundlesRoot, e := openBundleStoreSubdir(artifactsRoot, "bundles", create, 0700)
	if e != nil {
		return nil, e
	}
	defer bundlesRoot.Close()
	return openBundleStoreSubdir(bundlesRoot, bundleRedirectKey(b.RelDir), create, 0700)
}
func (b *bundleManifest) storeLockKey() string {
	if b.InVault {
		return "vault:" + b.RealDir
	}
	return "redirect:" + b.VaultRealRoot + "\x00" + bundleRedirectKey(b.RelDir)
}
func verifyBundleMeta(root *os.Root, canonicalRel string) (bool, error) {
	f, e := bundleStoreFile(root, bundleMetaFile, os.O_RDONLY)
	if errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	defer f.Close()
	const maxMeta = 16 << 10
	b, e := io.ReadAll(io.LimitReader(f, maxMeta+1))
	if e != nil {
		return true, e
	}
	if len(b) > maxMeta {
		return true, errBundleMeta
	}
	m, e := bundleJSON(b)
	if e != nil || !bundleFields(m, "v rel_dir", "") || bundleInt(m["v"]) != 1 || bundleString(m["rel_dir"]) != canonicalRel {
		return true, errBundleMeta
	}
	return true, nil
}
func bundleStoreFile(root *os.Root, name string, flag int) (*os.File, error) {
	st, e := root.Lstat(name)
	if e == nil && !st.Mode().IsRegular() {
		return nil, errors.New("invalid review file")
	}
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	f, e := root.OpenFile(name, flag|bundleNoFollow, 0600)
	if e != nil {
		return nil, e
	}
	st, e = f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("invalid review file")
	}
	return f, nil
}
func readBundleStore(root *os.Root) (*bundleStore, error) {
	f, e := bundleStoreFile(root, bundleReviewFile, os.O_RDONLY)
	if errors.Is(e, os.ErrNotExist) {
		return emptyBundleStore(), nil
	}
	if e != nil {
		return nil, e
	}
	defer f.Close()
	// Bound resource use while allowing well over the maximum current bundle's marks.
	const maxStore = 32 << 20
	b, e := io.ReadAll(io.LimitReader(f, maxStore+1))
	if e != nil {
		return nil, e
	}
	if len(b) > maxStore {
		return nil, errBundleJSON
	}
	m, e := bundleJSON(b)
	if e != nil || !bundleStoreShape(m) {
		return nil, errBundleJSON
	}
	s := new(bundleStore)
	if e = json.Unmarshal(b, s); e != nil {
		return nil, e
	}
	return s, nil
}
func (b *bundleManifest) readStore() (*bundleStore, error) {
	root, e := b.openStoreRoot(false)
	if errors.Is(e, os.ErrNotExist) {
		return emptyBundleStore(), nil
	}
	if e != nil {
		return nil, e
	}
	defer root.Close()
	if !b.InVault {
		exists, e := verifyBundleMeta(root, b.RelDir)
		if e != nil {
			return nil, e
		}
		if !exists {
			if _, statErr := root.Lstat(bundleReviewFile); !errors.Is(statErr, os.ErrNotExist) {
				return nil, errBundleMeta
			}
			return emptyBundleStore(), nil
		}
	}
	return readBundleStore(root)
}

// Stripes bound memory while serializing all aliases of the same physical store.
var bundleStoreStripes [256]sync.Mutex

func (b *bundleManifest) writeStore(update func(*os.Root, *bundleStore)) int {
	stripe := &bundleStoreStripes[sha256.Sum256([]byte(b.storeLockKey()))[0]]
	stripe.Lock()
	defer stripe.Unlock()
	root, e := b.openStoreRoot(true)
	if e != nil {
		return 0
	}
	defer root.Close()
	f, e := bundleStoreFile(root, ".lock", os.O_CREATE|os.O_RDWR)
	if e != nil {
		return 0
	}
	defer f.Close()
	if e = bundleLock(f); e != nil {
		return 0
	}
	if !b.InVault {
		exists, e := verifyBundleMeta(root, b.RelDir)
		if e != nil {
			return -1
		}
		if !exists {
			if _, statErr := root.Lstat(bundleReviewFile); !errors.Is(statErr, os.ErrNotExist) {
				return -1
			}
			metaData, e := json.Marshal(bundleStoreMeta{V: 1, RelDir: b.RelDir})
			if e != nil {
				return 0
			}
			if e = vault.WriteFileAtomicRoot(root, bundleMetaFile, append(metaData, '\n'), 0600); e != nil {
				return 0
			}
			if e = bundleSyncDir(root); e != nil {
				return 0
			}
		}
	}
	st, e := readBundleStore(root)
	if e != nil {
		return -1
	}
	update(root, st)
	return 1
}
func commitBundleStore(root *os.Root, s *bundleStore, audit map[string]any) error {
	data, e := json.Marshal(s)
	if e != nil {
		return e
	}
	if e = vault.WriteFileAtomicRoot(root, bundleReviewFile, append(data, '\n'), 0600); e != nil {
		return e
	}
	if e = bundleSyncDir(root); e != nil {
		return e
	}
	if audit != nil {
		if e = appendBundleAudit(root, audit); e != nil {
			log.Printf("bundle: review committed, audit append failed: %v", e)
		}
	}
	return nil
}
func appendBundleAudit(root *os.Root, audit map[string]any) error {
	data, e := json.Marshal(audit)
	if e != nil {
		return e
	}
	f, e := bundleStoreFile(root, "log.jsonl", os.O_CREATE|os.O_WRONLY|os.O_APPEND)
	if e != nil {
		return e
	}
	defer f.Close()
	if n, e := f.Write(append(data, '\n')); e != nil || n != len(data)+1 {
		return fmt.Errorf("bundle audit append: %d of %d bytes: %v", n, len(data)+1, e)
	}
	return f.Sync()
}
