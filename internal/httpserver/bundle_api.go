package httpserver

import (
	"encoding/json"
	"github.com/go-chi/chi/v5"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func bundleError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, bundleObject{"code": code, "message": strings.ReplaceAll(code, "_", " ")})
}
func bundleInvalid(w http.ResponseWriter, code string) {
	writeJSON(w, 422, bundleObject{"code": "bundle_invalid", "message": "invalid bundle manifest", "error": code})
}
func bundleConflict(w http.ResponseWriter, reason string, st *bundleStore) {
	writeJSON(w, 409, bundleObject{"code": "conflict", "message": "bundle review changed", "reason": reason, "review": st})
}

// This guard deliberately doesn't inherit permissive read CORS defaults.
func (s *Server) bundleGuard(w http.ResponseWriter, r *http.Request, write bool) bool {
	cfg := s.currentConfig()
	if s.host != nil && s.projectID != "" {
		cfg = s.host.server.currentConfig()
	}
	token := strings.TrimSpace(cfg.AuthToken)
	if write && token == "" {
		bundleError(w, 403, "review_requires_auth")
		return false
	}
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" || len(r.Header.Values("X-Zen-Request")) != 1 || r.Header.Get("X-Zen-Request") != "1" {
		bundleError(w, 403, "csrf_header_required")
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || ok && subtleCompare(strings.TrimSpace(v), token) {
			return true
		}
	} else if len(origins) == 1 {
		origin := bundleHTTPOrigin(origins[0])
		if origin != "" {
			if origin == bundleHTTPOrigin(s.requestOrigin(r)) {
				return true
			}
			for _, allowed := range cfg.AllowedOrigins {
				if origin == bundleHTTPOrigin(strings.TrimSpace(allowed)) {
					return true
				}
			}
		}
	}
	bundleError(w, 403, "origin_rejected")
	return false
}
func bundleHTTPOrigin(raw string) string {
	// Restrict interpolation into CSP to HTTP(S) scheme and a serialized authority.
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "#%*;'") {
		return ""
	}
	for _, c := range u.Host {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune(".-_:[]", c)) {
			return ""
		}
	}
	return u.Scheme + "://" + strings.ToLower(u.Host)
}
func bundleRequest(w http.ResponseWriter, r *http.Request) (bundleObject, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	b, e := io.ReadAll(r.Body)
	if e == nil {
		var m bundleObject
		m, e = bundleJSON(b)
		if e == nil {
			return m, true
		}
	}
	bundleError(w, 400, "bad_request")
	return nil, false
}
func (s *Server) checkedBundle(w http.ResponseWriter, id string) *bundleManifest {
	b, code := s.loadBundle(id, true)
	if code != "" {
		bundleInvalid(w, code)
	} else if b == nil {
		bundleError(w, 404, "bundle_not_found")
	}
	return b
}
func (s *Server) bundleInfo(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	b, code := s.loadBundle(r.URL.Query().Get("manifest"), true)
	if code != "" {
		bundleInvalid(w, code)
		return
	}
	if b == nil {
		bundleError(w, 404, "bundle_not_found")
		return
	}
	st, e := b.readStore()
	if e != nil {
		bundleError(w, 500, "review_corrupt")
		return
	}
	items := make([]bundleObject, 0, len(b.Items))
	for _, i := range b.Items {
		var review any
		if b.Review != nil {
			review = i.Review
		}
		hash := b.live(v, i)
		items = append(items, bundleObject{"id": i.ID, "kind": i.Kind, "review": review, "manifestSha256": i.SHA, "sha256": hash, "exists": hash != nil})
	}
	writeJSON(w, 200, bundleObject{"manifest": b.manifestID(), "manifestVersion": b.Version, "bundle": b.Doc, "scopeHash": b.Scope, "scopeOk": b.Scope == nil || st.Scope == nil || st.Scope.Hash == *b.Scope, "items": items, "review": st})
}

