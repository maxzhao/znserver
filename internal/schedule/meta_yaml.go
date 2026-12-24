package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// TaskMetaFields defines the canonical 16-field ordering matching
// abilities/task-admin/scripts/lib/frontmatter.py TASK_META_FIELDS.
var TaskMetaFields = []string{
	"name",
	"description",
	"status",
	"priority",
	"dependencies",
	"created",
	"updated",
	"workspace",
	"start_date",
	"due_date",
	"milestone",
	"blocked_by_meeting",
	"pipeline_ref",
	"execution_mode",
	"owner_role",
	"participants",
}

var taskMetaFieldOrder = func() map[string]int {
	m := make(map[string]int, len(TaskMetaFields))
	for i, k := range TaskMetaFields {
		m[k] = i
	}
	return m
}()

var validTaskStatuses = map[string]bool{
	"pending":     true,
	"in-progress": true,
	"done":        true,
	"review":      true,
	"deferred":    true,
	"cancelled":   true,
}

var yamlBareLiterals = map[string]bool{
	"true":  true,
	"false": true,
	"null":  true,
	"yes":   true,
	"no":    true,
	"on":    true,
	"off":   true,
	"~":     true,
}

var validExecutionModes = map[string]bool{
	"single_role":  true,
	"orchestrated": true,
}

var (
	metaKeyLineRe  = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_-]*):[ \t]*(.*)$`)
	isoDateRe      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	meetingIDRe    = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})-[a-z0-9][a-z0-9-]{0,63}$`)
	roleIDRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	pipelineRefRe  = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9-]{0,63}#[A-Za-z0-9][A-Za-z0-9_-]{0,63}|[a-z0-9][a-z0-9-]{0,63}/[a-z0-9][a-z0-9_-]{0,63}/[a-z0-9][a-z0-9_-]{0,63})$`)
	intLiteralRe   = regexp.MustCompile(`^-?\d+$`)
	floatLiteralRe = regexp.MustCompile(`^-?\d+\.\d+$`)
	numLiteralRe   = regexp.MustCompile(`^-?\d+(?:\.\d+)?$`)
	tagNameRe      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// ErrInvalidTaskMeta indicates a malformed TaskAdmin _meta.yaml file or update.
var ErrInvalidTaskMeta = errors.New("invalid task metadata")

// ValidateTagName checks a TaskAdmin tag name.
func ValidateTagName(tag string) error {
	if !tagNameRe.MatchString(tag) {
		return fmt.Errorf("%w: invalid tag name %q", ErrInvalidTaskMeta, tag)
	}
	return nil
}

// ValidateISODate verifies YYYY-MM-DD syntax and calendar validity.
func ValidateISODate(value, field string) (string, error) {
	if !isoDateRe.MatchString(value) {
		return "", fmt.Errorf("%w: %s must be a valid YYYY-MM-DD date string", ErrInvalidTaskMeta, field)
	}
	if _, err := time.Parse("2006-01-02", value); err != nil {
		return "", fmt.Errorf("%w: %s is not a valid calendar date: %s", ErrInvalidTaskMeta, field, value)
	}
	return value, nil
}

// ValidateMilestone enforces the single-line 1..128 char non-blank label rule
// matching abilities/task-admin/scripts/lib/frontmatter.py.
func ValidateMilestone(value string) (string, error) {
	if strings.ContainsAny(value, "\r\n\t\x00") {
		return "", fmt.Errorf("%w: milestone must be a single-line string without control/tab characters", ErrInvalidTaskMeta)
	}
	cleaned := strings.TrimSpace(value)
	n := utf8.RuneCountInString(cleaned)
	if n == 0 || n > 128 {
		return "", fmt.Errorf("%w: milestone must be 1..128 non-blank characters", ErrInvalidTaskMeta)
	}
	if yamlBareLiterals[strings.ToLower(cleaned)] {
		return "", fmt.Errorf("%w: milestone cannot be a bare YAML boolean/null literal: %s", ErrInvalidTaskMeta, cleaned)
	}
	return cleaned, nil
}

