package httpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/schedule"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/go-chi/chi/v5"
)

// ScheduleChecklistItem mirrors a checkbox line inside task_NNN/{plan,todo}.md.
type ScheduleChecklistItem struct {
	Syntax     string `json:"syntax,omitempty"`
	Keyword    string `json:"keyword,omitempty"`
	ID         string `json:"id"`
	SourcePath string `json:"sourcePath"`
	LineNumber int    `json:"lineNumber"`
	TaskIndex  int    `json:"taskIndex"`
	RawText    string `json:"rawText"`
	Content    string `json:"content"`
	Checked    bool   `json:"checked"`
	Cancelled  bool   `json:"cancelled,omitempty"`
	InProgress bool   `json:"inProgress,omitempty"`
	Forwarded  bool   `json:"forwarded,omitempty"`
	Due        string `json:"due,omitempty"`
	Priority   string `json:"priority,omitempty"`
	Status     string `json:"status,omitempty"`
}

// ScheduleChecklistGroup groups folded checkboxes by plan.md / todo.md under task_NNN.
type ScheduleChecklistGroup struct {
	Source string                  `json:"source"`
	Path   string                  `json:"path"`
	Done   int                     `json:"done"`
	Total  int                     `json:"total"`
	Items  []ScheduleChecklistItem `json:"items"`
}

// ScheduleTaskItem is the task DTO returned by GET /api/maxa/schedule and PATCH .../tasks/{tag}/{id}.
type ScheduleTaskItem struct {
	ID               int                      `json:"id"`
	Tag              string                   `json:"tag"`
	Name             string                   `json:"name"`
	Description      string                   `json:"description"`
	Status           string                   `json:"status"`
	Priority         string                   `json:"priority"`
	Dependencies     []int                    `json:"dependencies"`
	Workspace        string                   `json:"workspace,omitempty"`
	StartDate        string                   `json:"start_date,omitempty"`
	DueDate          string                   `json:"due_date,omitempty"`
	Milestone        string                   `json:"milestone,omitempty"`
	BlockedByMeeting string                   `json:"blocked_by_meeting,omitempty"`
	PipelineRef      string                   `json:"pipeline_ref,omitempty"`
	ExecutionMode    string                   `json:"execution_mode,omitempty"`
	OwnerRole        string                   `json:"owner_role,omitempty"`
	Participants     []string                 `json:"participants,omitempty"`
	Updated          string                   `json:"updated"`
	MetaVersion      string                   `json:"meta_version"`
	PlanPath         string                   `json:"plan_path"`
	TodoPath         string                   `json:"todo_path"`
	ChecklistGroups  []ScheduleChecklistGroup `json:"checklist_groups"`
}

// ScheduleMeetingItem is the meeting DTO returned by GET /api/maxa/schedule and PATCH .../meetings/{meeting_id}.
type ScheduleMeetingItem struct {
	MeetingID    string   `json:"meeting_id"`
	Path         string   `json:"path"`
	Version      string   `json:"version"`
	Title        string   `json:"title"`
	DisplayTitle string   `json:"displayTitle"`
	Status       string   `json:"status"`
	StartAt      string   `json:"start_at"`
	EndAt        string   `json:"end_at"`
	MeetingType  string   `json:"meeting_type"`
	ManagerRole  string   `json:"manager_role"`
	Participants []string `json:"participants"`
	RelatedTasks []string `json:"related_tasks"`
	Verdict      string   `json:"verdict,omitempty"`
	ChatSaveID   string   `json:"chat_save_id,omitempty"`
	PipelineRef  string   `json:"pipeline_ref,omitempty"`
}

// ScheduleSnapshotResponse is returned by GET /api/maxa/schedule.
type ScheduleSnapshotResponse struct {
	Tags       []string              `json:"tags"`
	CurrentTag string                `json:"current_tag"`
	Tag        string                `json:"tag"`
	Tasks      []ScheduleTaskItem    `json:"tasks"`
	Meetings   []ScheduleMeetingItem `json:"meetings"`
}

// ScheduleAvailabilityResponse is returned by GET /api/maxa/schedule/availability.
type ScheduleAvailabilityResponse struct {
	Version                string                      `json:"version"`
	Availability           schedule.AvailabilityConfig `json:"availability"`
	BusyBlocks             []schedule.BusyBlock        `json:"busy_blocks"`
	CanIncludeProjectNames bool                        `json:"can_include_project_names"`
}

// ScheduleProjectOption describes one selectable project in global schedule filters.
type ScheduleProjectOption struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// ScheduleTasksResponse is returned by GET .../api/maxa/schedule/tasks.
type ScheduleTasksResponse struct {
	Tags       []string           `json:"tags"`
	CurrentTag string             `json:"current_tag"`
	Tag        string             `json:"tag"`
	Tasks      []ScheduleTaskItem `json:"tasks"`
}

// GlobalScheduleSnapshotResponse is returned by root GET /api/maxa/schedule when global vault is mounted.
type GlobalScheduleSnapshotResponse struct {
	Scope               string                      `json:"scope"`
	ProjectFilter       string                      `json:"project_filter"`
	Events              []schedule.GlobalBooking    `json:"events"`
	Meetings            []schedule.GlobalBooking    `json:"meetings"`
	ProjectOptions      []ScheduleProjectOption     `json:"project_options"`
	Availability        schedule.AvailabilityConfig `json:"availability"`
	AvailabilityVersion string                      `json:"availability_version"`
	Tags                []string                    `json:"tags"`
	CurrentTag          string                      `json:"current_tag"`
	Tag                 string                      `json:"tag"`
	Tasks               []ScheduleTaskItem          `json:"tasks"`
}

var taskDirNameRe = regexp.MustCompile(`^task_(\d+)$`)

func (s *Server) resolveMaxaDataDir() string {
	return config.ResolveMaxaDataDir(s.currentConfig().MaxaDataDir)
}

func (s *Server) isGlobalVaultRoot() bool {
	return s.host != nil && s.projectID == "" && s.currentVault() != nil
}