func bundleReviewShape(m bundleObject) bool {
	required := "op manifest rev"
	optional := ""
	switch m["op"] {
	case "decide":
		required += " manifestVersion scopeHash item decision expectedAssetHash marksRev"
		optional = "note"
	case "clear":
		required += " item"
	case "confirm-scope":
		required += " scopeHash"
	case "note":
		required += " note"
	default:
		return false
	}
	if !bundleFields(m, required, optional) || bundleInt(m["rev"]) < 0 {
		return false
	}
	for k, v := range m {
		if k == "rev" || k == "marksRev" {
			if bundleInt(v) < 0 {
				return false
			}
		} else if _, ok := v.(string); !ok {
			return false
		}
	}
	return true
}
func bundleReviewPrecheck(w http.ResponseWriter, b *bundleManifest, m bundleObject) bool {
	if b.Review == nil {
		bundleError(w, 422, "review_not_enabled")
		return false
	}
	op := bundleString(m["op"])
	note := bundleString(m["note"])
	if op == "decide" || op == "clear" {
		i := b.item(bundleString(m["item"]))
		if i == nil {
			bundleError(w, 422, "item_not_found")
			return false
		}
		if i.Review != "required" {
			bundleError(w, 422, "item_not_reviewable")
			return false
		}
	}
	if op == "decide" {
		d := bundleString(m["decision"])
		if !slices.Contains(b.Review.Decisions, d) {
			bundleError(w, 422, "decision_not_allowed")
			return false
		}
		if slices.Contains(b.Review.NoteRequired, d) && strings.TrimSpace(note) == "" {
			bundleError(w, 422, "note_required")
			return false
		}
	}
	if utf8.RuneCountInString(note) > 500 {
		bundleError(w, 422, "too_long")
		return false
	}
	return true
}
func (s *Server) bundleReview(w http.ResponseWriter, r *http.Request) {
	if !s.bundleGuard(w, r, true) {
		return
	}
	m, ok := bundleRequest(w, r)
	if !ok {
		return
	}
	if !bundleReviewShape(m) {
		bundleError(w, 400, "bad_request")
		return
	}
	v := s.currentVault()
	id := bundleString(m["manifest"])
	b, code := s.loadBundle(id, true)
	if b == nil {
		if code == "" {
			bundleError(w, 404, "bundle_not_found")
		} else {
			bundleInvalid(w, code)
		}
		return
	}
	if !bundleReviewPrecheck(w, b, m) {
		return
	}
	result := b.writeStore(func(root *os.Root, st *bundleStore) {
		if bundleInt(m["rev"]) != st.Rev {
			bundleConflict(w, "rev", st)
			return
		}
		live, _ := s.loadBundle(id, true)
		op := bundleString(m["op"])
		item := bundleString(m["item"])
		note := bundleString(m["note"])
		if live == nil || live.RealDir != b.RealDir || live.InVault != b.InVault || op == "decide" && live.Version != bundleString(m["manifestVersion"]) {
			bundleConflict(w, "manifest_changed", st)
			return
		}
		if !bundleReviewPrecheck(w, live, m) {
			return
		}
		if st.Rev == math.MaxInt64 {
			bundleError(w, 500, "review_write_failed")
			return
		}
		at := time.Now().UnixMilli()
		audit := bundleObject{"v": 1, "rev": st.Rev + 1, "op": op, "via": "host", "at": at}
		switch op {
		case "decide":
			scope := *live.Scope
			if bundleString(m["scopeHash"]) != scope || st.Scope != nil && st.Scope.Hash != scope && len(st.Items) > 0 {
				bundleConflict(w, "scope_changed", st)
				return
			}
			i := live.item(item)
			hash := live.live(v, *i)
			if hash == nil || *hash != i.SHA || *hash != bundleString(m["expectedAssetHash"]) {
				bundleConflict(w, "asset_changed", st)
				return
			}
			draft := st.Drafts[item]
			if bundleInt(m["marksRev"]) != draft.Rev {
				bundleConflict(w, "marks_changed", st)
				return
			}
			if st.Scope == nil || st.Scope.Hash != scope {
				st.Scope = &bundleScope{Hash: scope, Purpose: live.Review.Purpose}
				audit["scopeHash"] = scope
			}
			if strings.TrimSpace(note) == "" {
				note = ""
			}
			marks := draft.Marks
			if marks == nil {
				marks = []bundleMark{}
			}
			d := bundleString(m["decision"])
			st.Items[item] = bundleDecision{Decision: d, SHA: *hash, Note: note, Via: "host", At: at, Marks: marks}
			audit["item"], audit["decision"], audit["sha256"] = item, d, *hash
		case "clear":
			delete(st.Items, item)
			audit["item"] = item
		case "confirm-scope":
			scope := *live.Scope
			if bundleString(m["scopeHash"]) != scope {
				bundleConflict(w, "scope_changed", st)
				return
			}
			st.Scope = &bundleScope{Hash: scope, Purpose: live.Review.Purpose}
			audit["scopeHash"] = scope
			for k := range st.Items {
				if i := live.item(k); i == nil || i.Review != "required" {
					delete(st.Items, k)
				}
			}
		case "note":
			st.Note = note
		}
		st.Rev++
		if e := commitBundleStore(root, st, audit); e != nil {
			bundleError(w, 500, "review_write_failed")
			return
		}
		writeJSON(w, 200, bundleObject{"rev": st.Rev, "review": st, "manifestVersion": live.Version})
	})
	bundleStoreResult(w, result)
}
func bundleStoreResult(w http.ResponseWriter, result int) {
	if result == 0 {
		bundleError(w, 500, "review_write_failed")
	} else if result < 0 {
		bundleError(w, 500, "review_corrupt")
	}
}

