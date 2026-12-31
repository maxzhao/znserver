package vault

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Reference struct {
	Source     string   `json:"source"`
	Line       *int     `json:"line"`
	NodeID     *string  `json:"nodeId"`
	Kind       string   `json:"kind"`
	Raw        string   `json:"raw"`
	Anchor     string   `json:"anchor"`
	Status     string   `json:"status"`
	Path       *string  `json:"path"`
	Candidates []string `json:"candidates"`
	start, end int
	target     string
	maxaPrefix string
	maxaSuffix string
}

type linkTarget struct {
	path, title string
	aliases     []string
}
// ErrInvalidMaxaURI reports a missing, malformed, or unsupported maxa:// URI
// passed to cross-plane reverse lookup APIs.
var ErrInvalidMaxaURI = errors.New("invalid maxa URI")

// MaxaURIReference describes one Markdown note occurrence of a maxa:// URI
// indexed by normalized entity key for cross-plane reverse lookups.
type MaxaURIReference struct {
	Source  string `json:"source"`
	Title   string `json:"title"`
	Line    int    `json:"line"`
	Raw     string `json:"raw"`
	Context string `json:"context"`
}

type maxaURIOccurrence struct {
	ref  MaxaURIReference
	keys []string
}

// MaxaURIByURIResult is the JSON payload returned by GET /api/maxa/links/by-uri.
type MaxaURIByURIResult struct {
	URI        string             `json:"uri"`
	Canonical  string             `json:"canonical"`
	Count      int                `json:"count"`
	References []MaxaURIReference `json:"references"`
}

type LinkIndex struct {
	References    []Reference
	targets       []linkTarget
	Notes         []NoteMeta
	assets        []AssetMeta
	outgoing      map[string][]Reference
	backlinks     map[string][]Reference
	unresolved    []Reference
	orphans       []map[string]string
	MaxaURIByKey  map[string][]MaxaURIReference
	workspaceSlug string
}

var wikiReferenceRE = regexp.MustCompile(`!?\[\[([^\]\n]+)\]\]`)
var markdownReferenceRE = regexp.MustCompile(`!?\[[^\]\n]*\]\(\s*(<[^>\n]*>|(?:\\.|[^\\()\s]|\([^()]*\))+)(?:\s+"[^"\n]*"|\s+'[^'\n]*')?\s*\)`)
var pipelineSlugRE = regexp.MustCompile(`^[a-z0-9-]+$`)
var workspaceSlugRE = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
var extSegmentRE = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
var commitSHARE = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)

const (
	maxMaxaURILen       = 8192
	maxMaxaQueryLen     = 2048
	maxMaxaContextRunes = 200
)

var vaultSensitiveLinkDirs = map[string]bool{
	".git":    true,
	"history": true,
	"tmp":     true,
	"upload":  true,
	"trash":   true,
}

