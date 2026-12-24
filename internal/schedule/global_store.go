package schedule

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

// ErrBookingExists indicates a booking ID already exists in schedule/bookings/.
var ErrBookingExists = errors.New("booking already exists")

var validBookingKinds = map[string]bool{
	"meeting":  true,
	"personal": true,
	"review":   true,
}

var bookingSlugSanitizeRe = regexp.MustCompile(`[^a-z0-9-]+`)
var bookingSlugValidRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// GlobalBooking represents one human-participating schedule entry stored in
// <global_vault>/schedule/bookings/<id>.md.
type GlobalBooking struct {
	ID           string   `json:"id"`
	MeetingID    string   `json:"meeting_id"`
	Kind         string   `json:"kind"`
	Path         string   `json:"path"`
	Version      string   `json:"version"`
	Title        string   `json:"title"`
	DisplayTitle string   `json:"displayTitle"`
	Status       string   `json:"status"`
	StartAt      string   `json:"start_at"`
	EndAt        string   `json:"end_at"`
	ProjectSlug  string   `json:"project_slug"`
	ProjectName  string   `json:"project_name,omitempty"`
	ProjectRoot  string   `json:"project_root,omitempty"`
	MeetingType  string   `json:"meeting_type,omitempty"`
	ManagerRole  string   `json:"manager_role,omitempty"`
	Participants []string `json:"participants"`
	RelatedTasks []string `json:"related_tasks"`
	PipelineRef  string   `json:"pipeline_ref,omitempty"`
	ChatSaveID   string   `json:"chat_save_id,omitempty"`
	Verdict      string   `json:"verdict,omitempty"`
	MinutesRef   string   `json:"minutes_ref,omitempty"`
	Agenda       string   `json:"agenda"`
}

// GlobalBookingFilter filters bookings listed from <global_vault>/schedule/bookings/.
type GlobalBookingFilter struct {
	From        *time.Time
	To          *time.Time
	ProjectSlug string // "" or "all" => all; "global" => empty/"global"; else exact match
}

// GlobalBookingCreateInput describes POST /api/maxa/schedule/events.
type GlobalBookingCreateInput struct {
	ID           string
	Slug         string
	Kind         string
	Title        string
	Status       string
	StartAt      string
	EndAt        string
	ProjectSlug  string
	ProjectRoot  string
	MeetingType  string
	ManagerRole  string
	Participants []string
	RelatedTasks []string
	PipelineRef  string
	Agenda       string
}

// GlobalBookingPatchInput describes PATCH /api/maxa/schedule/events/{id}.
type GlobalBookingPatchInput struct {
	Kind        *string
	Title       *string
	Status      *string
	StartAt     *string
	EndAt       *string
	ProjectSlug *string
	MinutesRef  *string
	Agenda      *string
}

// HasAny reports whether at least one field is mutated.
func (p GlobalBookingPatchInput) HasAny() bool {
	return p.Kind != nil || p.Title != nil || p.Status != nil || p.StartAt != nil ||
		p.EndAt != nil || p.ProjectSlug != nil || p.MinutesRef != nil || p.Agenda != nil
}

// GlobalLocksDir resolves ${MAXA_STATE_DIR:-${XDG_STATE_HOME:-~/.local/state}/maxa}/locks.
func GlobalLocksDir() string {
	if explicit := strings.TrimSpace(os.Getenv("MAXA_STATE_DIR")); explicit != "" {
		return filepath.Join(filepath.Clean(explicit), "locks")
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(filepath.Clean(xdg), "maxa", "locks")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".local", "state", "maxa", "locks")
	}
	return filepath.Join(".", ".local", "state", "maxa", "locks")
}

// WithGlobalScheduleLock acquires an intra-process mutex plus OS advisory flock on
// <state_dir>/locks/global-schedule.lock.
func WithGlobalScheduleLock(fn func() error) error {
	locksDir := GlobalLocksDir()
	if err := os.MkdirAll(locksDir, 0o700); err != nil {
		return fmt.Errorf("create global locks dir: %w", err)
	}
	if info, err := os.Lstat(locksDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("global locks dir must be a real directory: %s", locksDir)
	}
	_ = os.Chmod(locksDir, 0o700)

	lockFile := filepath.Join(locksDir, "global-schedule.lock")
	if info, lerr := os.Lstat(lockFile); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("global schedule lock must be a regular file: %s", lockFile)
		}
	} else if !os.IsNotExist(lerr) {
		return fmt.Errorf("lstat global schedule lock: %w", lerr)
	}

	mu := processMutexForPath(lockFile)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("open global schedule lock: %w", err)
	}
	defer f.Close()
	if st, serr := f.Stat(); serr != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("global schedule lock must be a regular file: %s", lockFile)
	}
	_ = f.Chmod(0o600)
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire global schedule flock: %w", err)
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()
	return fn()
}

