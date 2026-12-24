package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ZenNotes/znserver/internal/vault"
)

var (
	activeBookingStatuses = map[string]bool{
		"scheduled":   true,
		"in_progress": true,
	}
	ignoredMeetingFilenames = map[string]bool{
		"index.md":  true,
		"log.md":    true,
		"README.md": true,
	}
)

// BookingEntry mirrors abilities/schedule-admin/scripts/lib/bookings.py cache entries.
type BookingEntry struct {
	ProjectRoot  string   `json:"project_root"`
	ProjectName  string   `json:"project_name"`
	MeetingID    string   `json:"meeting_id"`
	RelPath      string   `json:"rel_path"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	StartAt      string   `json:"start_at"`
	EndAt        string   `json:"end_at"`
	MeetingType  string   `json:"meeting_type"`
	ManagerRole  string   `json:"manager_role"`
	Participants []string `json:"participants"`
	RelatedTasks []string `json:"related_tasks"`
	ChatSaveID   string   `json:"chat_save_id"`
	Verdict      any      `json:"verdict"`
	MtimeNS      int64    `json:"mtime_ns"`
	Size         int64    `json:"size"`
}

// GlobalBookingsCache matches <data_dir>/schedule/global-bookings.json.
type GlobalBookingsCache struct {
	Version       int                     `json:"version"`
	UpdatedAt     string                  `json:"updated_at"`
	Projects      []string                `json:"projects"`
	Entries       map[string]BookingEntry `json:"entries"`
	Bookings      []BookingEntry          `json:"bookings"`
	SentReminders map[string]string       `json:"sent_reminders"`
}

// BusyBlock is the privacy-filtered DTO returned by GET /api/maxa/schedule/availability.
// Cross-project entries MUST omit title, meeting_id, note_path, participants,
// related_tasks, and project_root, emitting only start_at, end_at, status="busy",
// is_current_project=false (plus optional project_name ONLY in verified local single-user mode).
type BusyBlock struct {
	StartAt          string `json:"start_at"`
	EndAt            string `json:"end_at"`
	Status           string `json:"status"`
	IsCurrentProject bool   `json:"is_current_project"`
	ProjectName      string `json:"project_name,omitempty"`
	MeetingID        string `json:"meeting_id,omitempty"`
	Title            string `json:"title,omitempty"`
	NotePath         string `json:"note_path,omitempty"`
}

// ReconcileOptions configures candidate project discovery during self-healing.
type ReconcileOptions struct {
	ProjectsFile      string
	ExtraProjectRoots []string
	ProjectNames      map[string]string // canonical project_root -> human display name
}

// BusyBlocksOptions controls window filtering and cross-project privacy masking.
type BusyBlocksOptions struct {
	CurrentProjectRoot      string
	From                    *time.Time
	To                      *time.Time
	IncludeProjectNames     bool
	VerifiedLocalSingleUser bool
	ProjectNames            map[string]string
	// ExtraCurrentProjectEntries holds active meetings from a standalone non-".maxa"
	// Vault when the server serves an isolated directory without a ".maxa" parent.
	ExtraCurrentProjectEntries []BookingEntry
}

func bookingsPath(dataDir string) string {
	return filepath.Join(dataDir, "schedule", "global-bookings.json")
}

func receiptsPath(dataDir string) string {
	return filepath.Join(dataDir, "schedule", "reminder-receipts.json")
}

func knownProjectsPath(dataDir string) string {
	return filepath.Join(dataDir, "known-projects.json")
}

func canonicalDir(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		abs = filepath.Clean(trimmed)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func readRegularFileStrict(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("file must not be a symlink: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file must be a regular file: %s", path)
	}
	return os.ReadFile(path)
}

func readJSONMap(path string) map[string]any {
	raw, err := readRegularFileStrict(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func extractProjectsFromZennotesFile(path string) ([]string, map[string]string) {
	names := map[string]string{}
	data := readJSONMap(path)
	if data == nil {
		return nil, names
	}
	var items []any
	if raw, ok := data["projects"]; ok {
		switch v := raw.(type) {
		case []any:
			items = v
		case map[string]any:
			for _, entry := range v {
				items = append(items, entry)
			}
		}
	} else if raw, ok := data["vaults"]; ok {
		switch v := raw.(type) {
		case []any:
			items = v
		case map[string]any:
			for _, entry := range v {
				items = append(items, entry)
			}
		}
	}
	roots := make([]string, 0, len(items))
	for _, rawItem := range items {
		m, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		var cand string
		for _, k := range []string{"project_root", "root", "vault_path", "vaultPath"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				cand = strings.TrimSpace(s)
				break
			}
		}
		if cand == "" {
			continue
		}
		p := canonicalDir(cand)
		if filepath.Base(p) == ".maxa" {
			p = filepath.Dir(p)
		}
		roots = append(roots, p)
		if name, ok := m["name"].(string); ok && strings.TrimSpace(name) != "" {
			names[p] = sanitizeDisplayName(name, p)
		}
	}
	return roots, names
}

func sanitizeDisplayName(name, projectRoot string) string {
	cleaned := strings.TrimSpace(name)
	if cleaned == "" || strings.ContainsAny(cleaned, "/\\\r\n\x00") {
		return filepath.Base(projectRoot)
	}
	return cleaned
}

func loadReceiptsLocked(dataDir string, existing *GlobalBookingsCache) (map[string]string, error) {
	merged := map[string]string{}
	if existing != nil {
		for k, v := range existing.SentReminders {
			if k != "" && v != "" {
				merged[k] = v
			}
		}
	}
	rp := receiptsPath(dataDir)
	raw, err := readRegularFileStrict(rp)
	if errors.Is(err, os.ErrNotExist) {
		return merged, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reminder-receipts.json invalid: %w", err)
	}
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		return merged, nil
	}
	if stored != nil {
		if inner, ok := stored["sent_reminders"].(map[string]any); ok {
			for k, v := range inner {
				if s, ok := v.(string); ok && k != "" && s != "" {
					merged[k] = s
				}
			}
		} else {
			for k, v := range stored {
				if s, ok := v.(string); ok && k != "" && s != "" {
					merged[k] = s
				}
			}
		}
	}
	return merged, nil
}

func readExistingCache(dataDir string) (*GlobalBookingsCache, error) {
	bp := bookingsPath(dataDir)
	raw, err := readRegularFileStrict(bp)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("global-bookings.json invalid: %w", err)
	}
	var c GlobalBookingsCache
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, nil
	}
	if c.Entries == nil {
		c.Entries = map[string]BookingEntry{}
	}
	if c.SentReminders == nil {
		c.SentReminders = map[string]string{}
	}
	return &c, nil
}

func readVaultExcludedPaths(vaultDir string) []string {
	raw, err := os.ReadFile(filepath.Join(vaultDir, ".zennotes", "vault.json"))
	if err != nil {
		return nil
	}
	var settings struct {
		ExcludedPaths []string `json:"excludedPaths"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil
	}
	return settings.ExcludedPaths
}