func isExactPathKind(kind string) bool {
	return kind == "markdown" || kind == "maxa-note" || kind == "maxa-pipeline"
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasControlOrSpace(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func decodeMaxaSegment(seg string) (string, bool) {
	decoded, err := url.PathUnescape(seg)
	if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, `/\`) || hasControlChar(decoded) {
		return "", false
	}
	return decoded, true
}

func decodeMaxaPathSegments(segments []string) (string, bool) {
	if len(segments) == 0 {
		return "", false
	}
	decoded := make([]string, 0, len(segments))
	for _, seg := range segments {
		dec, ok := decodeMaxaSegment(seg)
		if !ok {
			return "", false
		}
		decoded = append(decoded, dec)
	}
	return strings.Join(decoded, "/"), true
}

func encodeMaxaSegment(seg string) string {
	return (&url.URL{Path: seg}).EscapedPath()
}

func hasDotGitSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

func isForbiddenMaxaVaultPath(p string) bool {
	if p == "" || hasControlChar(p) {
		return true
	}
	normalized := strings.TrimPrefix(p, ".maxa/")
	if normalized == "" {
		return true
	}
	first := strings.SplitN(normalized, "/", 2)[0]
	return vaultSensitiveLinkDirs[first]
}

func isForbiddenMaxaAppDir(p string) bool {
	if p == "" || hasControlChar(p) || hasDotGitSegment(p) {
		return true
	}
	if p == ".maxa" {
		return true
	}
	if strings.HasPrefix(p, ".maxa/") {
		sub := strings.TrimPrefix(p, ".maxa/")
		if sub == "" {
			return true
		}
		first := strings.SplitN(sub, "/", 2)[0]
		return vaultSensitiveLinkDirs[first]
	}
	return false
}

type normalizedMaxaURI struct {
	canonical string
	extraKeys []string
	queryKeys []string
}

func parseMaxaQueryParams(rawQuery string, hasQuery bool) (url.Values, bool) {
	if !hasQuery {
		return url.Values{}, true
	}
	rawQ := rawQuery[1:]
	if len(rawQ) > maxMaxaQueryLen || hasControlChar(rawQ) {
		return nil, false
	}
	params, err := url.ParseQuery(rawQ)
	if err != nil {
		return nil, false
	}
	for k, vals := range params {
		if hasControlChar(k) {
			return nil, false
		}
		for _, v := range vals {
			if hasControlChar(v) {
				return nil, false
			}
		}
	}
	return params, true
}

// normalizeMaxaURI maps a valid maxa:// URI to its canonical inverted-index key,
// optional secondary index keys (e.g. git/diff commit refs), and query lookup
// keys (e.g. merging untagged task references when querying a tagged task).
func normalizeMaxaURI(raw, workspaceSlug string) (normalizedMaxaURI, bool) {
	if raw == "" || len(raw) > maxMaxaURILen || hasControlOrSpace(raw) {
		return normalizedMaxaURI{}, false
	}
	if !strings.HasPrefix(strings.ToLower(raw), "maxa://") {
		return normalizedMaxaURI{}, false
	}
	rest := raw[7:]
	beforeFrag, _ := splitAnchor(rest)
	routePart, rawQuery, hasQuery := beforeFrag, "", false
	if i := strings.IndexByte(beforeFrag, '?'); i >= 0 {
		routePart = beforeFrag[:i]
		rawQuery = beforeFrag[i:]
		hasQuery = true
	}
	if routePart == "" || strings.ContainsRune(routePart, '\\') {
		return normalizedMaxaURI{}, false
	}
	params, ok := parseMaxaQueryParams(rawQuery, hasQuery)
	if !ok {
		return normalizedMaxaURI{}, false
	}

	segments := strings.Split(routePart, "/")
	for i := 0; i < len(segments); i++ {
		if segments[i] == "" {
			// Allow trailing slash(es) only for maxa://app/<rel_dir>/.
			onlyTrailing := true
			for j := i; j < len(segments); j++ {
				if segments[j] != "" {
					onlyTrailing = false
					break
				}
			}
			if !onlyTrailing {
				return normalizedMaxaURI{}, false
			}
			segments = segments[:i]
			break
		}
	}
	trailingStripped := strings.HasSuffix(routePart, "/")
	if len(segments) == 0 {
		return normalizedMaxaURI{}, false
	}

	scopePrefix := ""
	idx := 0
	switch segments[0] {
	case "p":
		if len(segments) < 3 {
			return normalizedMaxaURI{}, false
		}
		slug, ok := decodeMaxaSegment(segments[1])
		if !ok || !workspaceSlugRE.MatchString(slug) || slug == "global" {
			return normalizedMaxaURI{}, false
		}
		if workspaceSlug == "" || workspaceSlug == "global" || slug != workspaceSlug {
			scopePrefix = "p/" + slug + "/"
		}
		idx = 2
	case "global":
		if workspaceSlug != "global" {
			scopePrefix = "global/"
		}
		idx = 1
	}
	if idx >= len(segments) {
		return normalizedMaxaURI{}, false
	}
	kind := segments[idx]
	if trailingStripped && kind != "app" {
		return normalizedMaxaURI{}, false
	}

	switch kind {
	case "file":
		cleanPath, ok := decodeMaxaPathSegments(segments[idx+1:])
		if !ok || hasDotGitSegment(cleanPath) {
			return normalizedMaxaURI{}, false
		}
		canon := "maxa://" + scopePrefix + "file/" + encodeMaxaSegment(cleanPath)
		return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true

	case "git":
		if len(segments) < idx+3 {
			return normalizedMaxaURI{}, false
		}
		planeSuffix := ""
		if params.Has("plane") {
			vals := params["plane"]
			if len(vals) != 1 || (vals[0] != "code" && vals[0] != "vault") {
				return normalizedMaxaURI{}, false
			}
			if vals[0] == "vault" {
				planeSuffix = "?plane=vault"
			}
		}
		switch segments[idx+1] {
		case "commit":
			if len(segments) != idx+3 {
				return normalizedMaxaURI{}, false
			}
			sha, ok := decodeMaxaSegment(segments[idx+2])
			if !ok || !commitSHARE.MatchString(sha) {
				return normalizedMaxaURI{}, false
			}
			canon := "maxa://" + scopePrefix + "git/commit/" + strings.ToLower(sha) + planeSuffix
			return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true
		case "diff":
			cleanPath, ok := decodeMaxaPathSegments(segments[idx+2:])
			if !ok || hasDotGitSegment(cleanPath) {
				return normalizedMaxaURI{}, false
			}
			canon := "maxa://" + scopePrefix + "git/diff/" + encodeMaxaSegment(cleanPath) + planeSuffix
			var extra []string
			if strings.TrimSpace(params.Get("scope")) == "commit" {
				ref := strings.TrimSpace(params.Get("ref"))
				if commitSHARE.MatchString(ref) {
					extra = append(extra, "maxa://"+scopePrefix+"git/commit/"+strings.ToLower(ref)+planeSuffix)
				}
			}
			return normalizedMaxaURI{canonical: canon, extraKeys: extra, queryKeys: []string{canon}}, true
		default:
			return normalizedMaxaURI{}, false
		}

	case "task":
		if len(segments) != idx+2 {
			return normalizedMaxaURI{}, false
		}
		taskID, ok := decodeMaxaSegment(segments[idx+1])
		if !ok {
			return normalizedMaxaURI{}, false
		}
		base := "maxa://" + scopePrefix + "task/" + encodeMaxaSegment(taskID)
		if params.Has("tag") {
			if len(params["tag"]) > 1 {
				return normalizedMaxaURI{}, false
			}
			if tag := strings.TrimSpace(params.Get("tag")); tag != "" {
				canon := base + "?tag=" + url.QueryEscape(tag)
				return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon, base}}, true
			}
		}
		return normalizedMaxaURI{canonical: base, queryKeys: []string{base}}, true

	case "pipeline":
		if len(segments) != idx+2 {
			return normalizedMaxaURI{}, false
		}
		slug, ok := decodeMaxaSegment(segments[idx+1])
		if !ok || !pipelineSlugRE.MatchString(slug) {
			return normalizedMaxaURI{}, false
		}
		canon := "maxa://" + scopePrefix + "pipeline/" + slug
		return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true

	case "cron":
		if len(segments) != idx+2 {
			return normalizedMaxaURI{}, false
		}
		jobID, ok := decodeMaxaSegment(segments[idx+1])
		if !ok {
			return normalizedMaxaURI{}, false
		}
		canon := "maxa://" + scopePrefix + "cron/" + encodeMaxaSegment(jobID)
		return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true

	case "app":
		cleanDir, ok := decodeMaxaPathSegments(segments[idx+1:])
		if !ok || isForbiddenMaxaAppDir(cleanDir) {
			return normalizedMaxaURI{}, false
		}
		canon := "maxa://" + scopePrefix + "app/" + encodeMaxaSegment(cleanDir)
		return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true

	case "chat":
		if len(segments) != idx+2 {
			return normalizedMaxaURI{}, false
		}
		sessionKey, ok := decodeMaxaSegment(segments[idx+1])
		if !ok {
			return normalizedMaxaURI{}, false
		}
		canon := "maxa://" + scopePrefix + "chat/" + encodeMaxaSegment(sessionKey)
		return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true

	case "ext":
		if len(segments) != idx+3 {
			return normalizedMaxaURI{}, false
		}
		rawExt := segments[idx+1]
		isGlobal := strings.HasPrefix(rawExt, "global:")
		name := strings.TrimPrefix(rawExt, "global:")
		view := segments[idx+2]
		if len(name) == 0 || len(view) == 0 || len(name) > 64 || len(view) > 64 {
			return normalizedMaxaURI{}, false
		}
		if !extSegmentRE.MatchString(name) || !extSegmentRE.MatchString(view) {
			return normalizedMaxaURI{}, false
		}
		if name == "zenbundle" && view == "packages" {
			view = "apps"
		}
		extSeg := name
		if isGlobal {
			extSeg = "global:" + name
		}
		base := "maxa://" + scopePrefix + "ext/" + extSeg + "/" + view
		if params.Has("item") {
			if len(params["item"]) > 1 {
				return normalizedMaxaURI{}, false
			}
			if item := strings.TrimSpace(params.Get("item")); item != "" {
				canon := base + "?item=" + url.QueryEscape(item)
				return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true
			}
		}
		return normalizedMaxaURI{canonical: base, queryKeys: []string{base}}, true

	case "note":
		cleanPath, ok := decodeMaxaPathSegments(segments[idx+1:])
		if !ok || isForbiddenMaxaVaultPath(cleanPath) {
			return normalizedMaxaURI{}, false
		}
		canon := "maxa://" + scopePrefix + "note/" + encodeMaxaSegment(cleanPath)
		return normalizedMaxaURI{canonical: canon, queryKeys: []string{canon}}, true

	default:
		return normalizedMaxaURI{}, false
	}
}

func extractLineContext(body string, offset int) string {
	lineStart := strings.LastIndexByte(body[:offset], '\n') + 1
	lineEnd := len(body)
	if i := strings.IndexByte(body[offset:], '\n'); i >= 0 {
		lineEnd = offset + i
	}
	lineText := strings.TrimSpace(strings.TrimSuffix(body[lineStart:lineEnd], "\r"))
	if utf8.RuneCountInString(lineText) <= maxMaxaContextRunes {
		return lineText
	}
	runes := []rune(lineText)
	return string(runes[:maxMaxaContextRunes-1]) + "…"
}

// extractMaxaURIReferences collects all valid maxa:// links outside frontmatter,
// fenced code blocks, inline code, and wikilinks for the cross-plane inverted index.
func extractMaxaURIReferences(source, title, body, workspaceSlug string) []maxaURIOccurrence {
	if !strings.Contains(strings.ToLower(body), "maxa://") {
		return nil
	}
	masked := maskCode(body)
	occupied := [][2]int{}
	for _, m := range wikiReferenceRE.FindAllStringSubmatchIndex(masked, -1) {
		occupied = append(occupied, [2]int{m[0], m[1]})
	}
	var out []maxaURIOccurrence
	for _, m := range markdownReferenceRE.FindAllStringSubmatchIndex(masked, -1) {
		skip := false
		for _, r := range occupied {
			if m[0] >= r[0] && m[0] < r[1] {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		a, z := m[2], m[3]
		if body[a] == '<' {
			a++
			z--
		}
		raw := body[a:z]
		norm, ok := normalizeMaxaURI(raw, workspaceSlug)
		if !ok {
			continue
		}
		keys := make([]string, 0, 1+len(norm.extraKeys))
		keys = append(keys, norm.canonical)
		for _, ek := range norm.extraKeys {
			if ek != norm.canonical {
				keys = append(keys, ek)
			}
		}
		line := strings.Count(body[:m[0]], "\n") + 1
		out = append(out, maxaURIOccurrence{
			ref: MaxaURIReference{
				Source:  source,
				Title:   title,
				Line:    line,
				Raw:     raw,
				Context: extractLineContext(body, m[0]),
			},
			keys: keys,
		})
	}
	return out
}

func sortAndDedupeMaxaURIReferences(refs []MaxaURIReference) []MaxaURIReference {
	if len(refs) == 0 {
		return []MaxaURIReference{}
	}
	sorted := make([]MaxaURIReference, len(refs))
	copy(sorted, refs)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Source != sorted[j].Source {
			return sorted[i].Source < sorted[j].Source
		}
		if sorted[i].Line != sorted[j].Line {
			return sorted[i].Line < sorted[j].Line
		}
		return sorted[i].Raw < sorted[j].Raw
	})
	type dedupeKey struct {
		source string
		line   int
		raw    string
	}
	seen := make(map[dedupeKey]struct{}, len(sorted))
	out := make([]MaxaURIReference, 0, len(sorted))
	for _, r := range sorted {
		k := dedupeKey{source: r.Source, line: r.Line, raw: r.Raw}
		if _, exists := seen[k]; exists {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, r)
	}
	return out
}

// ReferencesByURI looks up all Markdown note references matching rawURI in the
// normalized inverted index without touching the note-graph collections.
func (idx *LinkIndex) ReferencesByURI(rawURI string) (MaxaURIByURIResult, error) {
	norm, ok := normalizeMaxaURI(rawURI, idx.workspaceSlug)
	if !ok {
		return MaxaURIByURIResult{}, fmt.Errorf("%w: %q", ErrInvalidMaxaURI, rawURI)
	}
	var merged []MaxaURIReference
	for _, key := range norm.queryKeys {
		merged = append(merged, idx.MaxaURIByKey[key]...)
	}
	refs := sortAndDedupeMaxaURIReferences(merged)
	return MaxaURIByURIResult{
		URI:        rawURI,
		Canonical:  norm.canonical,
		Count:      len(refs),
		References: refs,
	}, nil
}

// parseMaxaReference recognizes same-Vault maxa://note and maxa://pipeline
// references (unscoped or scoped to workspaceSlug). Cross-project and non-note
// URIs return ok=false so they never pollute the single-Vault link index.
func parseMaxaReference(source, raw, workspaceSlug string, line, start, end int) (Reference, bool) {
	if len(raw) > maxMaxaURILen || !strings.HasPrefix(strings.ToLower(raw), "maxa://") {
		return Reference{}, false
	}
	scheme := raw[:7]
	rest := raw[7:]
	beforeFrag, rawAnchor := splitAnchor(rest)
	routePart, rawQuery, hasQuery := beforeFrag, "", false
	if i := strings.IndexByte(beforeFrag, '?'); i >= 0 {
		routePart = beforeFrag[:i]
		rawQuery = beforeFrag[i:]
		hasQuery = true
	}
	if routePart == "" || strings.ContainsRune(routePart, '\\') {
		return Reference{}, false
	}
	segments := strings.Split(routePart, "/")
	for _, seg := range segments {
		if seg == "" {
			return Reference{}, false
		}
	}
	idx := 0
	switch segments[0] {
	case "p":
		if len(segments) < 3 {
			return Reference{}, false
		}
		slug, ok := decodeMaxaSegment(segments[1])
		if !ok || workspaceSlug == "" || workspaceSlug == "global" || slug != workspaceSlug {
			return Reference{}, false
		}
		idx = 2
	case "global":
		if workspaceSlug != "global" {
			return Reference{}, false
		}
		idx = 1
	}
	if idx >= len(segments) {
		return Reference{}, false
	}
	kind := segments[idx]
	lineNum := line
	switch kind {
	case "note":
		if len(segments) <= idx+1 || hasQuery {
			return Reference{}, false
		}
		decodedSegs := make([]string, 0, len(segments)-idx-1)
		for _, seg := range segments[idx+1:] {
			dec, ok := decodeMaxaSegment(seg)
			if !ok {
				return Reference{}, false
			}
			decodedSegs = append(decodedSegs, dec)
		}
		target := strings.Join(decodedSegs, "/")
		if isForbiddenMaxaVaultPath(target) {
			return Reference{}, false
		}
		anchor := ""
		if rawAnchor != "" {
			decFrag, err := url.PathUnescape(rawAnchor[1:])
			if err != nil || hasControlChar(decFrag) {
				return Reference{}, false
			}
			if trimmed := strings.TrimSpace(decFrag); trimmed != "" {
				anchor = "#" + trimmed
			}
		}
		prefix := scheme + strings.Join(segments[:idx+1], "/") + "/"
		return Reference{
			Source:     source,
			Line:       &lineNum,
			Kind:       "maxa-note",
			Raw:        raw,
			Anchor:     anchor,
			target:     target,
			start:      start,
			end:        end,
			maxaPrefix: prefix,
			maxaSuffix: rawAnchor,
		}, true
	case "pipeline":
		if len(segments) != idx+2 || rawAnchor != "" {
			return Reference{}, false
		}
		slug, ok := decodeMaxaSegment(segments[idx+1])
		if !ok || !pipelineSlugRE.MatchString(slug) {
			return Reference{}, false
		}
		if hasQuery {
			rawQ := rawQuery[1:]
			if len(rawQ) > maxMaxaQueryLen || hasControlChar(rawQ) {
				return Reference{}, false
			}
			params, err := url.ParseQuery(rawQ)
			if err != nil {
				return Reference{}, false
			}
			for k, vals := range params {
				if (k != "phase" && k != "tab") || len(vals) > 1 || hasControlChar(k) || (len(vals) == 1 && hasControlChar(vals[0])) {
					return Reference{}, false
				}
			}
		}
		prefix := scheme + strings.Join(segments[:idx+1], "/") + "/"
		return Reference{
			Source:     source,
			Line:       &lineNum,
			Kind:       "maxa-pipeline",
			Raw:        raw,
			Anchor:     "",
			target:     "pipelines/" + slug + ".md",
			start:      start,
			end:        end,
			maxaPrefix: prefix,
			maxaSuffix: rawQuery,
		}, true
	default:
		return Reference{}, false
	}
}

// maskCode preserves byte positions and newlines while removing frontmatter,
// fenced code and matching inline backtick runs from the reference scanner.
func maskCode(body string) string {
	b := []byte(body)
	blank := func(a, z int) {
		for i := a; i < z; i++ {
			if b[i] != '\n' && b[i] != '\r' {
				b[i] = ' '
			}
		}
	}
	if m := frontmatterRe.FindStringIndex(body); m != nil && m[0] == 0 {
		blank(m[0], m[1])
	}
	offset := 0
	fence := byte(0)
	count := 0
	for _, line := range strings.SplitAfter(body, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if indent <= 3 && len(trimmed) > 0 && (trimmed[0] == '`' || trimmed[0] == '~') {
			c := trimmed[0]
			n := 0
			for n < len(trimmed) && trimmed[n] == c {
				n++
			}
			if fence == 0 && n >= 3 {
				fence = c
				count = n
				blank(offset, offset+len(line))
				offset += len(line)
				continue
			}
			if fence == c && n >= count && strings.TrimSpace(trimmed[n:]) == "" {
				blank(offset, offset+len(line))
				fence = 0
				offset += len(line)
				continue
			}
		}
		if fence != 0 {
			blank(offset, offset+len(line))
		}
		offset += len(line)
	}
	for i := 0; i < len(b); i++ {
		if b[i] != '`' {
			continue
		}
		start := i
		for i < len(b) && b[i] == '`' {
			i++
		}
		n := i - start
		run := strings.Repeat("`", n)
		for j := i; j < len(b); {
			k := strings.Index(string(b[j:]), run)
			if k < 0 {
				break
			}
			k += j
			end := k + n
			if (k == 0 || b[k-1] != '`') && (end == len(b) || b[end] != '`') {
				blank(start, end)
				i = end - 1
				break
			}
			j = end
		}
	}
	return string(b)
}