func (s *Server) resolveGlobalScheduleDir() (string, bool) {
	if s.host != nil {
		if gv := s.host.server.currentVault(); gv != nil {
			return filepath.Join(gv.Root(), "schedule"), true
		}
	}
	if raw := strings.TrimSpace(s.currentConfig().GlobalVaultPath); raw != "" {
		if info, err := os.Lstat(raw); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			return filepath.Join(filepath.Clean(raw), "schedule"), true
		}
	}
	return "", false
}

func (s *Server) globalProjectCatalog() (map[string]string, map[string]string, []ScheduleProjectOption) {
	slugToName := map[string]string{}
	slugToRoot := map[string]string{}
	if s.host == nil {
		return slugToName, slugToRoot, []ScheduleProjectOption{{Slug: "global", Name: "全局 / 个人"}}
	}
	type hostSnap struct {
		slug    string
		name    string
		root    string
		enabled bool
		avail   bool
	}
	s.host.mu.Lock()
	snaps := make([]hostSnap, 0, len(s.host.entries))
	for _, e := range s.host.entries {
		snaps = append(snaps, hostSnap{
			slug:    e.Slug,
			name:    e.Name,
			root:    e.ProjectRoot,
			enabled: e.Enabled,
			avail:   projectAvailable(e) == "",
		})
	}
	s.host.mu.Unlock()
	opts := []ScheduleProjectOption{{Slug: "global", Name: "全局 / 个人"}}
	for _, snap := range snaps {
		label := snap.name
		if snap.enabled && snap.avail {
			if alias := s.host.brandForRoot(filepath.Join(snap.root, ".maxa")).Alias; alias != "" {
				label = alias
			}
		}
		if label == "" {
			label = snap.slug
		}
		slugToName[snap.slug] = label
		slugToRoot[snap.slug] = snap.root
		opts = append(opts, ScheduleProjectOption{Slug: snap.slug, Name: label})
	}
	sort.Slice(opts[1:], func(i, j int) bool {
		return opts[i+1].Slug < opts[j+1].Slug
	})
	return slugToName, slugToRoot, opts
}

func (s *Server) isVerifiedLocalSingleUser(r *http.Request) bool {
	cfg := s.currentConfig()
	if cfg.BehindTLS {
		return false
	}
	if strings.TrimSpace(cfg.Bind) != "" && !isLoopbackBind(cfg.Bind) {
		return false
	}
	addr := strings.Trim(s.clientAddressKey(r), "[]")
	if strings.EqualFold(addr, "localhost") {
		return true
	}
	ip := net.ParseIP(addr)
	return ip != nil && ip.IsLoopback()
}

// currentScheduleProjectRoot returns the canonical project root when this server
// is bound to a project Vault. For a multi-project host root ("/"), it returns "".
func (s *Server) currentScheduleProjectRoot() string {
	if s.host != nil {
		if s.projectID == "" {
			return ""
		}
		s.host.mu.Lock()
		defer s.host.mu.Unlock()
		if e := s.host.entries[s.projectID]; e != nil {
			return e.ProjectRoot
		}
		return ""
	}
	v := s.currentVault()
	if v == nil {
		return ""
	}
	root := v.Root()
	if filepath.Base(root) == ".maxa" {
		return filepath.Dir(root)
	}
	return root
}

func (s *Server) scheduleReconcileOptions() schedule.ReconcileOptions {
	cfg := s.currentConfig()
	opts := schedule.ReconcileOptions{
		ProjectsFile: cfg.ProjectsFile,
		ProjectNames: map[string]string{},
	}
	if s.host != nil {
		type hostProjectLabel struct {
			root    string
			name    string
			enabled bool
			avail   bool
		}
		s.host.mu.Lock()
		items := make([]hostProjectLabel, 0, len(s.host.entries))
		for _, e := range s.host.entries {
			items = append(items, hostProjectLabel{
				root:    e.ProjectRoot,
				name:    e.Name,
				enabled: e.Enabled,
				avail:   projectAvailable(e) == "",
			})
		}
		s.host.mu.Unlock()
		for _, item := range items {
			if item.enabled {
				opts.ExtraProjectRoots = append(opts.ExtraProjectRoots, item.root)
			}
			if item.root != "" {
				label := item.name
				if item.avail {
					if alias := s.host.brandForRoot(filepath.Join(item.root, ".maxa")).Alias; alias != "" {
						label = alias
					}
				}
				if label != "" {
					opts.ProjectNames[item.root] = label
				}
			}
		}
	} else if v := s.currentVault(); v != nil {
		if filepath.Base(v.Root()) == ".maxa" {
			opts.ExtraProjectRoots = append(opts.ExtraProjectRoots, filepath.Dir(v.Root()))
		}
	}
	return opts
}

func parseTaskIDParam(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("task id is required")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid task id %q: expected positive integer", raw)
		}
	}
	id, err := strconv.Atoi(s)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid task id %q: expected positive integer", raw)
	}
	return id, nil
}

func isRealDirNoSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func isRegularFileNoSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func readCurrentTaskTag(v *vault.Vault) string {
	const stateRel = "tasks/state.yaml"
	if v.IsExcluded(stateRel) {
		return ""
	}
	tasksDir, err := vault.SafeJoin(v.Root(), "tasks")
	if err != nil || !isRealDirNoSymlink(tasksDir) {
		return ""
	}
	abs, err := vault.SafeJoin(v.Root(), stateRel)
	if err != nil || !isRegularFileNoSymlink(abs) {
		return ""
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return ""
	}
	doc, err := schedule.ParseTaskMeta(raw)
	if err != nil {
		return ""
	}
	tag := strings.TrimSpace(doc.StringField("currentTag"))
	if tag != "" && schedule.ValidateTagName(tag) == nil {
		return tag
	}
	return ""
}

func scanTaskTags(v *vault.Vault) []string {
	tasksDir, err := vault.SafeJoin(v.Root(), "tasks")
	if err != nil || !isRealDirNoSymlink(tasksDir) {
		return []string{}
	}
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return []string{}
	}
	tags := make([]string, 0, len(entries))
	for _, de := range entries {
		name := de.Name()
		if !de.IsDir() || de.Type()&os.ModeSymlink != 0 || strings.HasPrefix(name, ".") || schedule.ValidateTagName(name) != nil {
			continue
		}
		if v.IsExcluded("tasks/" + name) {
			continue
		}
		if !isRealDirNoSymlink(filepath.Join(tasksDir, name)) {
			continue
		}
		tags = append(tags, name)
	}
	sort.Strings(tags)
	return tags
}

