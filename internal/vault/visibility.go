package vault

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var ErrInvalidPrefix = errors.New("projectPathPrefix must be relative, slash-terminated and contain no dot segments")

func validProjectPrefix(s string) bool {
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "/") || !strings.HasSuffix(s, "/") || strings.ContainsAny(s, "\\:\x00\r\n") {
		return false
	}
	for _, p := range strings.Split(strings.TrimSuffix(s, "/"), "/") {
		if p == "" || p == "." || p == ".." {
			return false
		}
	}
	return true
}

type exclusionRule struct {
	re               *regexp.Regexp
	include, subtree bool
	prefix           string
}
// ExclusionMatcher evaluates compiled vault exclusion patterns with last-match-wins
// semantics and subtree-pruning support. Callers treat an instance as immutable.
type ExclusionMatcher struct{ rules []exclusionRule }

type exclusionMatcher = ExclusionMatcher

// CompileExclusions compiles glob-like vault excludedPaths patterns into an
// immutable matcher.
func CompileExclusions(patterns []string) *ExclusionMatcher {
	matcher := &ExclusionMatcher{}
	for _, pattern := range patterns {
		include := strings.HasPrefix(pattern, "!")
		pattern = strings.TrimPrefix(strings.TrimPrefix(pattern, "!"), "/")
		if pattern == "" {
			continue
		}
		directory := strings.HasSuffix(pattern, "/")
		pattern = strings.TrimSuffix(pattern, "/")
		prefix := pattern
		if i := strings.IndexByte(prefix, '*'); i >= 0 {
			prefix = prefix[:i]
		}
		var b strings.Builder
		b.WriteString("^")
		for i := 0; i < len(pattern); i++ {
			if pattern[i] != '*' {
				b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
				continue
			}
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		}
		if directory {
			b.WriteString("(?:/.*)?")
		}
		b.WriteString("$")
		matcher.rules = append(matcher.rules, exclusionRule{regexp.MustCompile(b.String()), include, directory || strings.HasSuffix(pattern, "**"), prefix})
	}
	return matcher
}

func compileExclusions(patterns []string) *ExclusionMatcher {
	return CompileExclusions(patterns)
}

func normalizeExcludedRel(rel string) string {
	return strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rel)), "./")
}

// Excluded reports whether a vault-relative path is excluded.
func (m *ExclusionMatcher) Excluded(rel string) bool {
	return m.excluded(normalizeExcludedRel(rel))
}

func (m *ExclusionMatcher) excluded(rel string) bool {
	// Project metadata and private bundle state are never reachable as Vault assets.
	if rel == "_meta.yaml" || IsBundlePrivatePath(rel) {
		return true
	}
	if m == nil {
		return false
	}
	excluded := false
	for _, r := range m.rules {
		if r.re.MatchString(rel) {
			excluded = !r.include
		}
	}
	return excluded
}

// Prunes reports whether dir (vault-relative, slash-separated) and its entire
// subtree are covered by an exclusion rule with no intersecting later re-include.
func (m *ExclusionMatcher) Prunes(dir string) bool {
	if dir == "" || dir == "." {
		return false
	}
	if IsBundlePrivatePath(dir) {
		return true
	}
	if m == nil {
		return false
	}
	covering := -1
	for i, r := range m.rules {
		if !r.include && r.subtree && (r.re.MatchString(dir) || r.re.MatchString(dir+"/")) {
			covering = i
		}
	}
	if covering < 0 {
		return false
	}
	for _, r := range m.rules[covering+1:] {
		if r.include && (strings.HasPrefix(r.prefix, dir+"/") || strings.HasPrefix(dir+"/", r.prefix) || r.prefix == dir) {
			return false
		}
	}
	return true
}

func (m *ExclusionMatcher) prunes(dir string) bool {
	return m.Prunes(dir)
}

// ExcludedPath evaluates paths independently, with last-match-wins semantics.
func ExcludedPath(rel string, patterns []string) bool {
	return CompileExclusions(patterns).Excluded(rel)
}

func (v *Vault) IsExcluded(rel string) bool {
	_, matcher, err := v.getSettingsWithMatcher()
	return err != nil || matcher.Excluded(rel)
}

