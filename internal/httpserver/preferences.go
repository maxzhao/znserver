package httpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ZenNotes/znserver/internal/vault"
)

const (
	maxPreferencesBytes     = 64 << 10 // 64 KiB
	maxExtSettingValueBytes = 4 << 10  // 4 KiB
	maxExtNamespaceBytes    = 16 << 10 // 16 KiB
	maxExtSegmentLen        = 64
	maxActivityMruEntries   = 128
	preferencesFileName     = "preferences.json"
	maxStoredEnvelopePad    = 4 << 10 // covers revision/updatedAt wrapper keys on disk
)

var extPreferenceKeyRe = regexp.MustCompile(`^ext\.([a-z0-9]+(?:-[a-z0-9]+)*)\.([a-zA-Z0-9_]+(?:\.[a-zA-Z0-9_]+)*)$`)

func parseExtPreferenceKey(key string) (string, error) {
	m := extPreferenceKeyRe.FindStringSubmatch(key)
	if m == nil {
		return "", httpStatusError{code: http.StatusBadRequest, msg: "invalid extension preference key: " + key}
	}
	if len(m[1]) > maxExtSegmentLen || len(m[2]) > maxExtSegmentLen {
		return "", httpStatusError{code: http.StatusBadRequest, msg: "extension preference key segment exceeds 64 characters: " + key}
	}
	return m[1], nil
}

func validateExtPreferencesPatch(p preferencesPatch) (map[string]struct{}, error) {
	touched := map[string]struct{}{}
	for k, v := range p.patch {
		if !strings.HasPrefix(k, "ext.") {
			continue
		}
		extName, err := parseExtPreferenceKey(k)
		if err != nil {
			return nil, err
		}
		if v == nil {
			continue
		}
		rawVal, err := json.Marshal(v)
		if err != nil {
			return nil, httpStatusError{code: http.StatusBadRequest, msg: "invalid extension preference value for key: " + k}
		}
		if len(rawVal) > maxExtSettingValueBytes {
			return nil, httpStatusError{code: http.StatusRequestEntityTooLarge, msg: "extension preference value exceeds 4 KiB limit: " + k}
		}
		touched[extName] = struct{}{}
	}
	for _, k := range p.resetKeys {
		if !strings.HasPrefix(k, "ext.") {
			continue
		}
		if _, err := parseExtPreferenceKey(k); err != nil {
			return nil, err
		}
	}
	return touched, nil
}

func validateExtPreferencesTotals(prefs map[string]any, touched map[string]struct{}) error {
	if len(touched) == 0 {
		return nil
	}
	byExt := make(map[string]map[string]any, len(touched))
	for k, v := range prefs {
		if v == nil || !strings.HasPrefix(k, "ext.") {
			continue
		}
		rest := k[len("ext."):]
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 {
			continue
		}
		extName := rest[:dot]
		if _, ok := touched[extName]; !ok {
			continue
		}
		if byExt[extName] == nil {
			byExt[extName] = map[string]any{}
		}
		byExt[extName][k] = v
	}
	for extName, entries := range byExt {
		raw, err := json.Marshal(entries)
		if err != nil {
			return httpStatusError{code: http.StatusBadRequest, msg: "invalid extension preferences for " + extName}
		}
		if len(raw) > maxExtNamespaceBytes {
			return httpStatusError{code: http.StatusRequestEntityTooLarge, msg: "extension preferences exceed 16 KiB limit for " + extName}
		}
	}
	return nil
}

type watchBus struct {
	mu   sync.Mutex
	subs map[chan []byte]struct{}
}

func (b *watchBus) subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 64)
	b.mu.Lock()
	if b.subs == nil {
		b.subs = make(map[chan []byte]struct{})
	}
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

func (b *watchBus) broadcast(v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		return
	}
	b.mu.Lock()
	for ch := range b.subs {
		select {
		case ch <- payload:
		default:
		}
	}
	b.mu.Unlock()
}