func buildChecklistGroup(v *vault.Vault, source, relPath string) (ScheduleChecklistGroup, bool) {
	if v.IsExcluded(relPath) {
		return ScheduleChecklistGroup{}, false
	}
	abs, err := vault.SafeJoin(v.Root(), relPath)
	if err != nil || !isRegularFileNoSymlink(abs) {
		return ScheduleChecklistGroup{}, false
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return ScheduleChecklistGroup{}, false
	}
	folder, ok := vault.FolderForRelativePath(relPath)
	if !ok {
		folder = vault.FolderInbox
	}
	parsed := vault.ParseTasks(relPath, source, folder, string(raw))
	items := make([]ScheduleChecklistItem, 0, len(parsed))
	done, total := 0, 0
	for _, tk := range parsed {
		if tk.Kind == "file" {
			continue
		}
		if !tk.Cancelled && !tk.Forwarded {
			total++
			if tk.Checked {
				done++
			}
		}
		items = append(items, ScheduleChecklistItem{
			Syntax:     tk.Syntax,
			Keyword:    tk.Keyword,
			ID:         tk.ID,
			SourcePath: tk.SourcePath,
			LineNumber: tk.LineNumber,
			TaskIndex:  tk.TaskIndex,
			RawText:    tk.RawText,
			Content:    tk.Content,
			Checked:    tk.Checked,
			Cancelled:  tk.Cancelled,
			InProgress: tk.InProgress,
			Forwarded:  tk.Forwarded,
			Due:        tk.Due,
			Priority:   tk.Priority,
			Status:     tk.Status,
		})
	}
	return ScheduleChecklistGroup{
		Source: source,
		Path:   relPath,
		Done:   done,
		Total:  total,
		Items:  items,
	}, true
}

func buildScheduleTaskItem(v *vault.Vault, tag string, taskID int, rawMeta []byte, doc *schedule.TaskMetaDoc) ScheduleTaskItem {
	dirRel := fmt.Sprintf("tasks/%s/task_%03d", tag, taskID)
	planRel := dirRel + "/plan.md"
	todoRel := dirRel + "/todo.md"

	groups := make([]ScheduleChecklistGroup, 0, 2)
	planPath := ""
	if grp, ok := buildChecklistGroup(v, "plan", planRel); ok {
		planPath = planRel
		groups = append(groups, grp)
	}
	todoPath := ""
	if grp, ok := buildChecklistGroup(v, "todo", todoRel); ok {
		todoPath = todoRel
		groups = append(groups, grp)
	}

	status := doc.StringField("status")
	if status == "" {
		status = "pending"
	}
	priority := doc.StringField("priority")
	if priority == "" {
		priority = "medium"
	}
	deps := doc.Dependencies()
	if deps == nil {
		deps = []int{}
	}

	return ScheduleTaskItem{
		ID:               taskID,
		Tag:              tag,
		Name:             doc.StringField("name"),
		Description:      doc.StringField("description"),
		Status:           status,
		Priority:         priority,
		Dependencies:     deps,
		Workspace:        doc.StringField("workspace"),
		StartDate:        doc.StringField("start_date"),
		DueDate:          doc.StringField("due_date"),
		Milestone:        doc.StringField("milestone"),
		BlockedByMeeting: doc.StringField("blocked_by_meeting"),
		PipelineRef:      doc.StringField("pipeline_ref"),
		ExecutionMode:    doc.StringField("execution_mode"),
		OwnerRole:        doc.StringField("owner_role"),
		Participants:     doc.Participants(),
		Updated:          doc.StringField("updated"),
		MetaVersion:      schedule.SHA256Hex(rawMeta),
		PlanPath:         planPath,
		TodoPath:         todoPath,
		ChecklistGroups:  groups,
	}
}

func scanScheduleTasks(v *vault.Vault, tag string) []ScheduleTaskItem {
	if tag == "" || v.IsExcluded("tasks/"+tag) {
		return []ScheduleTaskItem{}
	}
	tasksDir, err := vault.SafeJoin(v.Root(), "tasks")
	if err != nil || !isRealDirNoSymlink(tasksDir) {
		return []ScheduleTaskItem{}
	}
	tagDir, err := vault.SafeJoin(v.Root(), filepath.Join("tasks", tag))
	if err != nil || !isRealDirNoSymlink(tagDir) {
		return []ScheduleTaskItem{}
	}
	entries, err := os.ReadDir(tagDir)
	if err != nil {
		return []ScheduleTaskItem{}
	}
	tasks := make([]ScheduleTaskItem, 0, len(entries))
	for _, de := range entries {
		if !de.IsDir() || de.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := de.Name()
		m := taskDirNameRe.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		taskID, err := strconv.Atoi(m[1])
		if err != nil || taskID <= 0 || name != fmt.Sprintf("task_%03d", taskID) {
			continue
		}
		if !isRealDirNoSymlink(filepath.Join(tagDir, name)) {
			continue
		}
		metaRel := fmt.Sprintf("tasks/%s/%s/_meta.yaml", tag, name)
		if v.IsExcluded(metaRel) {
			continue
		}
		metaAbs, err := vault.SafeJoin(v.Root(), metaRel)
		if err != nil || !isRegularFileNoSymlink(metaAbs) {
			continue
		}
		rawMeta, err := os.ReadFile(metaAbs)
		if err != nil {
			continue
		}
		doc, err := schedule.ParseTaskMeta(rawMeta)
		if err != nil {
			continue
		}
		tasks = append(tasks, buildScheduleTaskItem(v, tag, taskID, rawMeta, doc))
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks
}

func meetingItemFromNote(note *schedule.MeetingNote, version string) ScheduleMeetingItem {
	participants := note.Participants
	if participants == nil {
		participants = []string{}
	}
	related := note.RelatedTasks
	if related == nil {
		related = []string{}
	}
	return ScheduleMeetingItem{
		MeetingID:    note.MeetingID,
		Path:         note.Path,
		Version:      version,
		Title:        note.Title,
		DisplayTitle: note.DisplayTitle,
		Status:       note.Status,
		StartAt:      note.StartAt,
		EndAt:        note.EndAt,
		MeetingType:  note.MeetingType,
		ManagerRole:  note.ManagerRole,
		Participants: participants,
		RelatedTasks: related,
		Verdict:      note.Verdict,
		ChatSaveID:   note.ChatSaveID,
		PipelineRef:  note.PipelineRef,
	}
}

func (s *Server) scheduleTimezoneLocation() *time.Location {
	var (
		avail schedule.AvailabilityConfig
		err   error
	)
	if gDir, ok := s.resolveGlobalScheduleDir(); ok {
		avail, _, _, err = schedule.LoadAvailabilityFromDir(gDir)
	} else {
		avail, _, _, err = schedule.LoadAvailability(s.resolveMaxaDataDir())
	}
	if err == nil && strings.TrimSpace(avail.Timezone) != "" && avail.Timezone != "Local" {
		if loc, lerr := time.LoadLocation(avail.Timezone); lerr == nil {
			return loc
		}
	}
	return time.UTC
}

func parseScheduleWindowBound(raw, field string, isEnd bool, loc *time.Location) (*time.Time, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, nil
	}
	if strings.ContainsAny(text, "Tt") {
		t, err := schedule.ParseRFC3339Strict(text, field)
		if err != nil {
			return nil, err
		}
		return &t, nil
	}
	if _, err := schedule.ValidateISODate(text, field); err != nil {
		return nil, err
	}
	if loc == nil {
		loc = time.UTC
	}
	t, err := time.ParseInLocation("2006-01-02", text, loc)
	if err != nil {
		return nil, err
	}
	if isEnd {
		t = t.AddDate(0, 0, 1)
	}
	return &t, nil
}