func discoverCandidateProjects(dataDir string, opts ReconcileOptions, existing *GlobalBookingsCache) ([]string, map[string]string) {
	candidates := []string{}
	names := map[string]string{}

	if known := readJSONMap(knownProjectsPath(dataDir)); known != nil {
		if projects, ok := known["projects"].(map[string]any); ok {
			for key, rawEntry := range projects {
				cand := key
				if m, ok := rawEntry.(map[string]any); ok {
					if r, ok := m["root"].(string); ok && strings.TrimSpace(r) != "" {
						cand = r
					}
				}
				if strings.TrimSpace(cand) != "" {
					candidates = append(candidates, canonicalDir(cand))
				}
			}
		}
	}

	if existing != nil {
		for _, p := range existing.Projects {
			if strings.TrimSpace(p) != "" {
				candidates = append(candidates, canonicalDir(p))
			}
		}
	}

	for _, r := range opts.ExtraProjectRoots {
		if strings.TrimSpace(r) != "" {
			candidates = append(candidates, canonicalDir(r))
		}
	}

	projectsFile := strings.TrimSpace(opts.ProjectsFile)
	if projectsFile == "" {
		projectsFile = strings.TrimSpace(os.Getenv("ZENNOTES_PROJECTS_FILE"))
	}
	if projectsFile != "" {
		pfRoots, pfNames := extractProjectsFromZennotesFile(projectsFile)
		candidates = append(candidates, pfRoots...)
		for k, v := range pfNames {
			names[k] = v
		}
	}
	for k, v := range opts.ProjectNames {
		if ck := canonicalDir(k); ck != "" {
			names[ck] = sanitizeDisplayName(v, ck)
		}
	}

	seen := map[string]bool{}
	valid := make([]string, 0, len(candidates))
	for _, p := range candidates {
		if p == "" || seen[p] {
			continue
		}
		rootInfo, rErr := os.Stat(p)
		maxaInfo, mErr := os.Lstat(filepath.Join(p, ".maxa"))
		if rErr != nil || !rootInfo.IsDir() || mErr != nil || maxaInfo.Mode()&os.ModeSymlink != 0 || !maxaInfo.IsDir() {
			continue
		}
		seen[p] = true
		valid = append(valid, p)
	}
	sort.Strings(valid)
	return valid, names
}