// EnsureGlobalBookingsDir validates and optionally creates <scheduleDir>/bookings/.
func EnsureGlobalBookingsDir(scheduleDir string, create bool) (string, error) {
	if info, err := os.Lstat(scheduleDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("global schedule dir must be a real directory: %s", scheduleDir)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	bdir := filepath.Join(scheduleDir, "bookings")
	if info, err := os.Lstat(bdir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("global bookings dir must be a real directory: %s", bdir)
		}
		return bdir, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if !create {
		return bdir, nil
	}
	if err := os.MkdirAll(bdir, 0o700); err != nil {
		return "", err
	}
	return bdir, nil
}

// ValidateBookingKind validates kind enum (meeting|personal|review).
func ValidateBookingKind(raw string) (string, error) {
	k := strings.TrimSpace(strings.ToLower(raw))
	if !validBookingKinds[k] {
		return "", fmt.Errorf("%w: invalid booking kind %q (expected meeting|personal|review)", ErrInvalidMeetingNote, raw)
	}
	return k, nil
}

// NormalizeBookingProjectSlug normalizes empty or "global" project_slug to "".
func NormalizeBookingProjectSlug(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "global" || s == "__global__" {
		return ""
	}
	return s
}

func makeBookingID(startTime time.Time, rawSlug string, title string, loc *time.Location) (string, error) {
	if loc == nil {
		loc = time.UTC
	}
	datePrefix := startTime.In(loc).Format("2006-01-02")
	candidate := strings.TrimSpace(strings.ToLower(rawSlug))
	if candidate == "" {
		candidate = strings.ToLower(strings.TrimSpace(title))
		candidate = bookingSlugSanitizeRe.ReplaceAllString(candidate, "-")
		candidate = strings.Trim(candidate, "-")
		if len(candidate) > 40 {
			candidate = strings.Trim(candidate[:40], "-")
		}
	}
	if candidate == "" || !bookingSlugValidRe.MatchString(candidate) {
		candidate = fmt.Sprintf("event-%d", time.Now().UTC().UnixNano()%1000000)
	}
	id := datePrefix + "-" + candidate
	if err := ValidateMeetingID(id); err != nil {
		return "", err
	}
	return id, nil
}

// ParseGlobalBooking parses one markdown booking file from schedule/bookings/<id>.md.
func ParseGlobalBooking(raw []byte, fileID string, relPath string) (*GlobalBooking, error) {
	fmStart, fmEnd, _, ok := splitFrontmatterBytes(raw)
	if !ok {
		return nil, nil
	}
	var rawFM map[string]any
	if err := yaml.Unmarshal(raw[fmStart:fmEnd], &rawFM); err != nil {
		return nil, fmt.Errorf("%w: YAML parse error: %v", ErrInvalidMeetingNote, err)
	}
	if rawFM == nil {
		return nil, nil
	}
	kind := strings.TrimSpace(strings.ToLower(anyToString(rawFM["kind"])))
	noteType := strings.TrimSpace(strings.ToLower(anyToString(rawFM["type"])))
	if kind == "" {
		if noteType == "meeting" {
			kind = "meeting"
		} else {
			return nil, nil
		}
	}
	if !validBookingKinds[kind] {
		return nil, nil
	}

	id := strings.TrimSpace(anyToString(rawFM["id"]))
	if id == "" {
		id = fileID
	}
	title := strings.TrimSpace(anyToString(rawFM["title"]))
	if title == "" {
		title = id
	}
	status := strings.TrimSpace(anyToString(rawFM["status"]))
	if status == "" {
		status = "scheduled"
	}

	// Extract Markdown body after closing `---` line verbatim.
	body := ""
	if nl := bytes.IndexByte(raw[fmEnd:], '\n'); nl >= 0 {
		body = string(raw[fmEnd+nl+1:])
	}

	return &GlobalBooking{
		ID:           id,
		MeetingID:    id,
		Kind:         kind,
		Path:         relPath,
		Version:      SHA256Hex(raw),
		Title:        title,
		DisplayTitle: title,
		Status:       status,
		StartAt:      strings.TrimSpace(anyToString(rawFM["start_at"])),
		EndAt:        strings.TrimSpace(anyToString(rawFM["end_at"])),
		ProjectSlug:  NormalizeBookingProjectSlug(anyToString(rawFM["project_slug"])),
		ProjectRoot:  strings.TrimSpace(anyToString(rawFM["project_root"])),
		MeetingType:  strings.TrimSpace(anyToString(rawFM["meeting_type"])),
		ManagerRole:  strings.TrimSpace(anyToString(rawFM["manager_role"])),
		Participants: anyToStringSlice(rawFM["participants"]),
		RelatedTasks: anyToStringSlice(rawFM["related_tasks"]),
		PipelineRef:  strings.TrimSpace(anyToString(rawFM["pipeline_ref"])),
		ChatSaveID:   strings.TrimSpace(anyToString(rawFM["chat_save_id"])),
		Verdict:      strings.TrimSpace(anyToString(rawFM["verdict"])),
		MinutesRef:   strings.TrimSpace(anyToString(rawFM["minutes_ref"])),
		Agenda:       body,
	}, nil
}

func marshalBookingFrontmatter(fm map[string]any, body string) ([]byte, error) {
	// Quote ISO timestamps/dates so YAML 1.1/1.2 loaders preserve string type verbatim.
	root := &yaml.Node{Kind: yaml.MappingNode}
	preferredOrder := []string{
		"id", "kind", "type", "title", "status", "start_at", "end_at",
		"project_slug", "project_root", "meeting_type", "manager_role",
		"participants", "related_tasks", "pipeline_ref", "chat_save_id",
		"verdict", "minutes_ref", "tags", "sources",
	}
	seen := map[string]bool{}
	keys := make([]string, 0, len(fm))
	for _, k := range preferredOrder {
		if _, ok := fm[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	extraKeys := make([]string, 0)
	for k := range fm {
		if !seen[k] {
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)
	keys = append(keys, extraKeys...)

	for _, k := range keys {
		val := fm[k]
		if val == nil {
			continue
		}
		var vn yaml.Node
		if s, ok := val.(string); ok {
			style := yaml.Style(0)
			if k == "start_at" || k == "end_at" || k == "created_at" || k == "updated_at" {
				style = yaml.DoubleQuotedStyle
			}
			vn = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: style, Value: s}
		} else if t, ok := val.(time.Time); ok {
			vn = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: t.Format(time.RFC3339)}
		} else {
			if err := vn.Encode(val); err != nil {
				return nil, err
			}
		}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k},
			&vn,
		)
	}

	var buf bytes.Buffer
	buf.WriteString("---\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	buf.WriteString("---\n")
	buf.WriteString(body)
	return buf.Bytes(), nil
}

// ListGlobalBookings reads <scheduleDir>/bookings/*.md directly without writing any cache file.
func ListGlobalBookings(scheduleDir string, filter GlobalBookingFilter) ([]GlobalBooking, error) {
	bdir, err := EnsureGlobalBookingsDir(scheduleDir, false)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(bdir)
	if errors.Is(err, os.ErrNotExist) {
		return []GlobalBooking{}, nil
	}
	if err != nil {
		return nil, err
	}

	projFilter := strings.TrimSpace(filter.ProjectSlug)
	out := make([]GlobalBooking, 0, len(entries))
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || de.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(name, ".md") || ignoredMeetingFilenames[name] {
			continue
		}
		id := strings.TrimSuffix(name, ".md")
		if ValidateMeetingID(id) != nil {
			continue
		}
		fullPath := filepath.Join(bdir, name)
		st, serr := os.Lstat(fullPath)
		if serr != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			continue
		}
		raw, rerr := os.ReadFile(fullPath)
		if rerr != nil {
			continue
		}
		b, perr := ParseGlobalBooking(raw, id, "schedule/bookings/"+name)
		if perr != nil || b == nil {
			continue
		}

		if projFilter != "" && projFilter != "all" {
			if projFilter == "global" || projFilter == "__global__" {
				if b.ProjectSlug != "" {
					continue
				}
			} else if b.ProjectSlug != projFilter {
				continue
			}
		}

		if filter.From != nil || filter.To != nil {
			stT, errS := ParseRFC3339Strict(b.StartAt, "start_at")
			enT, errE := ParseRFC3339Strict(b.EndAt, "end_at")
			if errS == nil && errE == nil {
				if filter.From != nil && !enT.After(*filter.From) {
					continue
				}
				if filter.To != nil && !stT.Before(*filter.To) {
					continue
				}
			} else if errE == nil && filter.From != nil && !enT.After(*filter.From) {
				continue
			} else if errS == nil && filter.To != nil && !stT.Before(*filter.To) {
				continue
			}
		}

		out = append(out, *b)
	}

	sort.Slice(out, func(i, j int) bool {
		ti, ei := ParseRFC3339Strict(out[i].StartAt, "start_at")
		tj, ej := ParseRFC3339Strict(out[j].StartAt, "start_at")
		if ei == nil && ej == nil {
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
		} else if out[i].StartAt != out[j].StartAt {
			return out[i].StartAt < out[j].StartAt
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// CreateGlobalBooking atomically creates a new booking in <scheduleDir>/bookings/<id>.md.
func CreateGlobalBooking(scheduleDir string, input GlobalBookingCreateInput, loc *time.Location) (*GlobalBooking, error) {
	kind := input.Kind
	if strings.TrimSpace(kind) == "" {
		kind = "personal"
	}
	kind, err := ValidateBookingKind(kind)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(input.Title, "\r", " "), "\n", " "))
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidMeetingNote)
	}
	status := strings.TrimSpace(input.Status)
	if status == "" {
		status = "scheduled"
	}
	status, err = ValidateMeetingStatus(status)
	if err != nil {
		return nil, err
	}
	startT, err := ParseRFC3339Strict(input.StartAt, "start_at")
	if err != nil {
		return nil, err
	}
	endT, err := ParseRFC3339Strict(input.EndAt, "end_at")
	if err != nil {
		return nil, err
	}
	if !endT.After(startT) {
		return nil, fmt.Errorf("%w: end_at must be after start_at", ErrInvalidMeetingNote)
	}
	if input.PipelineRef != "" {
		if _, err := ValidateMeetingPipelineRef(input.PipelineRef); err != nil {
			return nil, err
		}
	}

	id := strings.TrimSpace(input.ID)
	if id != "" {
		if err := ValidateMeetingID(id); err != nil {
			return nil, err
		}
	} else {
		id, err = makeBookingID(startT, input.Slug, title, loc)
		if err != nil {
			return nil, err
		}
	}

	participants := input.Participants
	if participants == nil {
		participants = []string{}
	}
	relatedTasks := input.RelatedTasks
	if relatedTasks == nil {
		relatedTasks = []string{}
	}
	projSlug := NormalizeBookingProjectSlug(input.ProjectSlug)
	fm := map[string]any{
		"id":            id,
		"kind":          kind,
		"title":         title,
		"status":        status,
		"start_at":      strings.TrimSpace(input.StartAt),
		"end_at":        strings.TrimSpace(input.EndAt),
		"project_slug":  projSlug,
		"participants":  participants,
		"related_tasks": relatedTasks,
	}
	if kind == "meeting" {
		fm["type"] = "meeting"
	}
	if pr := strings.TrimSpace(input.ProjectRoot); pr != "" {
		fm["project_root"] = pr
	}
	if mt := strings.TrimSpace(input.MeetingType); mt != "" {
		fm["meeting_type"] = mt
	}
	if mr := strings.TrimSpace(input.ManagerRole); mr != "" {
		fm["manager_role"] = mr
	}
	if pref := strings.TrimSpace(input.PipelineRef); pref != "" {
		fm["pipeline_ref"] = pref
	}
	body := input.Agenda
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	payload, err := marshalBookingFrontmatter(fm, body)
	if err != nil {
		return nil, err
	}

	var created *GlobalBooking
	err = WithGlobalScheduleLock(func() error {
		bdir, derr := EnsureGlobalBookingsDir(scheduleDir, true)
		if derr != nil {
			return derr
		}
		target := filepath.Join(bdir, id+".md")
		if _, lerr := os.Lstat(target); lerr == nil {
			return ErrBookingExists
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return lerr
		}
		if werr := atomicWritePrivateFile(target, payload); werr != nil {
			return werr
		}
		created, derr = ParseGlobalBooking(payload, id, "schedule/bookings/"+id+".md")
		return derr
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// PatchGlobalBooking updates mutable fields of <scheduleDir>/bookings/<id>.md with baseVersion CAS.
func PatchGlobalBooking(scheduleDir, id, baseVersion string, patch GlobalBookingPatchInput) (*GlobalBooking, error) {
	if err := ValidateMeetingID(id); err != nil {
		return nil, err
	}
	if !patch.HasAny() {
		return nil, fmt.Errorf("%w: at least one field must be supplied", ErrInvalidMeetingNote)
	}
	var updated *GlobalBooking
	err := WithGlobalScheduleLock(func() error {
		bdir, derr := EnsureGlobalBookingsDir(scheduleDir, false)
		if derr != nil {
			return derr
		}
		target := filepath.Join(bdir, id+".md")
		info, lerr := os.Lstat(target)
		if errors.Is(lerr, os.ErrNotExist) {
			return os.ErrNotExist
		}
		if lerr != nil {
			return lerr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: booking file must be a regular non-symlink file", ErrInvalidMeetingNote)
		}
		raw, rerr := os.ReadFile(target)
		if rerr != nil {
			return rerr
		}
		curVer := SHA256Hex(raw)
		if baseVersion != curVer {
			return &ConflictError{Version: curVer}
		}

		fmStart, fmEnd, _, ok := splitFrontmatterBytes(raw)
		if !ok {
			return fmt.Errorf("%w: missing YAML frontmatter", ErrInvalidMeetingNote)
		}
		var fm map[string]any
		if uerr := yaml.Unmarshal(raw[fmStart:fmEnd], &fm); uerr != nil || fm == nil {
			return fmt.Errorf("%w: invalid YAML frontmatter", ErrInvalidMeetingNote)
		}
		body := ""
		if nl := bytes.IndexByte(raw[fmEnd:], '\n'); nl >= 0 {
			body = string(raw[fmEnd+nl+1:])
		}
		if patch.Kind != nil {
			k, kerr := ValidateBookingKind(*patch.Kind)
			if kerr != nil {
				return kerr
			}
			fm["kind"] = k
		}
		if patch.Title != nil {
			t := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(*patch.Title, "\r", " "), "\n", " "))
			if t == "" {
				return fmt.Errorf("%w: title cannot be blank", ErrInvalidMeetingNote)
			}
			fm["title"] = t
		}
		if patch.Status != nil {
			st, serr := ValidateMeetingStatus(*patch.Status)
			if serr != nil {
				return serr
			}
			fm["status"] = st
			if tags, ok := fm["tags"].([]any); ok {
				nextTags := make([]string, 0, len(tags)+1)
				for _, t := range tags {
					ts := strings.TrimSpace(anyToString(t))
					if ts != "" && !strings.HasPrefix(ts, "status/") {
						nextTags = append(nextTags, ts)
					}
				}
				nextTags = append(nextTags, "status/"+st)
				fm["tags"] = nextTags
			}
		}
		if patch.StartAt != nil {
			if _, serr := ParseRFC3339Strict(*patch.StartAt, "start_at"); serr != nil {
				return serr
			}
			fm["start_at"] = strings.TrimSpace(*patch.StartAt)
		}
		if patch.EndAt != nil {
			if _, eerr := ParseRFC3339Strict(*patch.EndAt, "end_at"); eerr != nil {
				return eerr
			}
			fm["end_at"] = strings.TrimSpace(*patch.EndAt)
		}
		if patch.ProjectSlug != nil {
			fm["project_slug"] = NormalizeBookingProjectSlug(*patch.ProjectSlug)
		}
		if patch.MinutesRef != nil {
			fm["minutes_ref"] = strings.TrimSpace(*patch.MinutesRef)
		}
		if patch.Agenda != nil {
			body = *patch.Agenda
			if body != "" && !strings.HasSuffix(body, "\n") {
				body += "\n"
			}
		}
		effStatus := strings.TrimSpace(anyToString(fm["status"]))
		if activeBookingStatuses[effStatus] {
			stT, serr := ParseRFC3339Strict(anyToString(fm["start_at"]), "start_at")
			enT, eerr := ParseRFC3339Strict(anyToString(fm["end_at"]), "end_at")
			if serr != nil || eerr != nil || !enT.After(stT) {
				return fmt.Errorf("%w: active booking requires end_at > start_at", ErrInvalidMeetingNote)
			}
		}
		payload, merr := marshalBookingFrontmatter(fm, body)
		if merr != nil {
			return merr
		}
		if werr := atomicWritePrivateFile(target, payload); werr != nil {
			return werr
		}
		updated, derr = ParseGlobalBooking(payload, id, "schedule/bookings/"+id+".md")
		return derr
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// DeleteGlobalBooking removes <scheduleDir>/bookings/<id>.md (never touches knowledge base meetings/).
func DeleteGlobalBooking(scheduleDir, id string, baseVersion *string) error {
	if err := ValidateMeetingID(id); err != nil {
		return err
	}
	return WithGlobalScheduleLock(func() error {
		bdir, derr := EnsureGlobalBookingsDir(scheduleDir, false)
		if derr != nil {
			return derr
		}
		target := filepath.Join(bdir, id+".md")
		info, lerr := os.Lstat(target)
		if errors.Is(lerr, os.ErrNotExist) {
			return os.ErrNotExist
		}
		if lerr != nil {
			return lerr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: booking file must be a regular non-symlink file", ErrInvalidMeetingNote)
		}
		if baseVersion != nil {
			raw, rerr := os.ReadFile(target)
			if rerr != nil {
				return rerr
			}
			curVer := SHA256Hex(raw)
			if *baseVersion != curVer {
				return &ConflictError{Version: curVer}
			}
		}
		return os.Remove(target)
	})
}

// BuildBusyBlocksFromGlobalBookings converts active global bookings into BusyBlocks.
// Cross-project masking stays strict when CurrentProjectRoot or CurrentProjectSlug is set.
func BuildBusyBlocksFromGlobalBookings(bookings []GlobalBooking, opts BusyBlocksOptions, currentSlug string) []BusyBlock {
	currentRoot := ""
	if strings.TrimSpace(opts.CurrentProjectRoot) != "" {
		currentRoot = canonicalDir(opts.CurrentProjectRoot)
	}
	blocks := make([]BusyBlock, 0, len(bookings))
	for _, b := range bookings {
		if !activeBookingStatuses[b.Status] {
			continue
		}
		stT, err1 := ParseRFC3339Strict(b.StartAt, "start_at")
		enT, err2 := ParseRFC3339Strict(b.EndAt, "end_at")
		if err1 != nil || err2 != nil || !enT.After(stT) {
			continue
		}
		if opts.From != nil && !enT.After(*opts.From) {
			continue
		}
		if opts.To != nil && !stT.Before(*opts.To) {
			continue
		}
		entryRoot := ""
		if b.ProjectRoot != "" {
			entryRoot = canonicalDir(b.ProjectRoot)
		}
		isCurrent := (currentSlug != "" && b.ProjectSlug == currentSlug) ||
			(currentRoot != "" && entryRoot != "" && entryRoot == currentRoot)
		if isCurrent {
			blocks = append(blocks, BusyBlock{
				StartAt:          b.StartAt,
				EndAt:            b.EndAt,
				Status:           b.Status,
				IsCurrentProject: true,
				MeetingID:        b.ID,
				Title:            b.Title,
				NotePath:         b.MinutesRef,
			})
			continue
		}
		block := BusyBlock{
			StartAt:          b.StartAt,
			EndAt:            b.EndAt,
			Status:           "busy",
			IsCurrentProject: false,
		}
		if opts.IncludeProjectNames && opts.VerifiedLocalSingleUser {
			name := b.ProjectName
			if name == "" && opts.ProjectNames != nil && entryRoot != "" {
				name = opts.ProjectNames[entryRoot]
			}
			if name == "" && b.ProjectSlug != "" {
				name = b.ProjectSlug
			}
			if name != "" {
				block.ProjectName = name
			}
		}
		blocks = append(blocks, block)
	}
	sort.Slice(blocks, func(i, j int) bool {
		if blocks[i].StartAt != blocks[j].StartAt {
			return blocks[i].StartAt < blocks[j].StartAt
		}
		if blocks[i].EndAt != blocks[j].EndAt {
			return blocks[i].EndAt < blocks[j].EndAt
		}
		if blocks[i].IsCurrentProject != blocks[j].IsCurrentProject {
			return blocks[i].IsCurrentProject
		}
		return blocks[i].MeetingID < blocks[j].MeetingID
	})
	return blocks
}