func meetingOverlapsDateWindow(startAt, endAt, fromDate, toDate string, loc *time.Location) bool {
	if fromDate == "" && toDate == "" {
		return true
	}
	if loc == nil {
		loc = time.UTC
	}
	var fromBound, toBound *time.Time
	if fromDate != "" {
		if t, err := time.ParseInLocation("2006-01-02", fromDate, loc); err == nil {
			fromBound = &t
		}
	}
	if toDate != "" {
		if t, err := time.ParseInLocation("2006-01-02", toDate, loc); err == nil {
			nextDay := t.AddDate(0, 0, 1)
			toBound = &nextDay
		}
	}

	startT, errS := schedule.ParseRFC3339Strict(startAt, "start_at")
	endT, errE := schedule.ParseRFC3339Strict(endAt, "end_at")
	if errS == nil && errE == nil {
		if fromBound != nil && !endT.After(*fromBound) {
			return false
		}
		if toBound != nil && !startT.Before(*toBound) {
			return false
		}
		return true
	}
	if errE == nil && fromBound != nil && !endT.After(*fromBound) {
		return false
	}
	if errS == nil && toBound != nil && !startT.Before(*toBound) {
		return false
	}
	// Fallback only when timestamps are non-RFC3339.
	if errE != nil && fromDate != "" && len(endAt) >= 10 && endAt[:10] < fromDate {
		return false
	}
	if errS != nil && toDate != "" && len(startAt) >= 10 && startAt[:10] > toDate {
		return false
	}
	return true
}

func scanScheduleMeetings(v *vault.Vault, fromDate, toDate string, loc *time.Location) []ScheduleMeetingItem {
	meetingsDir, err := vault.SafeJoin(v.Root(), "meetings")
	if err != nil || !isRealDirNoSymlink(meetingsDir) {
		return []ScheduleMeetingItem{}
	}
	entries, err := os.ReadDir(meetingsDir)
	if err != nil {
		return []ScheduleMeetingItem{}
	}
	ignored := map[string]bool{"index.md": true, "log.md": true, "README.md": true}
	type sortableMeeting struct {
		item      ScheduleMeetingItem
		startTime time.Time
		hasTime   bool
	}
	collected := make([]sortableMeeting, 0, len(entries))
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || de.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(name, ".md") || ignored[name] {
			continue
		}
		rel := "meetings/" + name
		if v.IsExcluded(rel) {
			continue
		}
		abs, err := vault.SafeJoin(v.Root(), rel)
		if err != nil || !isRegularFileNoSymlink(abs) {
			continue
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		meetingID := strings.TrimSuffix(name, ".md")
		note, err := schedule.ParseMeetingNote(raw, meetingID, rel)
		if err != nil || note == nil {
			continue
		}
		if !meetingOverlapsDateWindow(note.StartAt, note.EndAt, fromDate, toDate, loc) {
			continue
		}
		st, errS := schedule.ParseRFC3339Strict(note.StartAt, "start_at")
		collected = append(collected, sortableMeeting{
			item:      meetingItemFromNote(note, schedule.SHA256Hex(raw)),
			startTime: st,
			hasTime:   errS == nil,
		})
	}
	sort.Slice(collected, func(i, j int) bool {
		if collected[i].hasTime && collected[j].hasTime {
			if !collected[i].startTime.Equal(collected[j].startTime) {
				return collected[i].startTime.Before(collected[j].startTime)
			}
		} else if collected[i].item.StartAt != collected[j].item.StartAt {
			return collected[i].item.StartAt < collected[j].item.StartAt
		}
		return collected[i].item.MeetingID < collected[j].item.MeetingID
	})
	meetings := make([]ScheduleMeetingItem, len(collected))
	for i, c := range collected {
		meetings[i] = c.item
	}
	return meetings
}

// maxaScheduleTasks handles GET .../api/maxa/schedule/tasks?tag=<tag> for task-admin Gantt.
func (s *Server) maxaScheduleTasks(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	reqTag := strings.TrimSpace(r.URL.Query().Get("tag"))
	if reqTag != "" {
		if err := schedule.ValidateTagName(reqTag); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	tags := scanTaskTags(v)
	currentTag := readCurrentTaskTag(v)
	selectedTag := reqTag
	if selectedTag == "" {
		selectedTag = currentTag
	}
	if selectedTag == "" && len(tags) > 0 {
		selectedTag = tags[0]
	}
	tasks := scanScheduleTasks(v, selectedTag)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, ScheduleTasksResponse{
		Tags:       tags,
		CurrentTag: currentTag,
		Tag:        selectedTag,
		Tasks:      tasks,
	})
}

