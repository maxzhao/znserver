package schedule

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ErrInvalidMeetingNote indicates a malformed meeting note or invalid meeting mutation.
var ErrInvalidMeetingNote = errors.New("invalid meeting note")

var validMeetingStatuses = map[string]bool{
	"scheduled":   true,
	"in_progress": true,
	"completed":   true,
	"cancelled":   true,
}

var (
	rfc3339OffsetRe      = regexp.MustCompile(`(Z|[+-]\d{2}:\d{2})$`)
	meetingPipelineRefRe = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9-]{0,63}#[A-Za-z0-9][A-Za-z0-9_-]{0,63}|[a-z0-9][a-z0-9-]{0,63}(?:/[a-z0-9][a-z0-9_-]{0,63}){0,2})$`)
)

// ValidateMeetingPipelineRef validates an optional meeting pipeline_ref
// (<slug>#<NodeID> or legacy <slug>[/<phase_id>[/<slice_id>]]).
func ValidateMeetingPipelineRef(value string) (string, error) {
	s := strings.TrimSpace(value)
	if !meetingPipelineRefRe.MatchString(s) {
		return "", fmt.Errorf("%w: pipeline_ref must match <slug>#<NodeID> or <slug>[/<phase_id>[/<slice_id>]]: %q", ErrInvalidMeetingNote, value)
	}
	return s, nil
}

// ValidateMeetingID verifies YYYY-MM-DD-<slug> syntax and calendar date.
func ValidateMeetingID(id string) error {
	m := meetingIDRe.FindStringSubmatch(id)
	if m == nil {
		return fmt.Errorf("%w: meeting_id must match YYYY-MM-DD-<slug>: %q", ErrInvalidMeetingNote, id)
	}
	if _, err := ValidateISODate(m[1], "meeting_id date prefix"); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidMeetingNote, err)
	}
	return nil
}

// ValidateMeetingStatus verifies the meeting lifecycle status enum.
func ValidateMeetingStatus(status string) (string, error) {
	s := strings.TrimSpace(status)
	if !validMeetingStatuses[s] {
		return "", fmt.Errorf("%w: invalid meeting status %q (expected scheduled|in_progress|completed|cancelled)", ErrInvalidMeetingNote, status)
	}
	return s, nil
}

// ParseRFC3339Strict validates an RFC 3339 timestamp with explicit timezone offset.
func ParseRFC3339Strict(value, field string) (time.Time, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return time.Time{}, fmt.Errorf("%w: %s must be a non-blank RFC 3339 timestamp", ErrInvalidMeetingNote, field)
	}
	if !strings.ContainsAny(text, "Tt") {
		return time.Time{}, fmt.Errorf("%w: %s must include a time component (T): %s", ErrInvalidMeetingNote, field, value)
	}
	if !rfc3339OffsetRe.MatchString(text) {
		return time.Time{}, fmt.Errorf("%w: %s must include an explicit timezone offset (Z or ±HH:MM): %s", ErrInvalidMeetingNote, field, value)
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid RFC 3339 %s %q: %v", ErrInvalidMeetingNote, field, value, err)
	}
	return t, nil
}

// MeetingNote holds parsed metadata for a `.maxa/meetings/YYYY-MM-DD-<slug>.md` file.
type MeetingNote struct {
	MeetingID    string
	Path         string
	Title        string
	DisplayTitle string
	Status       string
	StartAt      string
	EndAt        string
	MeetingType  string
	ManagerRole  string
	Participants []string
	RelatedTasks []string
	Verdict      string
	ChatSaveID   string
	PipelineRef  string
}

