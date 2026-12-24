package vault

import (
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrInvalidAssetQuery reports malformed pagination, sort, or order query
// parameters passed to QueryAssets.
var ErrInvalidAssetQuery = errors.New("invalid asset query")

const (
	defaultAssetQueryLimit = 80
	maxAssetQueryLimit     = 500
	assetCursorPrefix      = "v1:"
)

// buildLinkAssets derives cached AssetMeta entries (with per-directory sibling
// order and referencing-note counts) from a linkSnapshot's file map and
// resolved references.
func buildLinkAssets(files map[string]*linkFile, idx *LinkIndex) []AssetMeta {
	assetPaths := make([]string, 0)
	assetPathSet := make(map[string]struct{})
	// lower basename -> unique asset path, or "" if ambiguous.
	assetBaseMap := make(map[string]string)

	for rel, f := range files {
		if f.note {
			continue
		}
		assetPaths = append(assetPaths, rel)
		assetPathSet[rel] = struct{}{}
		base := strings.ToLower(path.Base(rel))
		if _, exists := assetBaseMap[base]; !exists {
			assetBaseMap[base] = rel
		} else {
			assetBaseMap[base] = ""
		}
	}
	sort.Strings(assetPaths)

	usedByAsset := make(map[string][]string, len(assetPaths))
	for rel, f := range files {
		if !f.note || f.folder == FolderTrash {
			continue
		}
		seenInNote := make(map[string]struct{})
		for _, r := range idx.outgoing[rel] {
			if r.Path != nil {
				if _, isAsset := assetPathSet[*r.Path]; isAsset {
					seenInNote[*r.Path] = struct{}{}
				}
				continue
			}
			if r.Kind == "markdown" {
				if resolved := resolveAssetFast(assetPathSet, assetBaseMap, rel, r.Raw); resolved != "" {
					seenInNote[resolved] = struct{}{}
				}
			}
		}
		for assetPath := range seenInNote {
			usedByAsset[assetPath] = append(usedByAsset[assetPath], rel)
		}
	}

	dirOrder := make(map[string]int)
	assets := make([]AssetMeta, len(assetPaths))
	for i, rel := range assetPaths {
		f := files[rel]
		dir := path.Dir(rel)
		order := dirOrder[dir]
		dirOrder[dir] = order + 1
		name := path.Base(rel)
		usedIn := usedByAsset[rel]
		if len(usedIn) > 0 {
			sort.Strings(usedIn)
		}
		assets[i] = AssetMeta{
			Path:         rel,
			Name:         name,
			Kind:         kindForExt(strings.ToLower(path.Ext(name))),
			SiblingOrder: order,
			Size:         f.info.Size(),
			UpdatedAt:    f.info.ModTime().UnixMilli(),
			UsedCount:    len(usedIn),
			UsedIn:       usedIn,
		}
	}
	return assets
}

func cloneAssetMeta(a AssetMeta) AssetMeta {
	if len(a.UsedIn) > 0 {
		copied := make([]string, len(a.UsedIn))
		copy(copied, a.UsedIn)
		a.UsedIn = copied
	}
	return a
}

// resolveAssetFast mirrors resolveAssetReference in O(1) using precomputed
// asset path and unique-basename maps.
func resolveAssetFast(
	assetPathSet map[string]struct{},
	assetBaseMap map[string]string,
	notePath string,
	href string,
) string {
	trimmed := strings.TrimSpace(href)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
		return ""
	}
	if schemeRe.MatchString(trimmed) {
		return ""
	}
	noteDir := ""
	if i := strings.LastIndexByte(notePath, '/'); i >= 0 {
		noteDir = notePath[:i]
	}
	decoded := assetDecodeHref(trimmed)
	isAbs := strings.HasPrefix(decoded, "/")
	var target string
	switch {
	case isAbs:
		target = strings.TrimLeft(decoded, "/")
	case noteDir != "":
		target = posixJoin(noteDir, decoded)
	default:
		target = decoded
	}
	target = posixNormalize(target)
	if strings.HasPrefix(target, "../") || target == ".." {
		return ""
	}
	if _, ok := assetPathSet[target]; ok {
		return target
	}
	if !isAbs && noteDir != "" {
		rootTarget := posixNormalize(decoded)
		if rootTarget != "" && rootTarget != target && !strings.HasPrefix(rootTarget, "../") && rootTarget != ".." {
			if _, ok := assetPathSet[rootTarget]; ok {
				return rootTarget
			}
		}
	}
	base := strings.ToLower(lastPathSegment(target))
	if base == "" {
		return ""
	}
	if match := assetBaseMap[base]; match != "" {
		return match
	}
	return ""
}

