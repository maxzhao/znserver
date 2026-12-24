package schedule

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ErrInvalidAvailability indicates a schema violation in availability.yaml or PUT payload.
var ErrInvalidAvailability = errors.New("invalid availability config")

// ConflictError represents a baseVersion SHA-256 mismatch (HTTP 409).
type ConflictError struct {
	Version string
}

func (e *ConflictError) Error() string {
	return "VERSION_CONFLICT"
}

// TimeRange represents one HH:MM..HH:MM interval (start < end).
type TimeRange struct {
	Start string `json:"start" yaml:"start"`
	End   string `json:"end" yaml:"end"`
}

// MarshalYAML double-quotes HH:MM values so YAML 1.1 loaders (PyYAML) never
// interpret unquoted 09:30 as a sexagesimal integer.
func (r TimeRange) MarshalYAML() (any, error) {
	return &yaml.Node{
		Kind: yaml.MappingNode,
		Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "start"},
			{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: r.Start},
			{Kind: yaml.ScalarNode, Value: "end"},
			{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: r.End},
		},
	}, nil
}

// FocusBlock represents recurring unavailable focus hours.
type FocusBlock struct {
	Days  []string `json:"days" yaml:"days"`
	Start string   `json:"start" yaml:"start"`
	End   string   `json:"end" yaml:"end"`
	Label string   `json:"label,omitempty" yaml:"label,omitempty"`
}

// MarshalYAML double-quotes start/end HH:MM values for PyYAML 1.1 compatibility.
func (f FocusBlock) MarshalYAML() (any, error) {
	var daysNode yaml.Node
	if err := daysNode.Encode(f.Days); err != nil {
		return nil, err
	}
	content := []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "days"},
		&daysNode,
		{Kind: yaml.ScalarNode, Value: "start"},
		{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: f.Start},
		{Kind: yaml.ScalarNode, Value: "end"},
		{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: f.End},
	}
	if f.Label != "" {
		content = append(content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: "label"},
			&yaml.Node{Kind: yaml.ScalarNode, Value: f.Label},
		)
	}
	return &yaml.Node{Kind: yaml.MappingNode, Content: content}, nil
}

// DateOverride represents a YYYY-MM-DD exception to weekly_hours.
type DateOverride struct {
	Unavailable *bool       `json:"unavailable,omitempty" yaml:"unavailable,omitempty"`
	Ranges      []TimeRange `json:"ranges,omitempty" yaml:"ranges,omitempty"`
	Reason      string      `json:"reason,omitempty" yaml:"reason,omitempty"`
}

// AvailabilityConfig mirrors abilities/schedule-admin/scripts/lib/availability.py schema version 1.
type AvailabilityConfig struct {
	Version             int                     `json:"version" yaml:"version"`
	Timezone            string                  `json:"timezone" yaml:"timezone"`
	WeeklyHours         map[string][]TimeRange  `json:"weekly_hours" yaml:"weekly_hours"`
	FocusBlocks         []FocusBlock            `json:"focus_blocks" yaml:"focus_blocks"`
	DateOverrides       map[string]DateOverride `json:"date_overrides" yaml:"date_overrides"`
	BufferMinutes       int                     `json:"buffer_minutes" yaml:"buffer_minutes"`
	ReminderLeadMinutes []int                   `json:"reminder_lead_minutes" yaml:"reminder_lead_minutes"`
}

var (
	weekdaysOrder = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
	weekdaySet    = map[string]bool{
		"mon": true, "tue": true, "wed": true, "thu": true,
		"fri": true, "sat": true, "sun": true,
	}
	hhmmRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)
)

const (
	DefaultBufferMinutes = 10
)

func defaultTimezoneName() string {
	if tz := strings.TrimSpace(os.Getenv("TZ")); tz != "" && tz != "Local" {
		if _, err := time.LoadLocation(tz); err == nil {
			return tz
		}
	}
	if raw, err := os.ReadFile("/etc/timezone"); err == nil {
		if tz := strings.TrimSpace(string(raw)); tz != "" && tz != "Local" {
			if _, err := time.LoadLocation(tz); err == nil {
				return tz
			}
		}
	}
	if target, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		const marker = "zoneinfo/"
		if idx := strings.Index(target, marker); idx >= 0 {
			tz := strings.TrimSpace(target[idx+len(marker):])
			if tz != "" && tz != "Local" {
				if _, err := time.LoadLocation(tz); err == nil {
					return tz
				}
			}
		}
	}
	return "UTC"
}