// ValidateBlockedByMeeting validates a canonical YYYY-MM-DD-<slug> meeting ID.
func ValidateBlockedByMeeting(value string) (string, error) {
	m := meetingIDRe.FindStringSubmatch(value)
	if m == nil {
		return "", fmt.Errorf("%w: blocked_by_meeting must match YYYY-MM-DD-<slug>: %s", ErrInvalidTaskMeta, value)
	}
	if _, err := ValidateISODate(m[1], "blocked_by_meeting date prefix"); err != nil {
		return "", err
	}
	return value, nil
}

// ValidatePipelineRef validates a Workflow v3 <slug>#<NodeID> or legacy
// <slug>/<phase_id>/<slice_id> task pipeline reference.
func ValidatePipelineRef(value string) (string, error) {
	if !pipelineRefRe.MatchString(value) {
		return "", fmt.Errorf("%w: pipeline_ref must match <slug>#<NodeID> or legacy <slug>/<phase_id>/<slice_id>: %s", ErrInvalidTaskMeta, value)
	}
	return value, nil
}

// ValidateExecutionMode validates TaskAdmin's execution_mode enum.
func ValidateExecutionMode(value string) (string, error) {
	if !validExecutionModes[value] {
		return "", fmt.Errorf("%w: execution_mode must be one of single_role, orchestrated: %s", ErrInvalidTaskMeta, value)
	}
	return value, nil
}

// ValidateRoleID validates a canonical Role identifier (^[a-z0-9][a-z0-9-]{0,63}$).
func ValidateRoleID(value, field string) (string, error) {
	if !roleIDRe.MatchString(value) {
		return "", fmt.Errorf("%w: %s must match ^[a-z0-9][a-z0-9-]{0,63}$: %s", ErrInvalidTaskMeta, field, value)
	}
	return value, nil
}

// ValidateParticipants validates an inline list of unique role IDs and enforces
// that non-empty participants require execution_mode == "orchestrated".
func ValidateParticipants(raw any, executionMode string) ([]any, error) {
	items, err := extractStringSlice(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: participants: %v", ErrInvalidTaskMeta, err)
	}
	seen := make(map[string]bool, len(items))
	out := make([]any, 0, len(items))
	for _, item := range items {
		roleID, err := ValidateRoleID(item, "participants item")
		if err != nil {
			return nil, err
		}
		if seen[roleID] {
			return nil, fmt.Errorf("%w: duplicate participant role ID: %s", ErrInvalidTaskMeta, roleID)
		}
		seen[roleID] = true
		out = append(out, roleID)
	}
	effectiveMode := executionMode
	if effectiveMode == "" {
		effectiveMode = "single_role"
	}
	if len(out) > 0 && effectiveMode != "orchestrated" {
		return nil, fmt.Errorf("%w: participants cannot be non-empty when execution_mode is %q (requires orchestrated)", ErrInvalidTaskMeta, effectiveMode)
	}
	return out, nil
}

// ValidateTaskStatus checks TaskAdmin's status enum.
func ValidateTaskStatus(value string) (string, error) {
	if !validTaskStatuses[value] {
		return "", fmt.Errorf("%w: invalid task status %q", ErrInvalidTaskMeta, value)
	}
	return value, nil
}