func splitAnchor(raw string) (string, string) {
	if i := strings.Index(raw, "#"); i >= 0 {
		return raw[:i], raw[i:]
	}
	return raw, ""
}

func extractReferences(source, body, workspaceSlug string) []Reference {
	out := []Reference{}
	if isCanvasName(source) {
		var c struct {
			Nodes []struct{ ID, Type, File, Subpath string } `json:"nodes"`
		}
		if json.Unmarshal([]byte(body), &c) != nil {
			return out
		}
		for _, n := range c.Nodes {
			if n.Type != "file" || n.File == "" {
				continue
			}
			id := n.ID
			target, anchor := splitAnchor(n.File)
			if n.Subpath != "" {
				anchor = n.Subpath
			}
			out = append(out, Reference{Source: source, NodeID: &id, Kind: "canvas", Raw: n.File + n.Subpath, Anchor: anchor, target: strings.TrimPrefix(target, "/")})
		}
		return out
	}
	masked := maskCode(body)
	occupied := [][2]int{}
	for _, m := range wikiReferenceRE.FindAllStringSubmatchIndex(masked, -1) {
		a, z := m[2], m[3]
		raw := body[a:z]
		if i := strings.Index(raw, "|"); i >= 0 {
			raw = raw[:i]
			z = a + i
		}
		kind := "wikilink"
		if body[m[0]] == '!' {
			kind = "embed"
		}
		target, anchor := splitAnchor(raw)
		line := strings.Count(body[:m[0]], "\n") + 1
		if target == "" {
			target = source
		}
		out = append(out, Reference{Source: source, Line: &line, Kind: kind, Raw: raw, Anchor: anchor, target: strings.TrimPrefix(target, "/"), start: a, end: z})
		occupied = append(occupied, [2]int{m[0], m[1]})
	}
	for _, m := range markdownReferenceRE.FindAllStringSubmatchIndex(masked, -1) {
		skip := false
		for _, r := range occupied {
			if m[0] >= r[0] && m[0] < r[1] {
				skip = true
			}
		}
		if skip {
			continue
		}
		a, z := m[2], m[3]
		if body[a] == '<' {
			a++
			z--
		}
		raw := body[a:z]
		line := strings.Count(body[:m[0]], "\n") + 1
		if strings.HasPrefix(strings.ToLower(raw), "maxa://") {
			if ref, ok := parseMaxaReference(source, raw, workspaceSlug, line, a, z); ok {
				out = append(out, ref)
			}
			continue
		}
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			continue
		}
		u, err := url.Parse(decoded)
		if err != nil || u.Scheme != "" || u.Host != "" || strings.HasPrefix(decoded, "//") || strings.HasPrefix(decoded, "#") {
			continue
		}
		target, anchor := splitAnchor(decoded)
		if target == "" {
			continue
		}
		if strings.HasPrefix(target, "/") {
			target = path.Clean(strings.TrimPrefix(target, "/"))
		} else {
			target = path.Join(path.Dir(source), target)
		}
		if target == ".." || strings.HasPrefix(target, "../") {
			continue
		}
		out = append(out, Reference{Source: source, Line: &line, Kind: "markdown", Raw: raw, Anchor: anchor, target: target, start: a, end: z})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].start < out[j].start })
	return out
}