func (s *Server) maxaGlobalSchedule(w http.ResponseWriter, r *http.Request, v *vault.Vault, schedDir string) {
	q := r.URL.Query()
	reqTag := strings.TrimSpace(q.Get("tag"))
	if reqTag != "" {
		if err := schedule.ValidateTagName(reqTag); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	avail, availVer, _, err := schedule.LoadAvailabilityFromDir(schedDir)
	if err != nil {
		if errors.Is(err, schedule.ErrInvalidAvailability) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeError(w, err)
		return
	}
	loc := time.UTC
	if strings.TrimSpace(avail.Timezone) != "" && avail.Timezone != "Local" {
		if loadedLoc, lerr := time.LoadLocation(avail.Timezone); lerr == nil {
			loc = loadedLoc
		}
	}
	fromBound, err := parseScheduleWindowBound(q.Get("from"), "from", false, loc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	toBound, err := parseScheduleWindowBound(q.Get("to"), "to", true, loc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if fromBound != nil && toBound != nil && toBound.Before(*fromBound) {
		http.Error(w, "from must be <= to", http.StatusBadRequest)
		return
	}

	projFilter := strings.TrimSpace(q.Get("project"))
	events, err := schedule.ListGlobalBookings(schedDir, schedule.GlobalBookingFilter{
		From:        fromBound,
		To:          toBound,
		ProjectSlug: projFilter,
	})
	if err != nil {
		writeError(w, err)
		return
	}

	slugToName, _, projOpts := s.globalProjectCatalog()
	seenOpts := make(map[string]bool, len(projOpts))
	for _, opt := range projOpts {
		seenOpts[opt.Slug] = true
	}
	for i := range events {
		if events[i].ProjectSlug == "" {
			events[i].ProjectName = "全局 / 个人"
		} else if name, ok := slugToName[events[i].ProjectSlug]; ok {
			events[i].ProjectName = name
		} else {
			events[i].ProjectName = events[i].ProjectSlug
			if !seenOpts[events[i].ProjectSlug] {
				seenOpts[events[i].ProjectSlug] = true
				projOpts = append(projOpts, ScheduleProjectOption{Slug: events[i].ProjectSlug, Name: events[i].ProjectSlug})
			}
		}
	}

	tags := scanTaskTags(v)
	currentTag := readCurrentTaskTag(v)
	selectedTag := reqTag
	if selectedTag == "" {
		selectedTag = currentTag
	}
	if selectedTag == "" && len(tags) > 0 {
		selectedTag = tags[0]
	}
	tasks := scanScheduleTasks(v, selectedTag)

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, GlobalScheduleSnapshotResponse{
		Scope:               "global",
		ProjectFilter:       projFilter,
		Events:              events,
		Meetings:            events,
		ProjectOptions:      projOpts,
		Availability:        avail,
		AvailabilityVersion: availVer,
		Tags:                tags,
		CurrentTag:          currentTag,
		Tag:                 selectedTag,
		Tasks:               tasks,
	})
}

type createGlobalScheduleEventRequest struct {
	ID           string   `json:"id"`
	Slug         string   `json:"slug"`
	Kind         string   `json:"kind"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	StartAt      string   `json:"start_at"`
	EndAt        string   `json:"end_at"`
	ProjectSlug  string   `json:"project_slug"`
	MeetingType  string   `json:"meeting_type"`
	ManagerRole  string   `json:"manager_role"`
	Participants []string `json:"participants"`
	RelatedTasks []string `json:"related_tasks"`
	PipelineRef  string   `json:"pipeline_ref"`
	Agenda       string   `json:"agenda"`
}

func (s *Server) maxaCreateScheduleEvent(w http.ResponseWriter, r *http.Request) {
	schedDir, ok := s.resolveGlobalScheduleDir()
	if !ok {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	var req createGlobalScheduleEventRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid JSON body: trailing content", http.StatusBadRequest)
		return
	}
	slugToName, slugToRoot, _ := s.globalProjectCatalog()
	normSlug := schedule.NormalizeBookingProjectSlug(req.ProjectSlug)
	projRoot := ""
	if normSlug != "" {
		projRoot = slugToRoot[normSlug]
	}
	created, err := schedule.CreateGlobalBooking(schedDir, schedule.GlobalBookingCreateInput{
		ID:           req.ID,
		Slug:         req.Slug,
		Kind:         req.Kind,
		Title:        req.Title,
		Status:       req.Status,
		StartAt:      req.StartAt,
		EndAt:        req.EndAt,
		ProjectSlug:  normSlug,
		ProjectRoot:  projRoot,
		MeetingType:  req.MeetingType,
		ManagerRole:  req.ManagerRole,
		Participants: req.Participants,
		RelatedTasks: req.RelatedTasks,
		PipelineRef:  req.PipelineRef,
		Agenda:       req.Agenda,
	}, s.scheduleTimezoneLocation())
	if err != nil {
		if errors.Is(err, schedule.ErrBookingExists) {
			writeJSON(w, http.StatusConflict, map[string]any{"code": "BOOKING_EXISTS", "message": err.Error()})
			return
		}
		if errors.Is(err, schedule.ErrInvalidMeetingNote) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeError(w, err)
		return
	}
	if created.ProjectSlug == "" {
		created.ProjectName = "全局 / 个人"
	} else if name, ok := slugToName[created.ProjectSlug]; ok {
		created.ProjectName = name
	} else {
		created.ProjectName = created.ProjectSlug
	}
	writeJSON(w, http.StatusCreated, created)
}

type patchGlobalScheduleEventRequest struct {
	BaseVersion *string `json:"baseVersion"`
	Kind        *string `json:"kind"`
	Title       *string `json:"title"`
	Status      *string `json:"status"`
	StartAt     *string `json:"start_at"`
	EndAt       *string `json:"end_at"`
	ProjectSlug *string `json:"project_slug"`
	MinutesRef  *string `json:"minutes_ref"`
	Agenda      *string `json:"agenda"`
}

func (s *Server) maxaPatchScheduleEvent(w http.ResponseWriter, r *http.Request) {
	schedDir, ok := s.resolveGlobalScheduleDir()
	if !ok {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	var req patchGlobalScheduleEventRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid JSON body: trailing content", http.StatusBadRequest)
		return
	}
	if req.BaseVersion == nil {
		http.Error(w, "baseVersion is required", http.StatusBadRequest)
		return
	}
	updated, err := schedule.PatchGlobalBooking(schedDir, id, *req.BaseVersion, schedule.GlobalBookingPatchInput{
		Kind:        req.Kind,
		Title:       req.Title,
		Status:      req.Status,
		StartAt:     req.StartAt,
		EndAt:       req.EndAt,
		ProjectSlug: req.ProjectSlug,
		MinutesRef:  req.MinutesRef,
		Agenda:      req.Agenda,
	})
	if err != nil {
		var conflict *schedule.ConflictError
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, map[string]any{"code": "VERSION_CONFLICT", "version": conflict.Version})
			return
		}
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "schedule event not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, schedule.ErrInvalidMeetingNote) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeError(w, err)
		return
	}
	slugToName, _, _ := s.globalProjectCatalog()
	if updated.ProjectSlug == "" {
		updated.ProjectName = "全局 / 个人"
	} else if name, ok := slugToName[updated.ProjectSlug]; ok {
		updated.ProjectName = name
	} else {
		updated.ProjectName = updated.ProjectSlug
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) maxaDeleteScheduleEvent(w http.ResponseWriter, r *http.Request) {
	schedDir, ok := s.resolveGlobalScheduleDir()
	if !ok {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	confirm := strings.ToLower(strings.TrimSpace(q.Get("confirm")))
	if confirm != "1" && confirm != "true" && confirm != "yes" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "confirm_required"})
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	var baseVersion *string
	if rawVer := strings.TrimSpace(q.Get("baseVersion")); rawVer != "" {
		baseVersion = &rawVer
	}
	if err := schedule.DeleteGlobalBooking(schedDir, id, baseVersion); err != nil {
		var conflict *schedule.ConflictError
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, map[string]any{"code": "VERSION_CONFLICT", "version": conflict.Version})
			return
		}
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "schedule event not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, schedule.ErrInvalidMeetingNote) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

// maxaSchedule handles GET .../api/maxa/schedule?tag=<tag>&from=<YYYY-MM-DD|RFC3339>&to=<YYYY-MM-DD|RFC3339>[&project=<slug>|global].
func (s *Server) maxaSchedule(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	if s.isGlobalVaultRoot() {
		if schedDir, ok := s.resolveGlobalScheduleDir(); ok {
			s.maxaGlobalSchedule(w, r, v, schedDir)
			return
		}
	}
	q := r.URL.Query()
	reqTag := strings.TrimSpace(q.Get("tag"))
	if reqTag != "" {
		if err := schedule.ValidateTagName(reqTag); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	fromDate := strings.TrimSpace(q.Get("from"))
	if fromDate != "" {
		if _, err := schedule.ValidateISODate(fromDate, "from"); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	toDate := strings.TrimSpace(q.Get("to"))
	if toDate != "" {
		if _, err := schedule.ValidateISODate(toDate, "to"); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if fromDate != "" && toDate != "" && fromDate > toDate {
		http.Error(w, "from date must be <= to date", http.StatusBadRequest)
		return
	}

	tags := scanTaskTags(v)
	currentTag := readCurrentTaskTag(v)
	selectedTag := reqTag
	if selectedTag == "" {
		selectedTag = currentTag
	}
	if selectedTag == "" && len(tags) > 0 {
		selectedTag = tags[0]
	}

	tasks := scanScheduleTasks(v, selectedTag)
	meetings := scanScheduleMeetings(v, fromDate, toDate, s.scheduleTimezoneLocation())

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, ScheduleSnapshotResponse{
		Tags:       tags,
		CurrentTag: currentTag,
		Tag:        selectedTag,
		Tasks:      tasks,
		Meetings:   meetings,
	})
}

type patchScheduleTaskRequest struct {
	BaseVersion      *string                 `json:"baseVersion"`
	StartDate        schedule.OptionalString `json:"start_date"`
	DueDate          schedule.OptionalString `json:"due_date"`
	Milestone        schedule.OptionalString `json:"milestone"`
	BlockedByMeeting schedule.OptionalString `json:"blocked_by_meeting"`
	PipelineRef      schedule.OptionalString `json:"pipeline_ref"`
	Status           schedule.OptionalString `json:"status"`
}

// maxaPatchScheduleTask handles PATCH .../api/maxa/schedule/tasks/{tag}/{id}.
func (s *Server) maxaPatchScheduleTask(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	tag := strings.TrimSpace(chi.URLParam(r, "tag"))
	if err := schedule.ValidateTagName(tag); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	taskID, err := parseTaskIDParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	metaRel := fmt.Sprintf("tasks/%s/task_%03d/_meta.yaml", tag, taskID)
	if v.IsExcluded(metaRel) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	metaAbs, err := vault.SafeJoin(v.Root(), metaRel)
	if err != nil {
		writeError(w, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req patchScheduleTaskRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid JSON body: trailing content", http.StatusBadRequest)
		return
	}
	if req.BaseVersion == nil {
		http.Error(w, "baseVersion is required", http.StatusBadRequest)
		return
	}
	patch := schedule.TaskMetaPatch{
		StartDate:        req.StartDate,
		DueDate:          req.DueDate,
		Milestone:        req.Milestone,
		BlockedByMeeting: req.BlockedByMeeting,
		PipelineRef:      req.PipelineRef,
		Status:           req.Status,
	}
	if !patch.HasAny() {
		http.Error(w, "at least one mutable field must be supplied", http.StatusBadRequest)
		return
	}

	lockName, err := schedule.TasksTagLockName(tag)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var (
		conflictVersion string
		conflictFound   bool
		badReqErr       error
		notFoundErr     bool
		notRegularErr   bool
		updatedBytes    []byte
		updatedDoc      *schedule.TaskMetaDoc
	)

	lockErr := schedule.WithVaultLock(s.resolveMaxaDataDir(), v.Root(), lockName, schedule.DefaultVaultLockTimeout, func() error {
		info, err := os.Lstat(metaAbs)
		if errors.Is(err, os.ErrNotExist) {
			notFoundErr = true
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			notRegularErr = true
			return nil
		}
		raw, err := os.ReadFile(metaAbs)
		if err != nil {
			return err
		}
		currentVersion := schedule.SHA256Hex(raw)
		if *req.BaseVersion != currentVersion {
			conflictFound = true
			conflictVersion = currentVersion
			return nil
		}

		nextBytes, nextDoc, err := schedule.UpdateTaskMeta(raw, patch, time.Now().UTC())
		if err != nil {
			if errors.Is(err, schedule.ErrInvalidTaskMeta) {
				badReqErr = err
				return nil
			}
			return err
		}

		// Refuse an observed external edit right before atomic publication.
		recheck, err := os.ReadFile(metaAbs)
		if err != nil || !bytes.Equal(recheck, raw) {
			if err == nil {
				conflictVersion = schedule.SHA256Hex(recheck)
			}
			conflictFound = true
			return nil
		}

		if err := atomicWriteMatchingVaultTemp(metaAbs, nextBytes, info.Mode().Perm()); err != nil {
			return err
		}
		updatedBytes = nextBytes
		updatedDoc = nextDoc
		return nil
	})
	if lockErr != nil {
		if errors.Is(lockErr, schedule.ErrLockTimeout) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"code":    "LOCK_TIMEOUT",
				"message": lockErr.Error(),
			})
			return
		}
		writeError(w, lockErr)
		return
	}
	if notFoundErr {
		http.Error(w, "task metadata not found", http.StatusNotFound)
		return
	}
	if notRegularErr {
		http.Error(w, "task _meta.yaml must be a regular file", http.StatusConflict)
		return
	}
	if badReqErr != nil {
		http.Error(w, badReqErr.Error(), http.StatusBadRequest)
		return
	}
	if conflictFound {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":    "VERSION_CONFLICT",
			"version": conflictVersion,
		})
		return
	}

	writeJSON(w, http.StatusOK, buildScheduleTaskItem(v, tag, taskID, updatedBytes, updatedDoc))
}

func atomicWriteMatchingVaultTemp(target string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o600
	}
	temp := fmt.Sprintf("%s.%d.%d.tmp", target, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = os.Remove(temp)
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
	if err := os.Chmod(temp, perm); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(temp, target); err != nil {
		cleanup()
		return err
	}
	return nil
}

type patchScheduleMeetingRequest struct {
	BaseVersion *string `json:"baseVersion"`
	StartAt     *string `json:"start_at"`
	EndAt       *string `json:"end_at"`
	Status      *string `json:"status"`
}

// maxaPatchScheduleMeeting handles PATCH .../api/maxa/schedule/meetings/{meeting_id}.
func (s *Server) maxaPatchScheduleMeeting(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	meetingID := strings.TrimSpace(chi.URLParam(r, "meeting_id"))
	if err := schedule.ValidateMeetingID(meetingID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rel := fmt.Sprintf("meetings/%s.md", meetingID)
	if v.IsExcluded(rel) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	meetingsDir, err := vault.SafeJoin(v.Root(), "meetings")
	if err != nil || !isRealDirNoSymlink(meetingsDir) {
		http.Error(w, "meeting note not found", http.StatusNotFound)
		return
	}
	meetingAbs, err := vault.SafeJoin(v.Root(), rel)
	if err != nil {
		writeError(w, err)
		return
	}
	if mInfo, lerr := os.Lstat(meetingAbs); errors.Is(lerr, os.ErrNotExist) {
		http.Error(w, "meeting note not found", http.StatusNotFound)
		return
	} else if lerr != nil {
		writeError(w, lerr)
		return
	} else if mInfo.Mode()&os.ModeSymlink != 0 || !mInfo.Mode().IsRegular() {
		http.Error(w, "meeting note must be a regular file", http.StatusConflict)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req patchScheduleMeetingRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid JSON body: trailing content", http.StatusBadRequest)
		return
	}
	if req.BaseVersion == nil {
		http.Error(w, "baseVersion is required", http.StatusBadRequest)
		return
	}
	patch := schedule.MeetingNotePatch{
		StartAt: req.StartAt,
		EndAt:   req.EndAt,
		Status:  req.Status,
	}
	if !patch.HasAny() {
		http.Error(w, "at least one of start_at, end_at, status must be supplied", http.StatusBadRequest)
		return
	}

	s.scheduleMu.Lock()
	current, err := v.ReadNote(rel)
	if err != nil {
		s.scheduleMu.Unlock()
		writeError(w, err)
		return
	}
	if *req.BaseVersion != current.Version {
		s.scheduleMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":    "VERSION_CONFLICT",
			"version": current.Version,
		})
		return
	}

	updatedBytes, updatedNote, err := schedule.PatchMeetingNote([]byte(current.Body), meetingID, rel, patch)
	if err != nil {
		s.scheduleMu.Unlock()
		if errors.Is(err, schedule.ErrInvalidMeetingNote) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeError(w, err)
		return
	}

	meta, err := v.WriteNoteVersion(rel, string(updatedBytes), req.BaseVersion, false)
	s.scheduleMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}

	// Best-effort immediate refresh of global-bookings.json under advisory flock.
	_, _, _ = schedule.SelfHealBookings(s.resolveMaxaDataDir(), s.scheduleReconcileOptions())

	writeJSON(w, http.StatusOK, meetingItemFromNote(updatedNote, meta.Version))
}

func (s *Server) standaloneVaultActiveBookings() []schedule.BookingEntry {
	if s.host != nil {
		return nil
	}
	v := s.currentVault()
	if v == nil || filepath.Base(v.Root()) == ".maxa" {
		return nil
	}
	meetings := scanScheduleMeetings(v, "", "", time.UTC)
	out := make([]schedule.BookingEntry, 0, len(meetings))
	for _, m := range meetings {
		if m.Status != "scheduled" && m.Status != "in_progress" {
			continue
		}
		out = append(out, schedule.BookingEntry{
			ProjectRoot:  v.Root(),
			ProjectName:  filepath.Base(v.Root()),
			MeetingID:    m.MeetingID,
			RelPath:      m.Path,
			Title:        m.Title,
			Status:       m.Status,
			StartAt:      m.StartAt,
			EndAt:        m.EndAt,
			MeetingType:  m.MeetingType,
			ManagerRole:  m.ManagerRole,
			Participants: m.Participants,
			RelatedTasks: m.RelatedTasks,
			ChatSaveID:   m.ChatSaveID,
		})
	}
	return out
}

// maxaGetAvailability handles GET /api/maxa/schedule/availability and GET /p/{slug}/api/maxa/schedule/availability.
func (s *Server) maxaGetAvailability(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var fromTime, toTime *time.Time
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		t, err := schedule.ParseRFC3339Strict(raw, "from")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fromTime = &t
	}
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		t, err := schedule.ParseRFC3339Strict(raw, "to")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		toTime = &t
	}
	if fromTime != nil && toTime != nil && toTime.Before(*fromTime) {
		http.Error(w, "to must be >= from", http.StatusBadRequest)
		return
	}

	includeNamesReq := false
	switch strings.ToLower(strings.TrimSpace(q.Get("include_project_names"))) {
	case "1", "true", "yes", "on":
		includeNamesReq = true
	}
	verifiedLocal := s.isVerifiedLocalSingleUser(r)

	if schedDir, ok := s.resolveGlobalScheduleDir(); ok {
		avail, availVersion, _, err := schedule.LoadAvailabilityFromDir(schedDir)
		if err != nil {
			if errors.Is(err, schedule.ErrInvalidAvailability) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeError(w, err)
			return
		}
		bookings, err := schedule.ListGlobalBookings(schedDir, schedule.GlobalBookingFilter{
			From: fromTime,
			To:   toTime,
		})
		if err != nil {
			writeError(w, err)
			return
		}
		slugToName, _, _ := s.globalProjectCatalog()
		projNames := map[string]string{}
		for i := range bookings {
			if bookings[i].ProjectSlug == "" {
				bookings[i].ProjectName = "全局 / 个人"
			} else if label, exists := slugToName[bookings[i].ProjectSlug]; exists {
				bookings[i].ProjectName = label
				if bookings[i].ProjectRoot != "" {
					projNames[bookings[i].ProjectRoot] = label
				}
			}
		}
		busyBlocks := schedule.BuildBusyBlocksFromGlobalBookings(bookings, schedule.BusyBlocksOptions{
			CurrentProjectRoot:      s.currentScheduleProjectRoot(),
			From:                    fromTime,
			To:                      toTime,
			IncludeProjectNames:     includeNamesReq,
			VerifiedLocalSingleUser: verifiedLocal,
			ProjectNames:            projNames,
		}, s.projectSlug)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, ScheduleAvailabilityResponse{
			Version:                availVersion,
			Availability:           avail,
			BusyBlocks:             busyBlocks,
			CanIncludeProjectNames: verifiedLocal,
		})
		return
	}

	dataDir := s.resolveMaxaDataDir()
	reconcileOpts := s.scheduleReconcileOptions()

	var (
		avail        schedule.AvailabilityConfig
		availVersion string
		cache        *schedule.GlobalBookingsCache
		projectNames map[string]string
	)
	err := schedule.WithScheduleLock(dataDir, func() error {
		var lerr error
		avail, availVersion, _, lerr = schedule.LoadAvailability(dataDir)
		if lerr != nil {
			return lerr
		}
		cache, projectNames, lerr = schedule.ReconcileLocked(dataDir, reconcileOpts)
		return lerr
	})
	if err != nil {
		if errors.Is(err, schedule.ErrInvalidAvailability) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeError(w, err)
		return
	}

	busyBlocks := schedule.BuildBusyBlocks(cache, schedule.BusyBlocksOptions{
		CurrentProjectRoot:         s.currentScheduleProjectRoot(),
		From:                       fromTime,
		To:                         toTime,
		IncludeProjectNames:        includeNamesReq,
		VerifiedLocalSingleUser:    verifiedLocal,
		ProjectNames:               projectNames,
		ExtraCurrentProjectEntries: s.standaloneVaultActiveBookings(),
	})

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, ScheduleAvailabilityResponse{
		Version:                availVersion,
		Availability:           avail,
		BusyBlocks:             busyBlocks,
		CanIncludeProjectNames: verifiedLocal,
	})
}

type putAvailabilityRequest struct {
	BaseVersion  *string         `json:"baseVersion"`
	Availability json.RawMessage `json:"availability"`
}

// maxaPutAvailability handles PUT /api/maxa/schedule/availability and PUT /p/{slug}/api/maxa/schedule/availability.
func (s *Server) maxaPutAvailability(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	var req putAvailabilityRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid JSON body: trailing content", http.StatusBadRequest)
		return
	}
	if req.BaseVersion == nil {
		http.Error(w, "baseVersion is required", http.StatusBadRequest)
		return
	}
	trimmedAvail := bytes.TrimSpace(req.Availability)
	if len(trimmedAvail) == 0 || bytes.Equal(trimmedAvail, []byte("null")) {
		http.Error(w, "availability object is required", http.StatusBadRequest)
		return
	}

	var (
		saved      schedule.AvailabilityConfig
		newVersion string
		err        error
	)
	if schedDir, ok := s.resolveGlobalScheduleDir(); ok {
		saved, newVersion, err = schedule.SaveAvailabilityToDir(
			schedDir,
			*req.BaseVersion,
			trimmedAvail,
			schedule.WithGlobalScheduleLock,
		)
	} else {
		saved, newVersion, err = schedule.SaveAvailability(s.resolveMaxaDataDir(), *req.BaseVersion, trimmedAvail)
	}
	if err != nil {
		var conflict *schedule.ConflictError
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"code":    "VERSION_CONFLICT",
				"version": conflict.Version,
			})
			return
		}
		if errors.Is(err, schedule.ErrInvalidAvailability) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":      newVersion,
		"availability": saved,
	})
}