// DefaultAvailability returns the deterministic fallback availability config
// used when <data_dir>/schedule/availability.yaml does not exist yet.
func DefaultAvailability() AvailabilityConfig {
	weekly := make(map[string][]TimeRange, 5)
	for _, day := range []string{"mon", "tue", "wed", "thu", "fri"} {
		weekly[day] = []TimeRange{
			{Start: "09:30", End: "12:00"},
			{Start: "14:00", End: "18:30"},
		}
	}
	return AvailabilityConfig{
		Version:             1,
		Timezone:            defaultTimezoneName(),
		WeeklyHours:         weekly,
		FocusBlocks:         []FocusBlock{},
		DateOverrides:       map[string]DateOverride{},
		BufferMinutes:       DefaultBufferMinutes,
		ReminderLeadMinutes: []int{15, 5},
	}
}

// SHA256Hex computes lowercase SHA-256 hex digest of raw bytes.
func SHA256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func parseHHMM(raw any, label string) (int, string, error) {
	s, ok := raw.(string)
	if !ok {
		return 0, "", fmt.Errorf("%w: %s must be an HH:MM string", ErrInvalidAvailability, label)
	}
	text := strings.TrimSpace(s)
	if text == "24:00" {
		return 24 * 60, "24:00", nil
	}
	m := hhmmRe.FindStringSubmatch(text)
	if m == nil {
		return 0, "", fmt.Errorf("%w: %s must match HH:MM (00:00..23:59 or 24:00): %q", ErrInvalidAvailability, label, s)
	}
	h, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	return h*60 + min, text, nil
}

func validateTimeRangeMap(raw any, label string) (TimeRange, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return TimeRange{}, fmt.Errorf("%w: %s must be an object with start and end", ErrInvalidAvailability, label)
	}
	for k := range m {
		if k != "start" && k != "end" {
			return TimeRange{}, fmt.Errorf("%w: %s has unknown key %q", ErrInvalidAvailability, label, k)
		}
	}
	sm, sTxt, err := parseHHMM(m["start"], label+".start")
	if err != nil {
		return TimeRange{}, err
	}
	em, eTxt, err := parseHHMM(m["end"], label+".end")
	if err != nil {
		return TimeRange{}, err
	}
	if sm >= em {
		return TimeRange{}, fmt.Errorf("%w: %s: start (%s) must be < end (%s)", ErrInvalidAvailability, label, sTxt, eTxt)
	}
	return TimeRange{Start: sTxt, End: eTxt}, nil
}

func extractStrictInt(raw any, label string) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case json.Number:
		s := v.String()
		if strings.ContainsAny(s, ".eE") {
			return 0, fmt.Errorf("%w: %s must be an integer", ErrInvalidAvailability, label)
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("%w: %s must be an integer", ErrInvalidAvailability, label)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("%w: %s must be an integer", ErrInvalidAvailability, label)
	}
}