func (idx *LinkIndex) resolve(target string, exactOnly bool) (string, []string) {
	target = strings.TrimPrefix(target, "/")
	steps := []func(linkTarget) bool{}
	if exactOnly || strings.Contains(target, "/") {
		steps = append(steps, func(t linkTarget) bool { return t.path == target || t.path == target+".md" })
		if !exactOnly {
			steps = append(steps, func(t linkTarget) bool {
				return strings.HasSuffix(t.path, "/"+target) || strings.HasSuffix(t.path, "/"+target+".md")
			})
		}
	} else {
		steps = append(steps, func(t linkTarget) bool {
			if strings.EqualFold(path.Ext(t.path), ".md") {
				return strings.EqualFold(t.title, func() string {
					if strings.EqualFold(path.Ext(target), ".md") {
						return target[:len(target)-3]
					}
					return target
				}())
			}
			return strings.EqualFold(path.Base(t.path), target)
		})
	}
	if !exactOnly {
		steps = append(steps, func(t linkTarget) bool {
			for _, a := range t.aliases {
				if strings.EqualFold(a, target) {
					return true
				}
			}
			return false
		})
	}
	for _, step := range steps {
		candidates := []string{}
		for _, t := range idx.targets {
			if step(t) {
				candidates = append(candidates, t.path)
			}
		}
		sort.Strings(candidates)
		if len(candidates) == 1 {
			return candidates[0], []string{}
		}
		if len(candidates) > 1 {
			return "", candidates
		}
	}
	return "", []string{}
}