type preferencesUpdatedEvent struct {
	Type     string `json:"type"`
	Scope    string `json:"scope"`
	Revision int64  `json:"revision"`
}

type storedPreferences struct {
	Revision    int64          `json:"revision"`
	UpdatedAt   string         `json:"updatedAt"`
	Preferences map[string]any `json:"preferences"`
}

type globalPreferencesResponse struct {
	Scope       string         `json:"scope"`
	Revision    int64          `json:"revision"`
	UpdatedAt   string         `json:"updatedAt"`
	Preferences map[string]any `json:"preferences"`
}

type singleProjectPreferencesResponse struct {
	Scope          string         `json:"scope"`
	Revision       int64          `json:"revision"`
	GlobalRevision int64          `json:"globalRevision"`
	UpdatedAt      string         `json:"updatedAt"`
	Preferences    map[string]any `json:"preferences"`
	Global         map[string]any `json:"global"`
	Overrides      map[string]any `json:"overrides"`
	Effective      map[string]any `json:"effective"`
}

type projectPreferencesResponse struct {
	Scope          string         `json:"scope"`
	Revision       int64          `json:"revision"`
	GlobalRevision int64          `json:"globalRevision"`
	UpdatedAt      string         `json:"updatedAt"`
	Global         map[string]any `json:"global"`
	Overrides      map[string]any `json:"overrides"`
	Effective      map[string]any `json:"effective"`
}

type preferencesPatch struct {
	patch     map[string]any
	resetKeys []string
}

func (s *Server) isProjectPreferencesScope() bool {
	return s.host != nil && s.projectID != ""
}

func (s *Server) globalPrefsOwner() *Server {
	if s.host != nil && s.host.server != nil {
		return s.host.server
	}
	return s
}

func (s *Server) resolveGlobalPreferencesDir() (string, error) {
	owner := s.globalPrefsOwner()
	if s.host != nil {
		if gv := owner.currentVault(); gv != nil {
			return filepath.Join(gv.Root(), ".zennotes"), nil
		}
	}
	if raw := strings.TrimSpace(owner.currentConfig().GlobalVaultPath); raw != "" {
		if !filepath.IsAbs(raw) {
			return "", httpStatusError{code: http.StatusConflict, msg: "global vault path must be absolute"}
		}
		clean := filepath.Clean(raw)
		if info, err := os.Lstat(clean); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return "", httpStatusError{code: http.StatusConflict, msg: "global vault path must be a directory"}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", httpStatusError{code: http.StatusConflict, msg: "global vault path unavailable"}
		}
		return filepath.Join(clean, ".zennotes"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("cannot resolve user home directory for global preferences")
	}
	return filepath.Join(filepath.Clean(home), ".zennotes"), nil
}

func (s *Server) resolveProjectPreferencesDir() (string, error) {
	v := s.currentVault()
	if v == nil {
		return "", httpStatusError{code: http.StatusNotFound, msg: "vault unavailable"}
	}
	return filepath.Join(v.Root(), ".zennotes"), nil
}