// ReconcileLocked self-heals global-bookings.json from disk. Caller MUST hold WithScheduleLock.
func ReconcileLocked(dataDir string, opts ReconcileOptions) (*GlobalBookingsCache, map[string]string, error) {
	if _, err := ScheduleDir(dataDir, true); err != nil {
		return nil, nil, err
	}
	existing, err := readExistingCache(dataDir)
	if err != nil {
		return nil, nil, err
	}
	oldEntries := map[string]BookingEntry{}
	if existing != nil && existing.Entries != nil {
		oldEntries = existing.Entries
	}
	sentReminders, err := loadReceiptsLocked(dataDir, existing)
	if err != nil {
		return nil, nil, err
	}

	projectRoots, projectNames := discoverCandidateProjects(dataDir, opts, existing)
	newEntries := make(map[string]BookingEntry)
	activeBookings := make([]BookingEntry, 0)

	for _, root := range projectRoots {
		vaultDir := filepath.Join(root, ".maxa")
		if vInfo, err := os.Lstat(vaultDir); err != nil || vInfo.Mode()&os.ModeSymlink != 0 || !vInfo.IsDir() {
			continue
		}
		meetingsDir := filepath.Join(vaultDir, "meetings")
		if mInfo, err := os.Lstat(meetingsDir); err != nil || mInfo.Mode()&os.ModeSymlink != 0 || !mInfo.IsDir() {
			continue
		}
		dirEntries, err := os.ReadDir(meetingsDir)
		if err != nil {
			continue
		}
		excludedPaths := readVaultExcludedPaths(vaultDir)
		displayName := projectNames[root]
		if alias := vault.ReadProjectBrand(vaultDir).Alias; alias != "" {
			displayName = sanitizeDisplayName(alias, root)
			projectNames[root] = displayName
		}
		if displayName == "" {
			displayName = filepath.Base(root)
		}

		for _, de := range dirEntries {
			name := de.Name()
			if de.IsDir() || de.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(name, ".md") || ignoredMeetingFilenames[name] {
				continue
			}
			if len(excludedPaths) > 0 && vault.ExcludedPath("meetings/"+name, excludedPaths) {
				continue
			}
			fullPath := filepath.Join(meetingsDir, name)
			st, err := os.Lstat(fullPath)
			if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
				continue
			}
			meetingID := strings.TrimSuffix(name, ".md")
			relPath := ".maxa/meetings/" + name
			entryKey := root + "|" + meetingID

			var entry BookingEntry
			prev, hasPrev := oldEntries[entryKey]
			recentlyModified := time.Since(st.ModTime()) < 2*time.Second
			if hasPrev && !recentlyModified && prev.MtimeNS == st.ModTime().UnixNano() && prev.Size == st.Size() && prev.RelPath == relPath {
				entry = prev
				entry.ProjectName = displayName
				if entry.Participants == nil {
					entry.Participants = []string{}
				}
				if entry.RelatedTasks == nil {
					entry.RelatedTasks = []string{}
				}
			} else {
				raw, err := os.ReadFile(fullPath)
				if err != nil {
					continue
				}
				note, err := ParseMeetingNote(raw, meetingID, "meetings/"+name)
				if err != nil || note == nil {
					continue
				}
				var verdict any
				if note.Verdict != "" {
					verdict = note.Verdict
				}
				entry = BookingEntry{
					ProjectRoot:  root,
					ProjectName:  displayName,
					MeetingID:    meetingID,
					RelPath:      relPath,
					Title:        note.Title,
					Status:       note.Status,
					StartAt:      note.StartAt,
					EndAt:        note.EndAt,
					MeetingType:  note.MeetingType,
					ManagerRole:  note.ManagerRole,
					Participants: note.Participants,
					RelatedTasks: note.RelatedTasks,
					ChatSaveID:   note.ChatSaveID,
					Verdict:      verdict,
					MtimeNS:      st.ModTime().UnixNano(),
					Size:         st.Size(),
				}
			}
			newEntries[entryKey] = entry
			if activeBookingStatuses[entry.Status] {
				activeBookings = append(activeBookings, entry)
			}
		}
	}

	sort.Slice(activeBookings, func(i, j int) bool {
		if activeBookings[i].StartAt != activeBookings[j].StartAt {
			return activeBookings[i].StartAt < activeBookings[j].StartAt
		}
		if activeBookings[i].ProjectRoot != activeBookings[j].ProjectRoot {
			return activeBookings[i].ProjectRoot < activeBookings[j].ProjectRoot
		}
		return activeBookings[i].MeetingID < activeBookings[j].MeetingID
	})

	cache := &GlobalBookingsCache{
		Version:       1,
		UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
		Projects:      projectRoots,
		Entries:       newEntries,
		Bookings:      activeBookings,
		SentReminders: sentReminders,
	}

	rawCache, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	rawCache = append(rawCache, '\n')
	if err := atomicWritePrivateFile(bookingsPath(dataDir), rawCache); err != nil {
		return nil, nil, err
	}
	return cache, projectNames, nil
}