// splitFrontmatterBytes locates the exact byte bounds of YAML frontmatter in raw.
// raw[:fmStart] is the opening delimiter (`---\n` or `---\r\n`),
// raw[fmStart:fmEnd] is the YAML payload (ending with a newline),
// and raw[fmEnd:] begins with the closing `---` line followed byte-for-byte by the Markdown body.
func splitFrontmatterBytes(raw []byte) (fmStart, fmEnd int, newline string, ok bool) {
	if bytes.HasPrefix(raw, []byte("---\r\n")) {
		fmStart = 5
		newline = "\r\n"
	} else if bytes.HasPrefix(raw, []byte("---\n")) {
		fmStart = 4
		newline = "\n"
	} else {
		return 0, 0, "", false
	}

	pos := fmStart
	for pos <= len(raw) {
		lineEnd := bytes.IndexByte(raw[pos:], '\n')
		var line []byte
		var nextPos int
		if lineEnd < 0 {
			line = raw[pos:]
			nextPos = len(raw) + 1
		} else {
			line = raw[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		}
		trimmed := bytes.TrimSuffix(line, []byte("\r"))
		if bytes.Equal(trimmed, []byte("---")) {
			return fmStart, pos, newline, true
		}
		pos = nextPos
	}
	return 0, 0, "", false
}

// ParseMeetingNote parses a meeting note's YAML frontmatter. Returns (nil, nil)
// when the file is not a `type: meeting` note.
func ParseMeetingNote(raw []byte, meetingID, vaultRelPath string) (*MeetingNote, error) {
	fmStart, fmEnd, _, ok := splitFrontmatterBytes(raw)
	if !ok {
		return nil, nil
	}
	var fm map[string]any
	if err := yaml.Unmarshal(raw[fmStart:fmEnd], &fm); err != nil {
		return nil, fmt.Errorf("%w: YAML parse error: %v", ErrInvalidMeetingNote, err)
	}
	if fm == nil || strings.TrimSpace(anyToString(fm["type"])) != "meeting" {
		return nil, nil
	}

	title := strings.TrimSpace(anyToString(fm["title"]))
	displayTitle := title
	if title == "" {
		title = meetingID
		displayTitle = meetingID
	}

	return &MeetingNote{
		MeetingID:    meetingID,
		Path:         vaultRelPath,
		Title:        title,
		DisplayTitle: displayTitle,
		Status:       strings.TrimSpace(anyToString(fm["status"])),
		StartAt:      strings.TrimSpace(anyToString(fm["start_at"])),
		EndAt:        strings.TrimSpace(anyToString(fm["end_at"])),
		MeetingType:  strings.TrimSpace(anyToString(fm["meeting_type"])),
		ManagerRole:  strings.TrimSpace(anyToString(fm["manager_role"])),
		Participants: anyToStringSlice(fm["participants"]),
		RelatedTasks: anyToStringSlice(fm["related_tasks"]),
		Verdict:      strings.TrimSpace(anyToString(fm["verdict"])),
		ChatSaveID:   strings.TrimSpace(anyToString(fm["chat_save_id"])),
		PipelineRef:  strings.TrimSpace(anyToString(fm["pipeline_ref"])),
	}, nil
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case time.Time:
		return x.Format(time.RFC3339)
	default:
		return fmt.Sprint(x)
	}
}

func anyToStringSlice(v any) []string {
	if v == nil {
		return []string{}
	}
	switch xs := v.(type) {
	case []string:
		out := make([]string, 0, len(xs))
		for _, s := range xs {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(xs))
		for _, item := range xs {
			if t := strings.TrimSpace(anyToString(item)); t != "" {
				out = append(out, t)
			}
		}
		return out
	default:
		return []string{}
	}
}

// MeetingNotePatch describes a PATCH /api/maxa/schedule/meetings/{meeting_id} mutation.
type MeetingNotePatch struct {
	StartAt *string
	EndAt   *string
	Status  *string
}

// HasAny reports whether at least one field is present in the patch.
func (p MeetingNotePatch) HasAny() bool {
	return p.StartAt != nil || p.EndAt != nil || p.Status != nil
}

var statusTagTokenRe = regexp.MustCompile(`status/(scheduled|in_progress|completed|cancelled)`)