// Links shares one incremental filesystem refresh across concurrent requests.
// The returned snapshot is immutable; refreshes never hold Vault.mu.
func (v *Vault) Links() (*LinkIndex, error) { return v.cachedLinks() }

func (idx *LinkIndex) prepareQueries() {
	idx.outgoing = map[string][]Reference{}
	idx.backlinks = map[string][]Reference{}
	idx.unresolved = []Reference{}
	idx.orphans = []map[string]string{}
	inbound := map[string]bool{}
	for _, r := range idx.References {
		idx.outgoing[r.Source] = append(idx.outgoing[r.Source], r)
		if r.Path != nil {
			idx.backlinks[*r.Path] = append(idx.backlinks[*r.Path], r)
			if r.Source != *r.Path {
				inbound[*r.Path] = true
			}
		}
		if r.Status != "resolved" {
			idx.unresolved = append(idx.unresolved, r)
		}
	}
	for _, n := range idx.Notes {
		if !inbound[n.Path] && !isExcalidrawName(n.Path) {
			idx.orphans = append(idx.orphans, map[string]string{"path": n.Path})
		}
	}
}
func (idx *LinkIndex) Outgoing(p string) []Reference {
	return append([]Reference{}, idx.outgoing[p]...)
}
func (idx *LinkIndex) Backlinks(p string) []Reference {
	return append([]Reference{}, idx.backlinks[p]...)
}
func (idx *LinkIndex) Unresolved() []Reference { return append([]Reference{}, idx.unresolved...) }
func (idx *LinkIndex) Orphans() []map[string]string {
	return append([]map[string]string{}, idx.orphans...)
}