// SelfHealBookings acquires global-bookings.lock and reconciles global-bookings.json from disk.
func SelfHealBookings(dataDir string, opts ReconcileOptions) (*GlobalBookingsCache, map[string]string, error) {
	var cache *GlobalBookingsCache
	var names map[string]string
	err := WithScheduleLock(dataDir, func() error {
		var rerr error
		cache, names, rerr = ReconcileLocked(dataDir, opts)
		return rerr
	})
	return cache, names, err
}

// BuildBusyBlocks converts active global bookings into privacy-enforced BusyBlocks.
// Cross-project masking invariant: any booking not belonging to CurrentProjectRoot
// MUST omit title, meeting_id, note_path, participants, related_tasks, and project_root,
// emitting only {start_at, end_at, status: "busy", is_current_project: false} (plus
// optional project_name ONLY when IncludeProjectNames && VerifiedLocalSingleUser).
func BuildBusyBlocks(cache *GlobalBookingsCache, opts BusyBlocksOptions) []BusyBlock {
	currentRoot := ""
	if strings.TrimSpace(opts.CurrentProjectRoot) != "" {
		currentRoot = canonicalDir(opts.CurrentProjectRoot)
	}

	combined := make([]BookingEntry, 0, len(opts.ExtraCurrentProjectEntries))
	if cache != nil {
		combined = append(combined, cache.Bookings...)
	}
	combined = append(combined, opts.ExtraCurrentProjectEntries...)

	blocks := make([]BusyBlock, 0, len(combined))
	for _, entry := range combined {
		if !activeBookingStatuses[entry.Status] {
			continue
		}
		startTime, err1 := ParseRFC3339Strict(entry.StartAt, "start_at")
		endTime, err2 := ParseRFC3339Strict(entry.EndAt, "end_at")
		if err1 != nil || err2 != nil || !endTime.After(startTime) {
			continue
		}
		if opts.From != nil && !endTime.After(*opts.From) {
			continue
		}
		if opts.To != nil && !startTime.Before(*opts.To) {
			continue
		}

		entryRoot := canonicalDir(entry.ProjectRoot)
		isCurrent := currentRoot != "" && entryRoot == currentRoot

		if isCurrent {
			notePath := "meetings/" + entry.MeetingID + ".md"
			blocks = append(blocks, BusyBlock{
				StartAt:          entry.StartAt,
				EndAt:            entry.EndAt,
				Status:           entry.Status,
				IsCurrentProject: true,
				MeetingID:        entry.MeetingID,
				Title:            entry.Title,
				NotePath:         notePath,
			})
			continue
		}

		// Strictly masked cross-project block: never emit title, meeting_id,
		// note_path, participants, related_tasks, or project_root.
		block := BusyBlock{
			StartAt:          entry.StartAt,
			EndAt:            entry.EndAt,
			Status:           "busy",
			IsCurrentProject: false,
		}
		if opts.IncludeProjectNames && opts.VerifiedLocalSingleUser {
			name := ""
			if opts.ProjectNames != nil {
				name = opts.ProjectNames[entryRoot]
			}
			if name == "" {
				name = entry.ProjectName
			}
			block.ProjectName = sanitizeDisplayName(name, entryRoot)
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