func readPrivateJSONFile(dotDir, fileName string, maxReadBytes int64) ([]byte, bool, error) {
	parent := filepath.Dir(dotDir)
	if info, err := os.Lstat(parent); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, httpStatusError{code: http.StatusConflict, msg: "preferences directory unavailable"}
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, false, httpStatusError{code: http.StatusConflict, msg: "storage parent must be a real directory"}
	}
	info, err := os.Lstat(dotDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, httpStatusError{code: http.StatusConflict, msg: "metadata directory unavailable"}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, false, httpStatusError{code: http.StatusConflict, msg: ".zennotes must be a real directory"}
	}
	root, err := os.OpenRoot(dotDir)
	if err != nil {
		return nil, false, httpStatusError{code: http.StatusConflict, msg: ".zennotes directory unavailable"}
	}
	defer root.Close()
	fi, err := root.Lstat(fileName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false, httpStatusError{code: http.StatusConflict, msg: fileName + " must be a regular file"}
	}
	if fi.Size() > maxReadBytes {
		return nil, false, httpStatusError{code: http.StatusConflict, msg: fileName + " exceeds maximum allowed size"}
	}
	raw, err := root.ReadFile(fileName)
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func writePrivateJSONFile(dotDir, fileName string, data []byte) error {
	parent := filepath.Dir(dotDir)
	if info, err := os.Lstat(parent); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return httpStatusError{code: http.StatusConflict, msg: "storage parent must be a real directory"}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return httpStatusError{code: http.StatusConflict, msg: "storage parent unavailable"}
	}
	if info, err := os.Lstat(dotDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return httpStatusError{code: http.StatusConflict, msg: ".zennotes must be a real directory"}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return httpStatusError{code: http.StatusConflict, msg: ".zennotes directory unavailable"}
	}
	if err := os.MkdirAll(dotDir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dotDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return httpStatusError{code: http.StatusConflict, msg: ".zennotes must be a real directory"}
	}
	root, err := os.OpenRoot(dotDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if fi, err := root.Lstat(fileName); err == nil {
		if !fi.Mode().IsRegular() {
			return httpStatusError{code: http.StatusConflict, msg: fileName + " must be a regular file"}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return httpStatusError{code: http.StatusConflict, msg: fileName + " unavailable"}
	}
	return vault.WriteFileAtomicRoot(root, fileName, data, 0o600)
}

func loadStoredPreferences(dotDir string, dropNil bool) (storedPreferences, error) {
	raw, exists, err := readPrivateJSONFile(dotDir, preferencesFileName, maxPreferencesBytes+maxStoredEnvelopePad)
	if err != nil {
		return storedPreferences{}, err
	}
	if !exists {
		return storedPreferences{Preferences: map[string]any{}}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var stored storedPreferences
	if err := dec.Decode(&stored); err != nil {
		return storedPreferences{}, httpStatusError{code: http.StatusConflict, msg: "invalid stored preferences JSON"}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return storedPreferences{}, httpStatusError{code: http.StatusConflict, msg: "invalid trailing data in stored preferences"}
	}
	if stored.Preferences == nil {
		stored.Preferences = map[string]any{}
	} else if dropNil {
		for k, v := range stored.Preferences {
			if v == nil {
				delete(stored.Preferences, k)
			}
		}
	}
	return stored, nil
}

func saveStoredPreferences(dotDir string, stored storedPreferences) error {
	if stored.Preferences == nil {
		stored.Preferences = map[string]any{}
	}
	prefsBytes, err := json.Marshal(stored.Preferences)
	if err != nil {
		return httpStatusError{code: http.StatusBadRequest, msg: "invalid preferences payload"}
	}
	if len(prefsBytes) > maxPreferencesBytes {
		return httpStatusError{code: http.StatusRequestEntityTooLarge, msg: "preferences payload exceeds 64 KiB limit"}
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return writePrivateJSONFile(dotDir, preferencesFileName, data)
}

func decodeJSONObjectWithLimit(w http.ResponseWriter, r *http.Request, maxBodyBytes int64) (map[string]json.RawMessage, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, httpStatusError{code: http.StatusRequestEntityTooLarge, msg: "request body exceeds maximum allowed size"}
		}
		return nil, httpStatusError{code: http.StatusBadRequest, msg: "cannot read request body"}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var rawMap map[string]json.RawMessage
	if err := dec.Decode(&rawMap); err != nil {
		return nil, httpStatusError{code: http.StatusBadRequest, msg: "request body must be a JSON object"}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, httpStatusError{code: http.StatusBadRequest, msg: "request body must contain a single JSON object"}
	}
	if rawMap == nil {
		return nil, httpStatusError{code: http.StatusBadRequest, msg: "request body must be a JSON object"}
	}
	return rawMap, nil
}

func decodeRawValue(raw json.RawMessage) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return v, nil
}

func decodePreferencesPatch(w http.ResponseWriter, r *http.Request) (preferencesPatch, error) {
	rawMap, err := decodeJSONObjectWithLimit(w, r, maxPreferencesBytes+jsonEnvelopeBytes)
	if err != nil {
		return preferencesPatch{}, err
	}
	_, hasPatch := rawMap["patch"]
	_, hasReset := rawMap["resetKeys"]
	result := preferencesPatch{patch: map[string]any{}}
	if hasPatch || hasReset {
		for k := range rawMap {
			if k != "patch" && k != "resetKeys" {
				return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "unexpected field alongside patch/resetKeys: " + k}
			}
		}
		if hasPatch {
			trimmed := bytes.TrimSpace(rawMap["patch"])
			if !bytes.Equal(trimmed, []byte("null")) {
				v, err := decodeRawValue(rawMap["patch"])
				if err != nil {
					return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "invalid patch object"}
				}
				m, ok := v.(map[string]any)
				if !ok || m == nil {
					return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "patch must be a JSON object"}
				}
				result.patch = m
			}
		}
		if hasReset {
			trimmed := bytes.TrimSpace(rawMap["resetKeys"])
			if !bytes.Equal(trimmed, []byte("null")) {
				var rawKeys []json.RawMessage
				if err := json.Unmarshal(rawMap["resetKeys"], &rawKeys); err != nil || rawKeys == nil {
					return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "resetKeys must be an array of strings"}
				}
				result.resetKeys = make([]string, 0, len(rawKeys))
				for _, rk := range rawKeys {
					var key string
					if bytes.Equal(bytes.TrimSpace(rk), []byte("null")) {
						return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "resetKeys entries must be non-empty strings"}
					}
					if err := json.Unmarshal(rk, &key); err != nil || key == "" {
						return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "resetKeys entries must be non-empty strings"}
					}
					result.resetKeys = append(result.resetKeys, key)
				}
			}
		}
	} else {
		for k, raw := range rawMap {
			v, err := decodeRawValue(raw)
			if err != nil {
				return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "invalid value for key " + k}
			}
			result.patch[k] = v
		}
	}
	for k := range result.patch {
		if k == "" {
			return preferencesPatch{}, httpStatusError{code: http.StatusBadRequest, msg: "preference keys must be non-empty"}
		}
	}
	if _, err := validateExtPreferencesPatch(result); err != nil {
		return preferencesPatch{}, err
	}
	return result, nil
}