// ValidateTaskScheduleFields validates start_date, due_date, start_date <= due_date,
// milestone, blocked_by_meeting, pipeline_ref, execution_mode, owner_role, and
// participants on a parsed metadata map.
func ValidateTaskScheduleFields(fields map[string]any) error {
	var startDate, dueDate string
	if raw, ok := fields["start_date"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%w: start_date must be a string", ErrInvalidTaskMeta)
		}
		v, err := ValidateISODate(s, "start_date")
		if err != nil {
			return err
		}
		fields["start_date"] = v
		startDate = v
	}
	if raw, ok := fields["due_date"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%w: due_date must be a string", ErrInvalidTaskMeta)
		}
		v, err := ValidateISODate(s, "due_date")
		if err != nil {
			return err
		}
		fields["due_date"] = v
		dueDate = v
	}
	if startDate != "" && dueDate != "" && startDate > dueDate {
		return fmt.Errorf("%w: start_date (%s) must be <= due_date (%s)", ErrInvalidTaskMeta, startDate, dueDate)
	}
	if raw, ok := fields["milestone"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%w: milestone must be a string", ErrInvalidTaskMeta)
		}
		v, err := ValidateMilestone(s)
		if err != nil {
			return err
		}
		fields["milestone"] = v
	}
	if raw, ok := fields["blocked_by_meeting"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%w: blocked_by_meeting must be a string", ErrInvalidTaskMeta)
		}
		v, err := ValidateBlockedByMeeting(s)
		if err != nil {
			return err
		}
		fields["blocked_by_meeting"] = v
	}
	if raw, ok := fields["pipeline_ref"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%w: pipeline_ref must be a string", ErrInvalidTaskMeta)
		}
		v, err := ValidatePipelineRef(s)
		if err != nil {
			return err
		}
		fields["pipeline_ref"] = v
	}
	var executionMode string
	if raw, ok := fields["execution_mode"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%w: execution_mode must be a string", ErrInvalidTaskMeta)
		}
		v, err := ValidateExecutionMode(s)
		if err != nil {
			return err
		}
		fields["execution_mode"] = v
		executionMode = v
	}
	if raw, ok := fields["owner_role"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%w: owner_role must be a string", ErrInvalidTaskMeta)
		}
		v, err := ValidateRoleID(s, "owner_role")
		if err != nil {
			return err
		}
		fields["owner_role"] = v
	}
	if raw, ok := fields["participants"]; ok && raw != nil {
		validated, err := ValidateParticipants(raw, executionMode)
		if err != nil {
			return err
		}
		fields["participants"] = validated
	}
	return nil
}

type metaLineKind int

const (
	metaLineRaw metaLineKind = iota
	metaLineKey
)

type metaLine struct {
	kind  metaLineKind
	key   string
	raw   string
	dirty bool
}

// TaskMetaDoc represents a parsed bare single-line TaskAdmin _meta.yaml file,
// retaining comments, blank lines, and untouched unknown keys verbatim.
type TaskMetaDoc struct {
	Fields  map[string]any
	lines   []metaLine
	newline string
}

// ParseTaskMeta parses a bare single-line TaskAdmin _meta.yaml payload.
// It rejects --- frontmatter fences and multi-line YAML block sequences.
func ParseTaskMeta(raw []byte) (*TaskMetaDoc, error) {
	newline := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		newline = "\r\n"
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if strings.HasPrefix(text, "---") {
		return nil, fmt.Errorf("%w: frontmatter-wrapped metadata (---) is unsupported", ErrInvalidTaskMeta)
	}

	rawLines := strings.Split(text, "\n")
	// Drop single trailing empty split element produced by terminating newline.
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	doc := &TaskMetaDoc{
		Fields:  make(map[string]any),
		lines:   make([]metaLine, 0, len(rawLines)),
		newline: newline,
	}

	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			doc.lines = append(doc.lines, metaLine{kind: metaLineRaw, raw: line})
			continue
		}
		if trimmed == "---" || trimmed == "..." {
			return nil, fmt.Errorf("%w: YAML document marker %q is unsupported", ErrInvalidTaskMeta, trimmed)
		}
		// Reject any leading whitespace (indented block sequences / nested mappings).
		if line[0] == ' ' || line[0] == '\t' {
			return nil, fmt.Errorf("%w: indented/block YAML line is unsupported: %q", ErrInvalidTaskMeta, line)
		}
		m := metaKeyLineRe.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("%w: unsupported YAML line: %q", ErrInvalidTaskMeta, line)
		}
		key := m[1]
		valStr := strings.TrimSpace(m[2])
		val, err := parseYAMLScalarOrArray(valStr)
		if err != nil {
			return nil, fmt.Errorf("%w: key %q: %v", ErrInvalidTaskMeta, key, err)
		}
		doc.Fields[key] = val
		doc.lines = append(doc.lines, metaLine{
			kind: metaLineKey,
			key:  key,
			raw:  line,
		})
	}

	// Validate dependencies shape if present.
	if depRaw, ok := doc.Fields["dependencies"]; ok && depRaw != nil {
		if _, err := extractIntSlice(depRaw); err != nil {
			return nil, fmt.Errorf("%w: dependencies: %v", ErrInvalidTaskMeta, err)
		}
	}

	return doc, nil
}