// IsBundlePrivatePath detects private bundle review stores and runtime state
// even through normalized, slash-variant, or case-variant paths.
func IsBundlePrivatePath(raw string) bool {
	slash := strings.ReplaceAll(raw, `\`, "/")
	for _, s := range strings.Split(slash, "/") {
		if strings.EqualFold(s, ".zenbundle") {
			return true
		}
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+slash), "/")
	segs := strings.Split(cleaned, "/")
	if len(segs) >= 2 {
		if strings.EqualFold(segs[0], "artifacts") && strings.EqualFold(segs[1], "bundles") {
			return true
		}
		if strings.EqualFold(segs[0], "tmp") && strings.EqualFold(segs[1], "zenbundle") {
			return true
		}
	}
	return false
}

func (v *Vault) checkVisibleAbs(abs string) error {
	_, matcher, err := v.getSettingsWithMatcher()
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(v.root, abs)
	if err != nil {
		return err
	}
	if IsBundlePrivatePath(rel) || matcher.Excluded(rel) {
		return os.ErrNotExist
	}
	if target, err := filepath.EvalSymlinks(abs); err == nil && target != abs {
		rel, err = filepath.Rel(v.root, target)
		if err != nil {
			return err
		}
		if IsBundlePrivatePath(rel) || matcher.Excluded(rel) {
			return os.ErrNotExist
		}
	}
	return nil
}

func (v *Vault) visibleJoin(root, rel string) (string, error) {
	abs, err := SafeJoin(root, rel)
	if err != nil {
		return "", err
	}
	if err = v.checkVisibleAbs(abs); err != nil {
		return "", err
	}
	return abs, nil
}

// walkRootAllowed checks once before WalkDir whether folderRoot is an existing
// non-symlink directory inside rootCanonical and not pruned by matcher.
func (v *Vault) walkRootAllowed(folderRoot, rootCanonical string, matcher *ExclusionMatcher) (bool, error) {
	if filepath.Clean(folderRoot) == filepath.Clean(v.root) {
		return true, nil
	}
	linfo, err := os.Lstat(folderRoot)
	if err != nil {
		if isSkippableWalkErr(err) {
			return false, nil
		}
		return false, err
	}
	target, err := filepath.EvalSymlinks(folderRoot)
	if err != nil {
		return false, nil
	}
	targetRel, err := filepath.Rel(rootCanonical, target)
	if err != nil {
		return false, nil
	}
	targetRelPosix := filepath.ToSlash(targetRel)
	if targetRelPosix == ".." || strings.HasPrefix(targetRelPosix, "../") || IsBundlePrivatePath(targetRelPosix) {
		return false, nil
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		// WalkDir uses Lstat on the root and would not descend into a symlinked folderRoot anyway;
		// reject symlinked roots that escape, touch dotfiles, or point to excluded targets.
		return false, nil
	}
	relRoot, err := filepath.Rel(v.root, folderRoot)
	if err != nil {
		return false, nil
	}
	relPosix := filepath.ToSlash(relRoot)
	if IsBundlePrivatePath(relPosix) || matcher.prunes(relPosix) {
		return false, nil
	}
	return true, nil
}

// walkSymlinkInfo validates a symlink encountered during WalkDir, ensuring its
// resolved target remains within rootCanonical and passes visibility checks.
func (v *Vault) walkSymlinkInfo(abs, rootCanonical string, matcher *ExclusionMatcher, requireRegular bool) (fs.FileInfo, bool) {
	target, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, false
	}
	targetRel, err := filepath.Rel(rootCanonical, target)
	if err != nil {
		return nil, false
	}
	targetRelPosix := filepath.ToSlash(targetRel)
	if targetRelPosix == "." || targetRelPosix == ".." || strings.HasPrefix(targetRelPosix, "../") ||
		IsBundlePrivatePath(targetRelPosix) || hasDotSegment(targetRelPosix) || matcher.excluded(targetRelPosix) {
		return nil, false
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, false
	}
	if requireRegular && !info.Mode().IsRegular() {
		return nil, false
	}
	return info, true
}

// A recursive mutation must not move/delete a hidden child as a side effect.
func (v *Vault) checkVisibleTree(source, dest string) error {
	return filepath.WalkDir(source, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = v.checkVisibleAbs(p); err != nil {
			return err
		}
		if dest != "" {
			rel, _ := filepath.Rel(source, p)
			return v.checkVisibleAbs(filepath.Join(dest, rel))
		}
		return nil
	})
}