func applyAndValidatePreferences(prefs map[string]any, p preferencesPatch) (map[string]any, error) {
	touched, err := validateExtPreferencesPatch(p)
	if err != nil {
		return nil, err
	}
	next := applyPreferencesPatch(prefs, p)
	if err := validateExtPreferencesTotals(next, touched); err != nil {
		return nil, err
	}
	return next, nil
}

func applyPreferencesPatch(prefs map[string]any, p preferencesPatch) map[string]any {
	next := make(map[string]any, len(prefs)+len(p.patch))
	for k, v := range prefs {
		if v != nil {
			next[k] = v
		}
	}
	for k, v := range p.patch {
		if v == nil {
			delete(next, k)
			continue
		}
		next[k] = v
	}
	for _, k := range p.resetKeys {
		delete(next, k)
	}
	trimActivityMruTimestamps(next)
	return next
}

type mruTimestamp struct {
	kind   int // 0=invalid, 1=numeric, 2=time
	isInt  bool
	intVal int64
	fltVal float64
	t      time.Time
}

func parseMruTimestamp(v any) mruTimestamp {
	switch tv := v.(type) {
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return mruTimestamp{kind: 1, isInt: true, intVal: n}
		}
		if f, err := tv.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return mruTimestamp{kind: 1, fltVal: f}
		}
	case float64:
		if !math.IsNaN(tv) && !math.IsInf(tv, 0) {
			return mruTimestamp{kind: 1, fltVal: tv}
		}
	case int64:
		return mruTimestamp{kind: 1, isInt: true, intVal: tv}
	case int:
		return mruTimestamp{kind: 1, isInt: true, intVal: int64(tv)}
	case string:
		if parsed, err := time.Parse(time.RFC3339Nano, tv); err == nil {
			return mruTimestamp{kind: 2, t: parsed}
		}
	}
	return mruTimestamp{}
}