// ValidateAvailabilityMap validates a decoded JSON/YAML map against availability.yaml v1 schema.
func ValidateAvailabilityMap(raw map[string]any) (AvailabilityConfig, error) {
	if raw == nil {
		return AvailabilityConfig{}, fmt.Errorf("%w: availability must be an object", ErrInvalidAvailability)
	}
	allowedTop := map[string]bool{
		"version":               true,
		"timezone":              true,
		"weekly_hours":          true,
		"focus_blocks":          true,
		"date_overrides":        true,
		"buffer_minutes":        true,
		"reminder_lead_minutes": true,
	}
	for k := range raw {
		if !allowedTop[k] {
			return AvailabilityConfig{}, fmt.Errorf("%w: unknown field %q", ErrInvalidAvailability, k)
		}
	}

	ver, err := extractStrictInt(raw["version"], "version")
	if err != nil || ver != 1 {
		return AvailabilityConfig{}, fmt.Errorf("%w: requires integer version: 1", ErrInvalidAvailability)
	}

	tzRaw, ok := raw["timezone"].(string)
	tz := strings.TrimSpace(tzRaw)
	if !ok || tz == "" || tz == "Local" {
		return AvailabilityConfig{}, fmt.Errorf("%w: requires non-blank IANA timezone", ErrInvalidAvailability)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return AvailabilityConfig{}, fmt.Errorf("%w: invalid IANA timezone %q", ErrInvalidAvailability, tz)
	}

	weeklyRaw, ok := raw["weekly_hours"].(map[string]any)
	if !ok || weeklyRaw == nil {
		return AvailabilityConfig{}, fmt.Errorf("%w: requires weekly_hours mapping", ErrInvalidAvailability)
	}
	weeklyHours := make(map[string][]TimeRange, len(weeklyRaw))
	for day, v := range weeklyRaw {
		if !weekdaySet[day] {
			return AvailabilityConfig{}, fmt.Errorf("%w: weekly_hours has invalid weekday key %q (expected mon..sun)", ErrInvalidAvailability, day)
		}
		arr, ok := v.([]any)
		if !ok {
			return AvailabilityConfig{}, fmt.Errorf("%w: weekly_hours.%s must be a list of {start, end}", ErrInvalidAvailability, day)
		}
		ranges := make([]TimeRange, 0, len(arr))
		for idx, item := range arr {
			rng, err := validateTimeRangeMap(item, fmt.Sprintf("weekly_hours.%s[%d]", day, idx))
			if err != nil {
				return AvailabilityConfig{}, err
			}
			ranges = append(ranges, rng)
		}
		weeklyHours[day] = ranges
	}

	focusBlocks := []FocusBlock{}
	if fRaw, exists := raw["focus_blocks"]; exists && fRaw != nil {
		arr, ok := fRaw.([]any)
		if !ok {
			return AvailabilityConfig{}, fmt.Errorf("%w: focus_blocks must be a list", ErrInvalidAvailability)
		}
		for idx, item := range arr {
			bm, ok := item.(map[string]any)
			if !ok {
				return AvailabilityConfig{}, fmt.Errorf("%w: focus_blocks[%d] must be a mapping", ErrInvalidAvailability, idx)
			}
			for k := range bm {
				if k != "days" && k != "start" && k != "end" && k != "label" {
					return AvailabilityConfig{}, fmt.Errorf("%w: focus_blocks[%d] has unknown field %q", ErrInvalidAvailability, idx, k)
				}
			}
			daysRaw, ok := bm["days"].([]any)
			if !ok || len(daysRaw) == 0 {
				return AvailabilityConfig{}, fmt.Errorf("%w: focus_blocks[%d].days must be a non-empty weekday list", ErrInvalidAvailability, idx)
			}
			seenDays := map[string]bool{}
			cleanDays := make([]string, 0, len(daysRaw))
			for _, dItem := range daysRaw {
				d, ok := dItem.(string)
				if !ok || !weekdaySet[d] {
					return AvailabilityConfig{}, fmt.Errorf("%w: focus_blocks[%d].days has invalid weekday %v", ErrInvalidAvailability, idx, dItem)
				}
				if !seenDays[d] {
					seenDays[d] = true
					cleanDays = append(cleanDays, d)
				}
			}
			rng, err := validateTimeRangeMap(map[string]any{"start": bm["start"], "end": bm["end"]}, fmt.Sprintf("focus_blocks[%d]", idx))
			if err != nil {
				return AvailabilityConfig{}, err
			}
			fb := FocusBlock{Days: cleanDays, Start: rng.Start, End: rng.End}
			if labelRaw, hasLabel := bm["label"]; hasLabel && labelRaw != nil {
				ls, ok := labelRaw.(string)
				if !ok || strings.TrimSpace(ls) == "" {
					return AvailabilityConfig{}, fmt.Errorf("%w: focus_blocks[%d].label must be a non-blank string", ErrInvalidAvailability, idx)
				}
				fb.Label = strings.TrimSpace(ls)
			}
			focusBlocks = append(focusBlocks, fb)
		}
	}

	dateOverrides := map[string]DateOverride{}
	if oRaw, exists := raw["date_overrides"]; exists && oRaw != nil {
		om, ok := oRaw.(map[string]any)
		if !ok {
			return AvailabilityConfig{}, fmt.Errorf("%w: date_overrides must be a mapping keyed by YYYY-MM-DD", ErrInvalidAvailability)
		}
		for dateKey, specRaw := range om {
			if _, err := ValidateISODate(dateKey, "date_overrides key"); err != nil {
				return AvailabilityConfig{}, fmt.Errorf("%w: %v", ErrInvalidAvailability, err)
			}
			spec, ok := specRaw.(map[string]any)
			if !ok {
				return AvailabilityConfig{}, fmt.Errorf("%w: date_overrides.%s must be a mapping", ErrInvalidAvailability, dateKey)
			}
			for k := range spec {
				if k != "unavailable" && k != "ranges" && k != "reason" {
					return AvailabilityConfig{}, fmt.Errorf("%w: date_overrides.%s has unknown field %q", ErrInvalidAvailability, dateKey, k)
				}
			}
			var outSpec DateOverride
			if unavailRaw, has := spec["unavailable"]; has && unavailRaw != nil {
				b, ok := unavailRaw.(bool)
				if !ok {
					return AvailabilityConfig{}, fmt.Errorf("%w: date_overrides.%s.unavailable must be boolean", ErrInvalidAvailability, dateKey)
				}
				outSpec.Unavailable = &b
			}
			if rangesRaw, has := spec["ranges"]; has && rangesRaw != nil {
				arr, ok := rangesRaw.([]any)
				if !ok {
					return AvailabilityConfig{}, fmt.Errorf("%w: date_overrides.%s.ranges must be a list", ErrInvalidAvailability, dateKey)
				}
				ranges := make([]TimeRange, 0, len(arr))
				for i, item := range arr {
					rng, err := validateTimeRangeMap(item, fmt.Sprintf("date_overrides.%s.ranges[%d]", dateKey, i))
					if err != nil {
						return AvailabilityConfig{}, err
					}
					ranges = append(ranges, rng)
				}
				outSpec.Ranges = ranges
			}
			if reasonRaw, has := spec["reason"]; has && reasonRaw != nil {
				rs, ok := reasonRaw.(string)
				if !ok {
					return AvailabilityConfig{}, fmt.Errorf("%w: date_overrides.%s.reason must be a string", ErrInvalidAvailability, dateKey)
				}
				outSpec.Reason = strings.TrimSpace(rs)
			}
			dateOverrides[dateKey] = outSpec
		}
	}

	bufferMinutes := DefaultBufferMinutes
	if bRaw, exists := raw["buffer_minutes"]; exists {
		bm, err := extractStrictInt(bRaw, "buffer_minutes")
		if err != nil || bm < 0 || bm > 120 {
			return AvailabilityConfig{}, fmt.Errorf("%w: buffer_minutes must be an integer between 0 and 120", ErrInvalidAvailability)
		}
		bufferMinutes = bm
	}

	leads := []int{15, 5}
	if lRaw, exists := raw["reminder_lead_minutes"]; exists {
		arr, ok := lRaw.([]any)
		if !ok {
			return AvailabilityConfig{}, fmt.Errorf("%w: reminder_lead_minutes must be a list of unique positive integers", ErrInvalidAvailability)
		}
		leads = make([]int, 0, len(arr))
		seenLeads := map[int]bool{}
		for _, item := range arr {
			n, err := extractStrictInt(item, "reminder_lead_minutes[]")
			if err != nil || n <= 0 {
				return AvailabilityConfig{}, fmt.Errorf("%w: reminder_lead_minutes entries must be positive integers", ErrInvalidAvailability)
			}
			if seenLeads[n] {
				return AvailabilityConfig{}, fmt.Errorf("%w: reminder_lead_minutes contains duplicate value %d", ErrInvalidAvailability, n)
			}
			seenLeads[n] = true
			leads = append(leads, n)
		}
	}

	return AvailabilityConfig{
		Version:             1,
		Timezone:            tz,
		WeeklyHours:         weeklyHours,
		FocusBlocks:         focusBlocks,
		DateOverrides:       dateOverrides,
		BufferMinutes:       bufferMinutes,
		ReminderLeadMinutes: leads,
	}, nil
}