// PatchMeetingNote validates and splices start_at, end_at, and/or status inside
// the YAML frontmatter of a meeting note, preserving all other frontmatter keys,
// comments, and the complete Markdown body byte-for-byte.
func PatchMeetingNote(raw []byte, meetingID, vaultRelPath string, patch MeetingNotePatch) ([]byte, *MeetingNote, error) {
	if !patch.HasAny() {
		return nil, nil, fmt.Errorf("%w: at least one of start_at, end_at, status must be supplied", ErrInvalidMeetingNote)
	}
	fmStart, fmEnd, newline, ok := splitFrontmatterBytes(raw)
	if !ok {
		return nil, nil, fmt.Errorf("%w: meeting note is missing YAML frontmatter fences", ErrInvalidMeetingNote)
	}
	existing, err := ParseMeetingNote(raw, meetingID, vaultRelPath)
	if err != nil {
		return nil, nil, err
	}
	if existing == nil {
		return nil, nil, fmt.Errorf("%w: note is not type: meeting", ErrInvalidMeetingNote)
	}

	newStart := existing.StartAt
	newEnd := existing.EndAt
	newStatus := existing.Status

	if patch.StartAt != nil {
		if _, err := ParseRFC3339Strict(*patch.StartAt, "start_at"); err != nil {
			return nil, nil, err
		}
		newStart = strings.TrimSpace(*patch.StartAt)
	}
	if patch.EndAt != nil {
		if _, err := ParseRFC3339Strict(*patch.EndAt, "end_at"); err != nil {
			return nil, nil, err
		}
		newEnd = strings.TrimSpace(*patch.EndAt)
	}
	if patch.Status != nil {
		st, err := ValidateMeetingStatus(*patch.Status)
		if err != nil {
			return nil, nil, err
		}
		newStatus = st
	}

	startTime, err := ParseRFC3339Strict(newStart, "start_at")
	if err != nil {
		return nil, nil, err
	}
	endTime, err := ParseRFC3339Strict(newEnd, "end_at")
	if err != nil {
		return nil, nil, err
	}
	if !endTime.After(startTime) {
		return nil, nil, fmt.Errorf("%w: end_at (%s) must be strictly after start_at (%s)", ErrInvalidMeetingNote, newEnd, newStart)
	}
	if _, err := ValidateMeetingStatus(newStatus); err != nil {
		return nil, nil, err
	}

	fmText := strings.ReplaceAll(string(raw[fmStart:fmEnd]), "\r\n", "\n")
	lines := strings.Split(fmText, "\n")
	hadTrailingNL := len(lines) > 0 && lines[len(lines)-1] == ""
	if hadTrailingNL {
		lines = lines[:len(lines)-1]
	}

	updates := map[string]string{}
	if patch.StartAt != nil {
		updates["start_at"] = MarshalJSONStringUnescaped(newStart)
	}
	if patch.EndAt != nil {
		updates["end_at"] = MarshalJSONStringUnescaped(newEnd)
	}
	if patch.Status != nil {
		updates["status"] = newStatus
	}

	replaced := map[string]bool{}
	inTagsBlock := false
	for i, line := range lines {
		// Check top-level keys only (column 0, non-comment).
		if line != "" && line[0] != ' ' && line[0] != '\t' && line[0] != '#' {
			inTagsBlock = false
			if m := metaKeyLineRe.FindStringSubmatch(line); m != nil {
				key := m[1]
				if val, ok := updates[key]; ok {
					comment := trailingYAMLComment(m[2])
					lines[i] = key + ": " + val + comment
					replaced[key] = true
					continue
				}
				if key == "tags" && patch.Status != nil {
					if strings.TrimSpace(m[2]) == "" {
						inTagsBlock = true
					} else {
						lines[i] = statusTagTokenRe.ReplaceAllString(line, "status/"+newStatus)
					}
					continue
				}
			}
		} else if inTagsBlock && patch.Status != nil {
			lines[i] = statusTagTokenRe.ReplaceAllString(line, "status/"+newStatus)
		}
	}

	// Append any missing updated keys at the end of frontmatter.
	for _, key := range []string{"status", "start_at", "end_at"} {
		if val, ok := updates[key]; ok && !replaced[key] {
			lines = append(lines, key+": "+val)
		}
	}

	var next bytes.Buffer
	next.Write(raw[:fmStart])
	if len(lines) > 0 {
		next.WriteString(strings.Join(lines, newline))
		if hadTrailingNL {
			next.WriteString(newline)
		}
	}
	// Preserve closing `---` and complete Markdown body byte-for-byte!
	next.Write(raw[fmEnd:])
	out := next.Bytes()

	parsed, err := ParseMeetingNote(out, meetingID, vaultRelPath)
	if err != nil || parsed == nil {
		return nil, nil, fmt.Errorf("%w: spliced frontmatter failed verification: %v", ErrInvalidMeetingNote, err)
	}
	if parsed.StartAt != newStart || parsed.EndAt != newEnd || parsed.Status != newStatus {
		return nil, nil, fmt.Errorf("%w: spliced frontmatter values mismatch", ErrInvalidMeetingNote)
	}
	return out, parsed, nil
}

// trailingYAMLComment preserves an optional inline `# ...` comment outside quotes.
func trailingYAMLComment(valPart string) string {
	var quote byte
	for i := 0; i < len(valPart); i++ {
		c := valPart[i]
		if quote != 0 {
			if quote == '"' && c == '\\' {
				i++
				continue
			}
			if c == quote {
				if quote == '\'' && i+1 < len(valPart) && valPart[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || valPart[i-1] == ' ' || valPart[i-1] == '\t') {
			// Include preceding whitespace before `#`.
			ws := i
			for ws > 0 && (valPart[ws-1] == ' ' || valPart[ws-1] == '\t') {
				ws--
			}
			if ws == i {
				return " " + valPart[i:]
			}
			return valPart[ws:]
		}
	}
	return ""
}