func compareMruTimestampDesc(a, b mruTimestamp) int {
	if a.kind == 0 && b.kind == 0 {
		return 0
	}
	if a.kind == 0 {
		return 1
	}
	if b.kind == 0 {
		return -1
	}
	if a.kind == 2 && b.kind == 2 {
		if a.t.After(b.t) {
			return -1
		}
		if b.t.After(a.t) {
			return 1
		}
		return 0
	}
	toNum := func(ts mruTimestamp) (bool, int64, float64) {
		if ts.kind == 2 {
			return true, ts.t.UnixMilli(), 0
		}
		return ts.isInt, ts.intVal, ts.fltVal
	}
	aIsInt, ai, af := toNum(a)
	bIsInt, bi, bf := toNum(b)
	if aIsInt && bIsInt {
		if ai > bi {
			return -1
		}
		if bi > ai {
			return 1
		}
		return 0
	}
	if aIsInt {
		af = float64(ai)
	}
	if bIsInt {
		bf = float64(bi)
	}
	if af > bf {
		return -1
	}
	if bf > af {
		return 1
	}
	return 0
}

func trimActivityMruTimestamps(prefs map[string]any) {
	raw, ok := prefs["activityMruTimestamps"]
	if !ok {
		return
	}
	m, ok := raw.(map[string]any)
	if !ok || len(m) <= maxActivityMruEntries {
		return
	}
	type entry struct {
		key string
		val any
		ts  mruTimestamp
	}
	entries := make([]entry, 0, len(m))
	for k, v := range m {
		entries = append(entries, entry{key: k, val: v, ts: parseMruTimestamp(v)})
	}
	sort.Slice(entries, func(i, j int) bool {
		if cmp := compareMruTimestampDesc(entries[i].ts, entries[j].ts); cmp != 0 {
			return cmp < 0
		}
		return entries[i].key < entries[j].key
	})
	trimmed := make(map[string]any, maxActivityMruEntries)
	for _, e := range entries[:maxActivityMruEntries] {
		trimmed[e.key] = e.val
	}
	prefs["activityMruTimestamps"] = trimmed
}

func mergePreferences(global, overrides map[string]any) map[string]any {
	effective := make(map[string]any, len(global)+len(overrides))
	for k, v := range global {
		if v != nil {
			effective[k] = v
		}
	}
	for k, v := range overrides {
		if v == nil {
			continue
		}
		effective[k] = v
	}
	return effective
}

func (s *Server) broadcastPreferencesUpdated(scope string, revision int64) {
	ev := preferencesUpdatedEvent{
		Type:     "preferences_updated",
		Scope:    scope,
		Revision: revision,
	}
	s.watchBus.broadcast(ev)
	if scope == "global" && s.host != nil {
		var targets []*Server
		s.host.mu.Lock()
		for _, e := range s.host.entries {
			if e.runtime != nil && e.runtime.server != nil && e.runtime.server != s {
				targets = append(targets, e.runtime.server)
			}
		}
		s.host.mu.Unlock()
		for _, srv := range targets {
			srv.watchBus.broadcast(ev)
		}
	}
}

func (s *Server) loadGlobalPreferencesLocked() (storedPreferences, error) {
	dir, err := s.resolveGlobalPreferencesDir()
	if err != nil {
		return storedPreferences{}, err
	}
	return loadStoredPreferences(dir, true)
}