// DecodeAndValidateAvailabilityJSON decodes raw JSON with UseNumber() so floats/unknown fields
// are strictly validated against availability.yaml v1 rules.
func DecodeAndValidateAvailabilityJSON(raw []byte) (AvailabilityConfig, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return AvailabilityConfig{}, fmt.Errorf("%w: invalid JSON: %v", ErrInvalidAvailability, err)
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return AvailabilityConfig{}, fmt.Errorf("%w: trailing JSON data", ErrInvalidAvailability)
	}
	return ValidateAvailabilityMap(m)
}

// AvailabilityPath returns <dataDir>/schedule/availability.yaml.
func AvailabilityPath(dataDir string) string {
	return filepath.Join(dataDir, "schedule", "availability.yaml")
}

// LoadAvailabilityFromDir reads and validates <scheduleDir>/availability.yaml.
// When the file does not exist, it returns DefaultAvailability(), version="", exists=false, nil.
func LoadAvailabilityFromDir(scheduleDir string) (AvailabilityConfig, string, bool, error) {
	if info, err := os.Lstat(scheduleDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return AvailabilityConfig{}, "", false, fmt.Errorf("%w: schedule dir must be a real directory: %s", ErrInvalidAvailability, scheduleDir)
		}
	} else if !os.IsNotExist(err) {
		return AvailabilityConfig{}, "", false, fmt.Errorf("%w: %v", ErrInvalidAvailability, err)
	}
	path := filepath.Join(scheduleDir, "availability.yaml")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultAvailability(), "", false, nil
	}
	if err != nil {
		return AvailabilityConfig{}, "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return AvailabilityConfig{}, "", false, fmt.Errorf("%w: availability.yaml must not be a symlink", ErrInvalidAvailability)
	}
	if !info.Mode().IsRegular() {
		return AvailabilityConfig{}, "", false, fmt.Errorf("%w: availability.yaml must be a regular file", ErrInvalidAvailability)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return AvailabilityConfig{}, "", false, err
	}
	var rawAny any
	if err := yaml.Unmarshal(raw, &rawAny); err != nil {
		return AvailabilityConfig{}, "", false, fmt.Errorf("%w: YAML decode failed: %v", ErrInvalidAvailability, err)
	}
	m, ok := normalizeYAMLValue(rawAny).(map[string]any)
	if !ok {
		return AvailabilityConfig{}, "", false, fmt.Errorf("%w: availability.yaml must decode to a mapping", ErrInvalidAvailability)
	}
	cfg, err := ValidateAvailabilityMap(m)
	if err != nil {
		return AvailabilityConfig{}, "", false, err
	}
	return cfg, SHA256Hex(raw), true, nil
}