// Assets returns a defensive copy of all indexed assets sorted by UpdatedAt
// descending (with Path ascending tiebreak).
func (idx *LinkIndex) Assets() []AssetMeta {
	out := make([]AssetMeta, len(idx.assets))
	for i, a := range idx.assets {
		out[i] = cloneAssetMeta(a)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// QueryAssets filters, sorts, and cursor-paginates indexed assets without
// re-walking or re-reading notes on each query when files are unchanged.
func (v *Vault) QueryAssets(opts AssetQueryOptions) (AssetQueryResult, error) {
	sortBy := strings.ToLower(strings.TrimSpace(opts.Sort))
	switch sortBy {
	case "", "updated", "modified":
		sortBy = "updated"
	case "name", "size", "type", "used":
	default:
		return AssetQueryResult{}, fmt.Errorf("%w: unsupported sort %q", ErrInvalidAssetQuery, opts.Sort)
	}

	order := strings.ToLower(strings.TrimSpace(opts.Order))
	switch order {
	case "":
		if sortBy == "name" || sortBy == "type" {
			order = "asc"
		} else {
			order = "desc"
		}
	case "asc", "desc":
	default:
		return AssetQueryResult{}, fmt.Errorf("%w: unsupported order %q", ErrInvalidAssetQuery, opts.Order)
	}

	limit := opts.Limit
	if limit == 0 {
		limit = defaultAssetQueryLimit
	} else if limit < 0 {
		return AssetQueryResult{}, fmt.Errorf("%w: limit must be positive", ErrInvalidAssetQuery)
	} else if limit > maxAssetQueryLimit {
		limit = maxAssetQueryLimit
	}

	offset, err := decodeAssetCursor(opts.Cursor)
	if err != nil {
		return AssetQueryResult{}, err
	}

	idx, err := v.Links()
	if err != nil {
		return AssetQueryResult{}, err
	}

	kindFilter, hasKindFilter := parseAssetKindFilter(opts.Kinds)
	qLower := strings.ToLower(strings.TrimSpace(opts.Query))

	countsByKind := map[string]int{
		"image": 0,
		"pdf":   0,
		"audio": 0,
		"video": 0,
		"file":  0,
		"svg":   0,
	}

	matched := make([]AssetMeta, 0, len(idx.assets))
	for _, a := range idx.assets {
		if qLower != "" &&
			!strings.Contains(strings.ToLower(a.Name), qLower) &&
			!strings.Contains(strings.ToLower(a.Path), qLower) {
			continue
		}
		countsByKind[a.Kind]++
		if isSVGAssetName(a.Name) {
			countsByKind["svg"]++
		}
		if hasKindFilter && !matchesAssetKind(a, kindFilter) {
			continue
		}
		matched = append(matched, a)
	}

	dir := 1
	if order == "desc" {
		dir = -1
	}
	sort.Slice(matched, func(i, j int) bool {
		a, b := matched[i], matched[j]
		cmp := 0
		switch sortBy {
		case "updated":
			cmp = cmpInt64(a.UpdatedAt, b.UpdatedAt)
		case "size":
			cmp = cmpInt64(a.Size, b.Size)
		case "used":
			cmp = cmpInt(a.UsedCount, b.UsedCount)
		case "type":
			cmp = naturalCompare(a.Kind, b.Kind)
		case "name":
			cmp = naturalCompare(a.Name, b.Name)
		}
		if cmp == 0 {
			cmp = naturalCompare(a.Name, b.Name)
		}
		cmp *= dir
		if cmp == 0 {
			return a.Path < b.Path
		}
		return cmp < 0
	})

	total := len(matched)
	if offset >= total {
		return AssetQueryResult{
			Items:        []AssetMeta{},
			NextCursor:   nil,
			Total:        total,
			CountsByKind: countsByKind,
		}, nil
	}

	end := offset + limit
	if end > total {
		end = total
	}
	items := make([]AssetMeta, end-offset)
	for i, a := range matched[offset:end] {
		items[i] = cloneAssetMeta(a)
	}

	var nextCursor *string
	if end < total {
		token := encodeAssetCursor(end)
		nextCursor = &token
	}

	return AssetQueryResult{
		Items:        items,
		NextCursor:   nextCursor,
		Total:        total,
		CountsByKind: countsByKind,
	}, nil
}

func parseAssetKindFilter(kinds []string) (map[string]struct{}, bool) {
	if len(kinds) == 0 {
		return nil, false
	}
	set := make(map[string]struct{})
	for _, raw := range kinds {
		for _, part := range strings.Split(raw, ",") {
			k := strings.ToLower(strings.TrimSpace(part))
			if k == "" {
				continue
			}
			if k == "all" {
				return nil, false
			}
			if k == "other" {
				k = "file"
			}
			set[k] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil, false
	}
	return set, true
}

func isSVGAssetName(name string) bool {
	ext := filepath.Ext(name)
	return strings.EqualFold(ext, ".svg") || strings.EqualFold(ext, ".svgz")
}

func matchesAssetKind(a AssetMeta, kinds map[string]struct{}) bool {
	if _, ok := kinds[a.Kind]; ok {
		return true
	}
	if _, ok := kinds["svg"]; ok && isSVGAssetName(a.Name) {
		return true
	}
	return false
}

func encodeAssetCursor(offset int) string {
	raw := assetCursorPrefix + strconv.Itoa(offset)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeAssetCursor(cursor string) (int, error) {
	trimmed := strings.TrimSpace(cursor)
	if trimmed == "" {
		return 0, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid cursor", ErrInvalidAssetQuery)
	}
	text := string(decoded)
	if !strings.HasPrefix(text, assetCursorPrefix) {
		return 0, fmt.Errorf("%w: invalid cursor", ErrInvalidAssetQuery)
	}
	offset, err := strconv.Atoi(strings.TrimPrefix(text, assetCursorPrefix))
	if err != nil || offset < 0 {
		return 0, fmt.Errorf("%w: invalid cursor", ErrInvalidAssetQuery)
	}
	return offset, nil
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpInt64(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// naturalCompare compares strings case-insensitively with ASCII digit runs
// compared by numeric value, breaking ties by exact byte order.
func naturalCompare(a, b string) int {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		if isASCIIDigit(a[ia]) && isASCIIDigit(b[ib]) {
			ea := ia
			for ea < len(a) && isASCIIDigit(a[ea]) {
				ea++
			}
			eb := ib
			for eb < len(b) && isASCIIDigit(b[eb]) {
				eb++
			}
			if cmp := compareDigitRuns(a[ia:ea], b[ib:eb]); cmp != 0 {
				return cmp
			}
			ia, ib = ea, eb
			continue
		}
		ra, wa := utf8.DecodeRuneInString(a[ia:])
		rb, wb := utf8.DecodeRuneInString(b[ib:])
		la, lb := unicode.ToLower(ra), unicode.ToLower(rb)
		if la < lb {
			return -1
		}
		if la > lb {
			return 1
		}
		ia += wa
		ib += wb
	}
	if ia < len(a) {
		return 1
	}
	if ib < len(b) {
		return -1
	}
	return strings.Compare(a, b)
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func compareDigitRuns(a, b string) int {
	sa := strings.TrimLeft(a, "0")
	sb := strings.TrimLeft(b, "0")
	if len(sa) != len(sb) {
		return cmpInt(len(sa), len(sb))
	}
	if sa != sb {
		return strings.Compare(sa, sb)
	}
	return 0
}