func parseYAMLScalarOrArray(value string) (any, error) {
	if value == "" {
		return "", nil
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		return parseInlineYAMLArray(value)
	}
	if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") && len(value) >= 2 {
		var s string
		if err := json.Unmarshal([]byte(value), &s); err != nil {
			return nil, fmt.Errorf("invalid double-quoted YAML scalar %s: %w", value, err)
		}
		return s, nil
	}
	if strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'") && len(value) >= 2 {
		inner := value[1 : len(value)-1]
		// Validate that single quotes inside are properly doubled ('').
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\'' {
				if i+1 < len(inner) && inner[i+1] == '\'' {
					i++
					continue
				}
				return nil, fmt.Errorf("invalid single-quoted YAML scalar %s", value)
			}
		}
		return strings.ReplaceAll(inner, "''", "'"), nil
	}
	switch strings.ToLower(value) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "~":
		return nil, nil
	}
	if intLiteralRe.MatchString(value) {
		n, err := strconv.ParseInt(value, 10, 64)
		if err == nil {
			return n, nil
		}
	}
	if floatLiteralRe.MatchString(value) {
		f, err := strconv.ParseFloat(value, 64)
		if err == nil {
			return f, nil
		}
	}
	return value, nil
}

func parseInlineYAMLArray(value string) ([]any, error) {
	inner := strings.TrimSpace(value[1 : len(value)-1])
	if inner == "" {
		return []any{}, nil
	}
	tokens, err := splitInlineArray(inner)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(tokens))
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		v, err := parseYAMLScalarOrArray(tok)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func splitInlineArray(inner string) ([]string, error) {
	var parts []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if quote != 0 {
			cur.WriteByte(c)
			if quote == '"' && c == '\\' && i+1 < len(inner) {
				i++
				cur.WriteByte(inner[i])
				continue
			}
			if c == quote {
				if quote == '\'' && i+1 < len(inner) && inner[i+1] == '\'' {
					i++
					cur.WriteByte(inner[i])
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == ',' {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in inline array")
	}
	parts = append(parts, cur.String())
	return parts, nil
}

// NeedsYAMLQuoting mirrors abilities/task-admin/scripts/lib/frontmatter.py needs_quoting.
func NeedsYAMLQuoting(value string) bool {
	if value == "" {
		return true
	}
	if strings.TrimSpace(value) != value {
		return true
	}
	if strings.ContainsRune(`"'[]{}|>&*!%@`+"`#,?:-", rune(value[0])) {
		return true
	}
	if strings.ContainsAny(value, "\n\r\t:#") {
		return true
	}
	if yamlBareLiterals[strings.ToLower(value)] {
		return true
	}
	if numLiteralRe.MatchString(value) {
		return true
	}
	return false
}

// MarshalJSONStringUnescaped matches Python json.dumps(text, ensure_ascii=False).
func MarshalJSONStringUnescaped(text string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(text)
	return strings.TrimSuffix(buf.String(), "\n")
}

// SerializeYAMLValue serializes a single-line scalar or inline array identically
// to abilities/task-admin/scripts/lib/frontmatter.py serialize_value.
func SerializeYAMLValue(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case bool:
		if v {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case []int:
		parts := make([]string, len(v))
		for i, n := range v {
			parts[i] = strconv.Itoa(n)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = SerializeYAMLValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = SerializeYAMLValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case string:
		if NeedsYAMLQuoting(v) {
			return MarshalJSONStringUnescaped(v)
		}
		return v
	default:
		s := fmt.Sprint(v)
		if NeedsYAMLQuoting(s) {
			return MarshalJSONStringUnescaped(s)
		}
		return s
	}
}

// Set updates or inserts a key in the document. If the key is new, it is
// placed at its canonical TASK_META_FIELDS position (or appended at the end).
func (d *TaskMetaDoc) Set(key string, value any) {
	d.Fields[key] = value
	for i := range d.lines {
		if d.lines[i].kind == metaLineKey && d.lines[i].key == key {
			d.lines[i].dirty = true
			return
		}
	}
	newLine := metaLine{kind: metaLineKey, key: key, dirty: true}
	if targetOrd, known := taskMetaFieldOrder[key]; known {
		insertIdx := -1
		for i, ln := range d.lines {
			if ln.kind == metaLineKey {
				if ord, ok := taskMetaFieldOrder[ln.key]; ok {
					if ord < targetOrd {
						insertIdx = i + 1
					} else if insertIdx == -1 {
						insertIdx = i
						break
					}
				}
			}
		}
		if insertIdx >= 0 && insertIdx <= len(d.lines) {
			d.lines = append(d.lines[:insertIdx], append([]metaLine{newLine}, d.lines[insertIdx:]...)...)
			return
		}
	}
	d.lines = append(d.lines, newLine)
}

// Delete removes a key from the document cleanly.
func (d *TaskMetaDoc) Delete(key string) {
	delete(d.Fields, key)
	filtered := d.lines[:0]
	for _, ln := range d.lines {
		if ln.kind == metaLineKey && ln.key == key {
			continue
		}
		filtered = append(filtered, ln)
	}
	d.lines = filtered
}

// Serialize emits the bare single-line YAML document, preserving comments,
// blank lines, and untouched keys verbatim while serializing modified/added
// fields with frontmatter.py-compatible single-line formatting.
func (d *TaskMetaDoc) Serialize() []byte {
	return d.serialize(false)
}

// SerializeReencoded re-serializes every key via SerializeYAMLValue while
// preserving comment and blank lines in place.
func (d *TaskMetaDoc) SerializeReencoded() []byte {
	return d.serialize(true)
}

func (d *TaskMetaDoc) serialize(reencodeAll bool) []byte {
	out := make([]string, 0, len(d.lines))
	emitted := make(map[string]bool, len(d.Fields))
	for _, ln := range d.lines {
		if ln.kind == metaLineRaw {
			out = append(out, ln.raw)
			continue
		}
		val, exists := d.Fields[ln.key]
		if !exists || val == nil {
			continue
		}
		if emitted[ln.key] {
			continue
		}
		emitted[ln.key] = true
		if !reencodeAll && !ln.dirty {
			out = append(out, ln.raw)
		} else {
			out = append(out, ln.key+": "+SerializeYAMLValue(val))
		}
	}
	for _, field := range TaskMetaFields {
		if !emitted[field] {
			if val, ok := d.Fields[field]; ok && val != nil {
				out = append(out, field+": "+SerializeYAMLValue(val))
				emitted[field] = true
			}
		}
	}
	nl := d.newline
	if nl == "" {
		nl = "\n"
	}
	if len(out) == 0 {
		return []byte{}
	}
	return []byte(strings.Join(out, nl) + nl)
}

// StringField returns a string field or "".
func (d *TaskMetaDoc) StringField(key string) string {
	v, ok := d.Fields[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// Dependencies returns the normalized positive integer dependency slice.
func (d *TaskMetaDoc) Dependencies() []int {
	raw, ok := d.Fields["dependencies"]
	if !ok || raw == nil {
		return []int{}
	}
	deps, err := extractIntSlice(raw)
	if err != nil {
		return []int{}
	}
	return deps
}

// Participants returns the normalized role ID slice from `participants`.
func (d *TaskMetaDoc) Participants() []string {
	raw, ok := d.Fields["participants"]
	if !ok || raw == nil {
		return nil
	}
	items, err := extractStringSlice(raw)
	if err != nil {
		return nil
	}
	return items
}

func extractStringSlice(raw any) ([]string, error) {
	switch v := raw.(type) {
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expected string item, got %T", item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected inline string array, got %T", raw)
	}
}

func extractIntSlice(raw any) ([]int, error) {
	switch v := raw.(type) {
	case []int:
		out := make([]int, len(v))
		copy(out, v)
		return out, nil
	case []any:
		out := make([]int, 0, len(v))
		for _, item := range v {
			switch n := item.(type) {
			case int:
				out = append(out, n)
			case int64:
				out = append(out, int(n))
			default:
				return nil, fmt.Errorf("expected integer dependency, got %T", item)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected inline integer array, got %T", raw)
	}
}

// OptionalString distinguishes omitted JSON fields, explicit null (clear), and string values.
type OptionalString struct {
	Set   bool
	Null  bool
	Value string
}

func (o *OptionalString) UnmarshalJSON(data []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		o.Null = true
		o.Value = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("expected string or null")
	}
	o.Null = false
	o.Value = s
	return nil
}

// OptionalStringSlice distinguishes omitted fields, explicit null (clear), and string slices.
type OptionalStringSlice struct {
	Set   bool
	Null  bool
	Value []string
}

// TaskMetaPatch describes a PATCH /api/maxa/schedule/tasks/{tag}/{id} update.
type TaskMetaPatch struct {
	StartDate        OptionalString
	DueDate          OptionalString
	Milestone        OptionalString
	BlockedByMeeting OptionalString
	PipelineRef      OptionalString
	ExecutionMode    OptionalString
	OwnerRole        OptionalString
	Participants     OptionalStringSlice
	Status           OptionalString
}

// HasAny reports whether at least one patchable field was supplied.
func (p TaskMetaPatch) HasAny() bool {
	return p.StartDate.Set || p.DueDate.Set || p.Milestone.Set || p.BlockedByMeeting.Set ||
		p.PipelineRef.Set || p.ExecutionMode.Set || p.OwnerRole.Set || p.Participants.Set || p.Status.Set
}

// UpdateTaskMeta parses, validates, patches, updates `updated`, serializes, and
// round-trip verifies a TaskAdmin _meta.yaml file.
func UpdateTaskMeta(raw []byte, patch TaskMetaPatch, nowUTC time.Time) ([]byte, *TaskMetaDoc, error) {
	if !patch.HasAny() {
		return nil, nil, fmt.Errorf("%w: at least one field must be provided", ErrInvalidTaskMeta)
	}
	doc, err := ParseTaskMeta(raw)
	if err != nil {
		return nil, nil, err
	}

	if patch.Status.Set {
		if patch.Status.Null {
			return nil, nil, fmt.Errorf("%w: status cannot be cleared to null", ErrInvalidTaskMeta)
		}
		st, err := ValidateTaskStatus(patch.Status.Value)
		if err != nil {
			return nil, nil, err
		}
		doc.Set("status", st)
	}

	applyClearable := func(key string, opt OptionalString, validate func(string) (string, error)) error {
		if !opt.Set {
			return nil
		}
		if opt.Null {
			doc.Delete(key)
			return nil
		}
		cleaned, err := validate(opt.Value)
		if err != nil {
			return err
		}
		doc.Set(key, cleaned)
		return nil
	}

	if err := applyClearable("start_date", patch.StartDate, func(s string) (string, error) {
		return ValidateISODate(s, "start_date")
	}); err != nil {
		return nil, nil, err
	}
	if err := applyClearable("due_date", patch.DueDate, func(s string) (string, error) {
		return ValidateISODate(s, "due_date")
	}); err != nil {
		return nil, nil, err
	}
	if err := applyClearable("milestone", patch.Milestone, ValidateMilestone); err != nil {
		return nil, nil, err
	}
	if err := applyClearable("blocked_by_meeting", patch.BlockedByMeeting, ValidateBlockedByMeeting); err != nil {
		return nil, nil, err
	}
	if err := applyClearable("pipeline_ref", patch.PipelineRef, ValidatePipelineRef); err != nil {
		return nil, nil, err
	}
	if err := applyClearable("execution_mode", patch.ExecutionMode, ValidateExecutionMode); err != nil {
		return nil, nil, err
	}
	if err := applyClearable("owner_role", patch.OwnerRole, func(s string) (string, error) {
		return ValidateRoleID(s, "owner_role")
	}); err != nil {
		return nil, nil, err
	}
	if patch.Participants.Set {
		if patch.Participants.Null {
			doc.Delete("participants")
		} else {
			doc.Set("participants", patch.Participants.Value)
		}
	}

	if err := ValidateTaskScheduleFields(doc.Fields); err != nil {
		return nil, nil, err
	}

	doc.Set("updated", nowUTC.UTC().Format("2006-01-02T15:04:05.000Z"))
	out := doc.Serialize()

	// Self-verify round-trip before returning any bytes for publication.
	verified, err := ParseTaskMeta(out)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: serialized metadata failed round-trip verification: %v", ErrInvalidTaskMeta, err)
	}
	return out, verified, nil
}