// LoadAvailability reads and validates <dataDir>/schedule/availability.yaml.
func LoadAvailability(dataDir string) (AvailabilityConfig, string, bool, error) {
	if _, err := ScheduleDir(dataDir, false); err != nil {
		return AvailabilityConfig{}, "", false, fmt.Errorf("%w: %v", ErrInvalidAvailability, err)
	}
	return LoadAvailabilityFromDir(filepath.Join(dataDir, "schedule"))
}

// marshalAvailabilityYAML serializes AvailabilityConfig with deterministic weekday and date ordering.
func marshalAvailabilityYAML(cfg AvailabilityConfig) ([]byte, error) {
	root := &yaml.Node{Kind: yaml.MappingNode}
	addKV := func(parent *yaml.Node, k string, v *yaml.Node) {
		parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: k}, v)
	}
	encodeVal := func(val any) (*yaml.Node, error) {
		var n yaml.Node
		if err := n.Encode(val); err != nil {
			return nil, err
		}
		return &n, nil
	}

	vNode, _ := encodeVal(cfg.Version)
	addKV(root, "version", vNode)
	tzNode, _ := encodeVal(cfg.Timezone)
	addKV(root, "timezone", tzNode)

	whNode := &yaml.Node{Kind: yaml.MappingNode}
	for _, day := range weekdaysOrder {
		if ranges, ok := cfg.WeeklyHours[day]; ok {
			rn, err := encodeVal(ranges)
			if err != nil {
				return nil, err
			}
			addKV(whNode, day, rn)
		}
	}
	addKV(root, "weekly_hours", whNode)

	fbNode, err := encodeVal(cfg.FocusBlocks)
	if err != nil {
		return nil, err
	}
	addKV(root, "focus_blocks", fbNode)

	doNode := &yaml.Node{Kind: yaml.MappingNode}
	dates := make([]string, 0, len(cfg.DateOverrides))
	for k := range cfg.DateOverrides {
		dates = append(dates, k)
	}
	sort.Strings(dates)
	for _, d := range dates {
		dn, err := encodeVal(cfg.DateOverrides[d])
		if err != nil {
			return nil, err
		}
		// Double-quote YYYY-MM-DD keys so PyYAML and yaml.v3 always decode them as strings, not dates.
		doNode.Content = append(doNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: d}, dn)
	}
	addKV(root, "date_overrides", doNode)

	bufNode, _ := encodeVal(cfg.BufferMinutes)
	addKV(root, "buffer_minutes", bufNode)
	leadsNode, err := encodeVal(cfg.ReminderLeadMinutes)
	if err != nil {
		return nil, err
	}
	addKV(root, "reminder_lead_minutes", leadsNode)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// normalizeYAMLValue recursively converts yaml.v3 decoded map[any]any into
