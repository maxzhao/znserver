package pipeline

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/ZenNotes/znserver/internal/vault"
	"gopkg.in/yaml.v3"
)

// SpecSummaryDTO is the read-only spec projection for a pipeline slice.
type SpecSummaryDTO struct {
	Path           string `json:"path"`
	Exists         bool   `json:"exists"`
	Status         string `json:"status,omitempty"`
	Authority      string `json:"authority,omitempty"`
	SemanticSHA256 string `json:"semantic_sha256,omitempty"`
}

var htmlCommentRe = regexp.MustCompile(`(?s)<!--.*?-->`)

// NormalizeSpecRef normalizes a slice spec_ref to a vault-relative POSIX path.
func NormalizeSpecRef(specRef string) string {
	p := strings.TrimSpace(strings.ReplaceAll(specRef, "\\", "/"))
	for strings.HasPrefix(p, "./") || strings.HasPrefix(p, "/") {
		if strings.HasPrefix(p, "./") {
			p = p[2:]
		} else {
			p = p[1:]
		}
	}
	p = strings.TrimPrefix(p, ".maxa/")
	return p
}

// CanonicalizeNormativeDoc matches abilities/spec-admin/scripts/inspect_spec.py
// canonicalize_normative_doc byte-for-byte.
func CanonicalizeNormativeDoc(authority, status, capability, body string) string {
	cleaned := htmlCommentRe.ReplaceAllString(strings.ReplaceAll(body, "\r\n", "\n"), "")
	rawLines := strings.Split(strings.ReplaceAll(cleaned, "\r", "\n"), "\n")
	collapsed := make([]string, 0, len(rawLines))
	prevBlank := false
	for _, ln := range rawLines {
		trimmed := strings.TrimRightFunc(ln, unicode.IsSpace)
		isBlank := trimmed == ""
		if isBlank && prevBlank {
			continue
		}
		collapsed = append(collapsed, trimmed)
		prevBlank = isBlank
	}
	canonicalBody := strings.TrimSpace(strings.Join(collapsed, "\n"))
	return fmt.Sprintf("authority=%s\nstatus=%s\ncapability=%s\n---\n%s",
		strings.TrimSpace(authority),
		strings.TrimSpace(status),
		strings.TrimSpace(capability),
		canonicalBody,
	)
}

// ComputeSpecSemanticSHA256 computes the canonical normative fingerprint matching
// abilities/spec-admin/scripts/inspect_spec.py byte-for-byte for a single spec path.
func ComputeSpecSemanticSHA256(vaultRelPath, authority, status, capability, body string) string {
	block := "FILE:" + vaultRelPath + "\n" + CanonicalizeNormativeDoc(authority, status, capability, body)
	sum := sha256.Sum256([]byte(block))
	return hex.EncodeToString(sum[:])
}

// InspectSpec reads a slice's target spec note without mutating disk.
func InspectSpec(v *vault.Vault, specRef string) SpecSummaryDTO {
	rel := NormalizeSpecRef(specRef)
	dto := SpecSummaryDTO{
		Path:   rel,
		Exists: false,
	}
	if v == nil || rel == "" || v.IsExcluded(rel) {
		return dto
	}
	abs, err := vault.SafeJoin(v.Root(), rel)
	if err != nil {
		return dto
	}
	info, err := os.Lstat(abs)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return dto
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return dto
	}

	dto.Exists = true
	fmStart, fmEnd, bodyStart, ok := splitFrontmatterWithBodyStart(raw)
	if !ok {
		dto.SemanticSHA256 = ComputeSpecSemanticSHA256(rel, "", "", "", string(raw))
		return dto
	}
	var fm map[string]any
	if err := yaml.Unmarshal(raw[fmStart:fmEnd], &fm); err != nil || fm == nil {
		dto.SemanticSHA256 = ComputeSpecSemanticSHA256(rel, "", "", "", string(raw[bodyStart:]))
		return dto
	}
	authority := strings.TrimSpace(anyToString(fm["authority"]))
	status := strings.TrimSpace(anyToString(fm["status"]))
	capability := strings.TrimSpace(anyToString(fm["capability"]))
	dto.Authority = authority
	dto.Status = status
	dto.SemanticSHA256 = ComputeSpecSemanticSHA256(rel, authority, status, capability, string(raw[bodyStart:]))
	return dto
}

func splitFrontmatterWithBodyStart(raw []byte) (fmStart, fmEnd, bodyStart int, ok bool) {
	if bytes.HasPrefix(raw, []byte("---\r\n")) {
		fmStart = 5
	} else if bytes.HasPrefix(raw, []byte("---\n")) {
		fmStart = 4
	} else {
		return 0, 0, 0, false
	}

	pos := fmStart
	for pos <= len(raw) {
		lineEnd := bytes.IndexByte(raw[pos:], '\n')
		var line []byte
		var nextPos int
		if lineEnd < 0 {
			line = raw[pos:]
			nextPos = len(raw)
		} else {
			line = raw[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		}
		trimmed := bytes.TrimSuffix(line, []byte("\r"))
		if bytes.Equal(trimmed, []byte("---")) {
			return fmStart, pos, nextPos, true
		}
		if lineEnd < 0 {
			break
		}
		pos = nextPos
	}
	return 0, 0, 0, false
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}