func bundleMarkRequest(m bundleObject) (bundleMark, bool) {
	var mark bundleMark
	req := "manifest item op markId"
	opt := ""
	switch m["op"] {
	case "add", "update":
		req += " note by"
		opt = bundleMarkPositions
	case "delete":
	default:
		return mark, false
	}
	if !bundleFields(m, req, opt) || !bundleUUID.MatchString(bundleString(m["markId"])) {
		return mark, false
	}
	for _, k := range []string{"manifest", "item", "note", "by", "compareWith"} {
		if v, ok := m[k]; ok {
			if _, ok := v.(string); !ok {
				return mark, false
			}
		}
	}
	if m["op"] == "delete" {
		mark.ID = bundleString(m["markId"])
		return mark, true
	}
	if !bundleEnum(m["by"], "user", "page") {
		return mark, false
	}
	for _, k := range []string{"start_ms", "end_ms", "frame", "x", "y", "z", "w", "h"} {
		if v, ok := m[k]; ok {
			if _, ok := v.(json.Number); !ok {
				return mark, false
			}
		}
	}
	data, _ := json.Marshal(m)
	if json.Unmarshal(data, &mark) != nil {
		return mark, true
	} // positional range/precision errors are bad_mark
	mark.ID = bundleString(m["markId"])
	return mark, true
}
func bundleValidateMark(b *bundleManifest, i *bundleItem, m bundleObject, mark bundleMark) bool {
	if mark.ID == "" || !bundleMarkTypes(m) || strings.TrimSpace(mark.Note) == "" {
		return false
	}
	allowed := ""
	switch i.Kind {
	case "audio", "video":
		allowed = "start_ms end_ms"
		if i.Kind == "audio" {
			allowed += " compareWith"
		}
		if mark.Start == nil || mark.End != nil && *mark.End < *mark.Start {
			return false
		}
		if i.Duration != nil && (*mark.Start > *i.Duration || mark.End != nil && *mark.End > *i.Duration) {
			return false
		}
		if mark.Compare != nil && (*mark.Compare == i.ID || b.item(*mark.Compare) == nil) {
			return false
		}
	case "image", "sprite":
		allowed = "x y w h"
		if i.Kind == "sprite" {
			allowed += " frame"
		}
		if mark.X != nil || mark.Y != nil || mark.W != nil || mark.H != nil {
			if mark.X == nil || mark.Y == nil || mark.W == nil || mark.H == nil || *mark.X < 0 || *mark.Y < 0 || *mark.W <= 0 || *mark.H <= 0 || *mark.X+*mark.W > 1 || *mark.Y+*mark.H > 1 {
				return false
			}
		}
	case "model":
		allowed = "x y z"
		if (mark.X != nil || mark.Y != nil || mark.Z != nil) && (mark.X == nil || mark.Y == nil || mark.Z == nil) {
			return false
		}
	}
	for _, k := range strings.Fields(bundleMarkPositions) {
		if _, ok := m[k]; ok && !slices.Contains(strings.Fields(allowed), k) {
			return false
		}
	}
	return true
}
func (s *Server) bundleMarks(w http.ResponseWriter, r *http.Request) {
	if !s.bundleGuard(w, r, true) {
		return
	}
	m, ok := bundleRequest(w, r)
	if !ok {
		return
	}
	mark, ok := bundleMarkRequest(m)
	if !ok {
		bundleError(w, 400, "bad_request")
		return
	}
	id := bundleString(m["manifest"])
	b, code := s.loadBundle(id, true)
	if b == nil {
		if code == "" {
			bundleError(w, 404, "bundle_not_found")
		} else {
			bundleInvalid(w, code)
		}
		return
	}
	item, op := bundleString(m["item"]), bundleString(m["op"])
	validate := func(b *bundleManifest) bool {
		if b.Review == nil {
			bundleError(w, 422, "review_not_enabled")
			return false
		}
		i := b.item(item)
		if i == nil {
			bundleError(w, 422, "item_not_found")
			return false
		}
		if op != "delete" {
			if utf8.RuneCountInString(bundleString(m["note"])) > 200 {
				bundleError(w, 422, "too_long")
				return false
			}
			if !bundleValidateMark(b, i, m, mark) {
				bundleError(w, 422, "bad_mark")
				return false
			}
		}
		return true
	}
	if !validate(b) {
		return
	}
	result := b.writeStore(func(root *os.Root, st *bundleStore) {
		live, code := s.loadBundle(id, true)
		if live == nil || live.RealDir != b.RealDir || live.InVault != b.InVault {
			if code != "" {
				bundleInvalid(w, code)
			} else {
				bundleError(w, 404, "bundle_not_found")
			}
			return
		}
		if !validate(live) {
			return
		}
		d := st.Drafts[item]
		if d.Marks == nil {
			d.Marks = []bundleMark{}
		}
		i := slices.IndexFunc(d.Marks, func(m bundleMark) bool { return m.ID == mark.ID })
		changed := false
		mark.At = time.Now().UnixMilli()
		same := func() bool {
			if i < 0 {
				return false
			}
			old := d.Marks[i]
			old.At = mark.At
			return reflect.DeepEqual(old, mark)
		}
		switch op {
		case "add":
			if i >= 0 {
				if !same() {
					bundleError(w, 422, "mark_conflict")
					return
				}
			} else {
				if len(d.Marks) >= 8 {
					bundleError(w, 422, "too_many_marks")
					return
				}
				d.Marks = append(d.Marks, mark)
				changed = true
			}
		case "update":
			if i < 0 {
				bundleError(w, 404, "mark_not_found")
				return
			}
			if !same() {
				d.Marks[i] = mark
				changed = true
			}
		case "delete":
			if i >= 0 {
				d.Marks = slices.Delete(d.Marks, i, i+1)
				changed = true
			}
		}
		if changed {
			if d.Rev == math.MaxInt64 {
				bundleError(w, 500, "review_write_failed")
				return
			}
			d.Rev++
			st.Drafts[item] = d
			if e := commitBundleStore(root, st, nil); e != nil {
				bundleError(w, 500, "review_write_failed")
				return
			}
		}
		writeJSON(w, 200, bundleObject{"item": item, "marksRev": d.Rev, "marks": d.Marks})
	})
	bundleStoreResult(w, result)
}

func (s *Server) registerBundleRoutes(r chi.Router) {
	r.Get("/bundles", s.listBundles)
	r.Get("/bundles/info", s.bundleInfo)
	r.Post("/bundles/preview-url", s.bundlePreviewURL)
	r.Post("/bundles/review", s.bundleReview)
	r.Post("/bundles/marks", s.bundleMarks)
}