// map[string]any, preserving YYYY-MM-DD keys that yaml.v3 parsed as time.Time.
func normalizeYAMLValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLValue(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			var ks string
			switch kt := k.(type) {
			case string:
				ks = kt
			case time.Time:
				ks = kt.Format("2006-01-02")
			default:
				ks = fmt.Sprint(kt)
			}
			out[ks] = normalizeYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeYAMLValue(item)
		}
		return out
	default:
		return v
	}
}

// SaveAvailabilityToDir validates, checks baseVersion against on-disk SHA-256
// under the supplied lock function, and atomically writes 0600 availability.yaml.
func SaveAvailabilityToDir(scheduleDir string, baseVersion string, rawJSON []byte, withLock func(func() error) error) (AvailabilityConfig, string, error) {
	cfg, err := DecodeAndValidateAvailabilityJSON(rawJSON)
	if err != nil {
		return AvailabilityConfig{}, "", err
	}
	var newVersion string
	err = withLock(func() error {
		if err := os.MkdirAll(scheduleDir, 0o700); err != nil {
			return err
		}
		if info, lerr := os.Lstat(scheduleDir); lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("%w: schedule dir must be a real directory: %s", ErrInvalidAvailability, scheduleDir)
		}
		_ = os.Chmod(scheduleDir, 0o700)
		path := filepath.Join(scheduleDir, "availability.yaml")
		currentVersion := ""
		if info, statErr := os.Lstat(path); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: availability.yaml must not be a symlink", ErrInvalidAvailability)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%w: availability.yaml must be a regular file", ErrInvalidAvailability)
			}
			existingBytes, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			currentVersion = SHA256Hex(existingBytes)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}

		if baseVersion != currentVersion {
			return &ConflictError{Version: currentVersion}
		}

		payload, err := marshalAvailabilityYAML(cfg)
		if err != nil {
			return err
		}
		if err := atomicWritePrivateFile(path, payload); err != nil {
			return err
		}
		newVersion = SHA256Hex(payload)
		return nil
	})
	if err != nil {
		return AvailabilityConfig{}, "", err
	}
	return cfg, newVersion, nil
}

// SaveAvailability validates, checks baseVersion against on-disk SHA-256 under
// global-bookings.lock, and atomically writes 0600 availability.yaml inside 0700 <dataDir>/schedule/.
func SaveAvailability(dataDir string, baseVersion string, rawJSON []byte) (AvailabilityConfig, string, error) {
	return SaveAvailabilityToDir(
		filepath.Join(dataDir, "schedule"),
		baseVersion,
		rawJSON,
		func(fn func() error) error { return WithScheduleLock(dataDir, fn) },
	)
}

func atomicWritePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("target directory must not be a symlink or non-directory: %s", dir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(dir); err != nil {
		return err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("target directory must be a real directory: %s", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("target file must not be a symlink: %s", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("target file must be a regular file: %s", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := func() {
		_ = os.Remove(tmpName)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	_ = os.Chmod(path, 0o600)
	return nil
}