func (s *Server) writeGlobalResponse(w http.ResponseWriter, stored storedPreferences) {
	prefs := stored.Preferences
	if prefs == nil {
		prefs = map[string]any{}
	}
	if s.host == nil {
		writeJSON(w, http.StatusOK, singleProjectPreferencesResponse{
			Scope:          "global",
			Revision:       stored.Revision,
			GlobalRevision: stored.Revision,
			UpdatedAt:      stored.UpdatedAt,
			Preferences:    prefs,
			Global:         prefs,
			Overrides:      map[string]any{},
			Effective:      prefs,
		})
		return
	}
	writeJSON(w, http.StatusOK, globalPreferencesResponse{
		Scope:       "global",
		Revision:    stored.Revision,
		UpdatedAt:   stored.UpdatedAt,
		Preferences: prefs,
	})
}

func (s *Server) getPreferences(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.isProjectPreferencesScope() {
		owner := s.globalPrefsOwner()
		owner.preferencesMu.Lock()
		stored, err := owner.loadGlobalPreferencesLocked()
		owner.preferencesMu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		s.writeGlobalResponse(w, stored)
		return
	}

	s.preferencesMu.Lock()
	projDir, err := s.resolveProjectPreferencesDir()
	var overrides storedPreferences
	if err == nil {
		overrides, err = loadStoredPreferences(projDir, true)
	}
	var global storedPreferences
	if err == nil {
		owner := s.globalPrefsOwner()
		owner.preferencesMu.Lock()
		global, err = owner.loadGlobalPreferencesLocked()
		owner.preferencesMu.Unlock()
	}
	s.preferencesMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, projectPreferencesResponse{
		Scope:          "project",
		Revision:       overrides.Revision,
		GlobalRevision: global.Revision,
		UpdatedAt:      overrides.UpdatedAt,
		Global:         global.Preferences,
		Overrides:      overrides.Preferences,
		Effective:      mergePreferences(global.Preferences, overrides.Preferences),
	})
}

func (s *Server) patchPreferences(w http.ResponseWriter, r *http.Request) {
	p, err := decodePreferencesPatch(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !s.isProjectPreferencesScope() {
		owner := s.globalPrefsOwner()
		owner.preferencesMu.Lock()
		dir, err := owner.resolveGlobalPreferencesDir()
		var stored storedPreferences
		if err == nil {
			stored, err = loadStoredPreferences(dir, true)
		}
		if err == nil {
			var next map[string]any
			next, err = applyAndValidatePreferences(stored.Preferences, p)
			if err == nil {
				stored.Preferences = next
				stored.Revision++
				stored.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
				err = saveStoredPreferences(dir, stored)
			}
		}
		owner.preferencesMu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		owner.broadcastPreferencesUpdated("global", stored.Revision)
		s.writeGlobalResponse(w, stored)
		return
	}

	s.preferencesMu.Lock()
	projDir, err := s.resolveProjectPreferencesDir()
	var overrides storedPreferences
	if err == nil {
		overrides, err = loadStoredPreferences(projDir, true)
	}
	if err == nil {
		var next map[string]any
		next, err = applyAndValidatePreferences(overrides.Preferences, p)
		if err == nil {
			overrides.Preferences = next
			overrides.Revision++
			overrides.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			err = saveStoredPreferences(projDir, overrides)
		}
	}
	var global storedPreferences
	if err == nil {
		owner := s.globalPrefsOwner()
		owner.preferencesMu.Lock()
		global, err = owner.loadGlobalPreferencesLocked()
		owner.preferencesMu.Unlock()
	}
	s.preferencesMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	s.broadcastPreferencesUpdated("project", overrides.Revision)
	writeJSON(w, http.StatusOK, projectPreferencesResponse{
		Scope:          "project",
		Revision:       overrides.Revision,
		GlobalRevision: global.Revision,
		UpdatedAt:      overrides.UpdatedAt,
		Global:         global.Preferences,
		Overrides:      overrides.Preferences,
		Effective:      mergePreferences(global.Preferences, overrides.Preferences),
	})
}