// RewriteError explicitly exposes every file not rewritten after a relocation.
type RewriteError struct {
	Files   []string `json:"unrewrittenFiles"`
	Changed []string `json:"changedFiles"`
}

func (e *RewriteError) Error() string { return fmt.Sprintf("reference rewrite failed: %v", e.Files) }

type replacement struct {
	start, end int
	text       string
}

func mappedPath(p, old, next string) string {
	if p == old {
		return next
	}
	if strings.HasPrefix(p, old+"/") {
		return next + strings.TrimPrefix(p, old)
	}
	return p
}

func (v *Vault) rewriteReferences(before *LinkIndex, old, next string) ([]string, error) {
	after, err := v.Links()
	if err != nil {
		files := []string{}
		for _, note := range before.Notes {
			if len(before.Outgoing(note.Path)) > 0 {
				files = append(files, mappedPath(note.Path, old, next))
			}
		}
		return []string{}, &RewriteError{Files: files, Changed: []string{}}
	}
	changed := []string{}
	failed := []string{}
	for _, note := range before.Notes {
		source := mappedPath(note.Path, old, next)
		refs := before.Outgoing(note.Path)
		if len(refs) == 0 {
			continue
		}
		content, err := v.ReadNote(source)
		if err != nil {
			failed = append(failed, source)
			continue
		}
		refs = extractReferences(note.Path, content.Body, v.workspaceSlug)
		for i := range refs {
			resolved, candidates := before.resolve(refs[i].target, isExactPathKind(refs[i].Kind))
			refs[i].Candidates = candidates
			if resolved != "" {
				refs[i].Path = &resolved
			}
		}
		edits := []replacement{}
		canvasChanges := map[string]string{}
		for _, r := range refs {
			if r.Path == nil {
				continue
			}
			dest := mappedPath(*r.Path, old, next)
			if dest == *r.Path && (source == note.Path || r.Kind != "markdown") {
				continue
			}
			if r.Kind == "maxa-note" {
				encoded := (&url.URL{Path: dest}).EscapedPath()
				edits = append(edits, replacement{r.start, r.end, r.maxaPrefix + encoded + r.maxaSuffix})
				continue
			}
			if r.Kind == "maxa-pipeline" {
				if strings.HasPrefix(dest, "pipelines/") && strings.HasSuffix(dest, ".md") {
					newSlug := strings.TrimSuffix(strings.TrimPrefix(dest, "pipelines/"), ".md")
					if pipelineSlugRE.MatchString(newSlug) {
						edits = append(edits, replacement{r.start, r.end, r.maxaPrefix + newSlug + r.maxaSuffix})
					}
				}
				continue
			}
			rawTarget, _ := splitAnchor(r.Raw)
			target := dest
			if r.Kind == "markdown" {
				if strings.HasPrefix(r.Raw, "/") {
					target = "/" + dest
				} else {
					rel, e := filepath.Rel(filepath.FromSlash(path.Dir(source)), filepath.FromSlash(dest))
					if e != nil {
						failed = append(failed, source)
						continue
					}
					target = filepath.ToSlash(rel)
				}
				target = (&url.URL{Path: target}).EscapedPath()
			} else if r.Kind != "canvas" {
				if !strings.Contains(rawTarget, "/") {
					bare := strings.TrimSuffix(path.Base(dest), ".md")
					resolved, _ := after.resolve(bare, false)
					if resolved == dest {
						target = bare
					}
				}
				if strings.HasSuffix(strings.ToLower(dest), ".md") && !strings.HasSuffix(strings.ToLower(rawTarget), ".md") {
					target = strings.TrimSuffix(target, ".md")
				}
				if strings.HasPrefix(rawTarget, "/") {
					target = "/" + strings.TrimPrefix(target, "/")
				}
			}
			if r.Kind == "canvas" {
				canvasChanges[*r.NodeID] = dest
			} else {
				anchor := r.Anchor
				if r.Kind == "markdown" {
					if i := strings.Index(r.Raw, "#"); i >= 0 {
						anchor = r.Raw[i:]
					}
				}
				edits = append(edits, replacement{r.start, r.end, target + anchor})
			}
		}
		body := content.Body
		if len(canvasChanges) > 0 {
			// RawMessage preserves all unknown fields, node/edge order and numbers.
			var c map[string]json.RawMessage
			var nodes []map[string]json.RawMessage
			if json.Unmarshal([]byte(body), &c) != nil || json.Unmarshal(c["nodes"], &nodes) != nil {
				failed = append(failed, source)
				continue
			}
			for _, n := range nodes {
				var id string
				_ = json.Unmarshal(n["id"], &id)
				if dest, ok := canvasChanges[id]; ok {
					n["file"], _ = json.Marshal(dest)
				}
			}
			c["nodes"], _ = json.Marshal(nodes)
			data, e := json.MarshalIndent(c, "", "  ")
			if e != nil {
				failed = append(failed, source)
				continue
			}
			body = string(data) + "\n"
		} else {
			sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
			for _, e := range edits {
				if e.start < 0 || e.end > len(body) {
					failed = append(failed, source)
					continue
				}
				body = body[:e.start] + e.text + body[e.end:]
			}
		}
		if body != content.Body { // CAS protects externally changed content during rewrite.
			v.mu.Lock()
			current, e := v.readNoteLocked(source)
			if e == nil && current.Version != content.Version {
				e = &VersionConflict{Version: current.Version, Body: current.Body}
			}
			if e == nil {
				_, e = v.writeNoteLocked(source, body)
			}
			v.mu.Unlock()
			if e != nil {
				failed = append(failed, source)
			} else {
				changed = append(changed, source)
			}
		}
	}
	sort.Strings(changed)
	if len(failed) > 0 {
		return changed, &RewriteError{Files: failed, Changed: changed}
	}
	return changed, nil
}

// Check a graph path without exposing an excluded source or target.
func (v *Vault) CheckVisible(rel string) error { _, err := v.visibleJoin(v.root, rel); return err }
