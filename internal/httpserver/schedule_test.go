package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/schedule"
	"github.com/ZenNotes/znserver/internal/vault"
)

func setupIsolatedMaxaProject(t *testing.T, name string) (projectRoot string, vaultRoot string) {
	t.Helper()
	projectRoot = filepath.Join(t.TempDir(), name)
	vaultRoot = filepath.Join(projectRoot, ".maxa")
	if err := os.MkdirAll(filepath.Join(vaultRoot, ".zennotes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultRoot, ".zennotes", "vault.json"), []byte(`{"primaryNotesLocation":"root","excludedPaths":["private/","tasks/hidden/"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return projectRoot, vaultRoot
}

func seedProjectTask(t *testing.T, vaultRoot, tag, taskDir, metaYAML, planMD, todoMD string) {
	t.Helper()
	dir := filepath.Join(vaultRoot, "tasks", tag, taskDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "_meta.yaml"), []byte(metaYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte(planMD), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "todo.md"), []byte(todoMD), 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedProjectMeeting(t *testing.T, vaultRoot, meetingID, content string) {
	t.Helper()
	dir := filepath.Join(vaultRoot, "meetings")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, meetingID+".md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMaxaScheduleSingleVaultEndpoints(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	projA, vaultA := setupIsolatedMaxaProject(t, "project-alpha")
	projB, vaultB := setupIsolatedMaxaProject(t, "project-beta")

	// Seed state.yaml and TaskAdmin tasks in projA.
	if err := os.MkdirAll(filepath.Join(vaultA, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultA, "tasks", "state.yaml"), []byte("currentTag: master\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	taskMeta := "# Header comment preserved\n" +
		"name: \"架构设计: Phase 3\"\n" +
		"description: \"实现日程中心 API\"\n" +
		"status: in-progress\n" +
		"priority: high\n" +
		"dependencies: [1]\n" +
		"created: \"2026-11-29T08:00:00.000Z\"\n" +
		"updated: \"2026-11-29T09:00:00.000Z\"\n" +
		"start_date: 2026-12-01\n" +
		"due_date: 2026-12-10\n" +
		"milestone: \"M3: Go API\"\n" +
		"blocked_by_meeting: 2026-12-02-arch-review\n" +
		"# Unknown field preserved\n" +
		"custom_owner: \"backend:core\"\n"
	seedProjectTask(
		t, vaultA, "master", "task_002", taskMeta,
		"# Plan\n- [x] 设计接口\n- [ ] 实现扫描器\n",
		"# Todo\n- [x] 单测\n- [-] 取消项\n- [ ] 集成测试\n",
	)
	seedProjectTask(t, vaultA, "hidden", "task_001", taskMeta, "", "")

	meetingBody := "\n# 会议议程\n\n保留正文内容  \n- 决策点 1\n"
	meetingRaw := "---\n" +
		"# frontmatter comment\n" +
		"title: \"核心架构评审\"\n" +
		"type: meeting\n" +
		"tags: [\"meetings/arch-review\", \"status/scheduled\"]\n" +
		"sources: []\n" +
		"status: scheduled\n" +
		"start_at: \"2026-12-02T10:00:00+08:00\"\n" +
		"end_at: \"2026-12-02T11:00:00+08:00\"\n" +
		"meeting_type: arch-review\n" +
		"manager_role: chief-architect\n" +
		"participants: [\"backend-engineer\"]\n" +
		"related_tasks: [\"master/task_002\"]\n" +
		"chat_save_id: \"save-abc\"\n" +
		"custom_note: \"keep-me\"\n" +
		"---" + meetingBody
	seedProjectMeeting(t, vaultA, "2026-12-02-arch-review", meetingRaw)
	seedProjectMeeting(t, vaultA, "2026-12-20-later", strings.ReplaceAll(strings.ReplaceAll(meetingRaw, "2026-12-02T10:00:00+08:00", "2026-12-20T10:00:00+08:00"), "2026-12-02T11:00:00+08:00", "2026-12-20T11:00:00+08:00"))
	seedProjectMeeting(t, vaultB, "2026-12-02-secret-beta", strings.ReplaceAll(meetingRaw, "核心架构评审", "绝密项目会议"))

	// Register projA and projB in isolated known-projects.json.
	known, _ := json.Marshal(map[string]any{
		"projects": map[string]any{
			projA: map[string]any{"root": projA},
			projB: map[string]any{"root": projB},
		},
	})
	if err := os.WriteFile(filepath.Join(dataDir, "known-projects.json"), known, 0o600); err != nil {
		t.Fatal(err)
	}

	v, err := vault.New(vaultA, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	s := New(v, nil, nil, config.Config{
		VaultPath:    vaultA,
		Bind:         "127.0.0.1:7878",
		AuthToken:    "schedule-test-token",
		MaxNoteBytes: 10 << 20,
		MaxaDataDir:  dataDir,
	})
	router := s.Router()

	doReq := func(method, path, body string, auth bool, remoteAddr string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if remoteAddr != "" {
			r.RemoteAddr = remoteAddr
		}
		if auth {
			r.Header.Set("Authorization", "Bearer schedule-test-token")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// 1. All schedule endpoints MUST return 401 when unauthenticated.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/maxa/schedule", ""},
		{"GET", "/api/maxa/schedule/availability", ""},
		{"PUT", "/api/maxa/schedule/availability", `{"baseVersion":"","availability":{}}`},
		{"PATCH", "/api/maxa/schedule/tasks/master/2", `{"baseVersion":"x","status":"done"}`},
		{"PATCH", "/api/maxa/schedule/meetings/2026-12-02-arch-review", `{"baseVersion":"x","status":"cancelled"}`},
	} {
		if w := doReq(tc.method, tc.path, tc.body, false, "127.0.0.1:50000"); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s = %d, want 401", tc.method, tc.path, w.Code)
		}
	}

	// 2. GET /api/maxa/schedule with date filter.
	res := doReq("GET", "/api/maxa/schedule?from=2026-12-01&to=2026-12-15", "", true, "127.0.0.1:50000")
	if res.Code != http.StatusOK {
		t.Fatalf("GET schedule = %d %s", res.Code, res.Body.String())
	}
	var snap ScheduleSnapshotResponse
	if err := json.Unmarshal(res.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.CurrentTag != "master" || snap.Tag != "master" || len(snap.Tags) != 1 || snap.Tags[0] != "master" {
		t.Fatalf("unexpected tags/current_tag (hidden should be excluded): %+v", snap)
	}
	if len(snap.Tasks) != 1 || snap.Tasks[0].ID != 2 || snap.Tasks[0].Milestone != "M3: Go API" {
		t.Fatalf("unexpected tasks: %+v", snap.Tasks)
	}
	if len(snap.Tasks[0].ChecklistGroups) != 2 {
		t.Fatalf("expected 2 checklist_groups (plan, todo), got %+v", snap.Tasks[0].ChecklistGroups)
	}
	planGrp := snap.Tasks[0].ChecklistGroups[0]
	todoGrp := snap.Tasks[0].ChecklistGroups[1]
	if planGrp.Source != "plan" || planGrp.Done != 1 || planGrp.Total != 2 {
		t.Fatalf("unexpected plan checklist group: %+v", planGrp)
	}
	if todoGrp.Source != "todo" || todoGrp.Done != 1 || todoGrp.Total != 2 {
		t.Fatalf("unexpected todo checklist group (cancelled excluded from total): %+v", todoGrp)
	}
	if len(snap.Meetings) != 1 || snap.Meetings[0].MeetingID != "2026-12-02-arch-review" || snap.Meetings[0].DisplayTitle != "核心架构评审" {
		t.Fatalf("unexpected filtered meetings: %+v", snap.Meetings)
	}

	// 3. PATCH /api/maxa/schedule/tasks/master/2: 409 conflict, 400 invalid date order, 200 update + clear.
	staleTaskPatch := `{"baseVersion":"deadbeef","status":"done"}`
	if w := doReq("PATCH", "/api/maxa/schedule/tasks/master/2", staleTaskPatch, true, "127.0.0.1:50000"); w.Code != http.StatusConflict {
		t.Fatalf("stale task PATCH = %d %s, want 409", w.Code, w.Body.String())
	}
	badDatesPatch, _ := json.Marshal(map[string]any{
		"baseVersion": snap.Tasks[0].MetaVersion,
		"start_date":  "2026-12-20",
		"due_date":    "2026-12-10",
	})
	if w := doReq("PATCH", "/api/maxa/schedule/tasks/master/2", string(badDatesPatch), true, "127.0.0.1:50000"); w.Code != http.StatusBadRequest {
		t.Fatalf("start_date > due_date PATCH = %d %s, want 400", w.Code, w.Body.String())
	}

	goodTaskPatch := `{"baseVersion":"` + snap.Tasks[0].MetaVersion + `","start_date":"2026-12-03","due_date":"2026-12-12","blocked_by_meeting":null,"status":"review"}`
	wTask := doReq("PATCH", "/api/maxa/schedule/tasks/master/2", goodTaskPatch, true, "127.0.0.1:50000")
	if wTask.Code != http.StatusOK {
		t.Fatalf("valid task PATCH = %d %s", wTask.Code, wTask.Body.String())
	}
	var updatedTask ScheduleTaskItem
	_ = json.Unmarshal(wTask.Body.Bytes(), &updatedTask)
	if updatedTask.StartDate != "2026-12-03" || updatedTask.DueDate != "2026-12-12" || updatedTask.BlockedByMeeting != "" || updatedTask.Status != "review" {
		t.Fatalf("unexpected updated task DTO: %+v", updatedTask)
	}
	diskMeta, _ := os.ReadFile(filepath.Join(vaultA, "tasks", "master", "task_002", "_meta.yaml"))
	diskMetaStr := string(diskMeta)
	if !strings.Contains(diskMetaStr, "# Header comment preserved") || !strings.Contains(diskMetaStr, `custom_owner: "backend:core"`) || strings.HasPrefix(diskMetaStr, "---") {
		t.Fatalf("task _meta.yaml round-trip failed on disk:\n%s", diskMetaStr)
	}

	// Excluded task tag returns 404.
	if w := doReq("PATCH", "/api/maxa/schedule/tasks/hidden/1", goodTaskPatch, true, "127.0.0.1:50000"); w.Code != http.StatusNotFound {
		t.Fatalf("excluded task PATCH = %d, want 404", w.Code)
	}

	// 4. PATCH /api/maxa/schedule/meetings/{meeting_id}: 409 conflict, 400 end<=start, 200 reschedule + body preservation + global-bookings refresh.
	if w := doReq("PATCH", "/api/maxa/schedule/meetings/2026-12-02-arch-review", `{"baseVersion":"stale","status":"cancelled"}`, true, "127.0.0.1:50000"); w.Code != http.StatusConflict {
		t.Fatalf("stale meeting PATCH = %d %s, want 409", w.Code, w.Body.String())
	}
	badMeetingPatch, _ := json.Marshal(map[string]any{
		"baseVersion": snap.Meetings[0].Version,
		"start_at":    "2026-12-02T15:00:00+08:00",
		"end_at":      "2026-12-02T14:00:00+08:00",
	})
	if w := doReq("PATCH", "/api/maxa/schedule/meetings/2026-12-02-arch-review", string(badMeetingPatch), true, "127.0.0.1:50000"); w.Code != http.StatusBadRequest {
		t.Fatalf("end<=start meeting PATCH = %d %s, want 400", w.Code, w.Body.String())
	}

	goodMeetingPatch, _ := json.Marshal(map[string]any{
		"baseVersion": snap.Meetings[0].Version,
		"start_at":    "2026-12-02T14:30:00+08:00",
		"end_at":      "2026-12-02T15:30:00+08:00",
		"status":      "in_progress",
	})
	wMeet := doReq("PATCH", "/api/maxa/schedule/meetings/2026-12-02-arch-review", string(goodMeetingPatch), true, "127.0.0.1:50000")
	if wMeet.Code != http.StatusOK {
		t.Fatalf("valid meeting PATCH = %d %s", wMeet.Code, wMeet.Body.String())
	}
	diskMeeting, _ := os.ReadFile(filepath.Join(vaultA, "meetings", "2026-12-02-arch-review.md"))
	if !strings.HasSuffix(string(diskMeeting), "---"+meetingBody) {
		t.Fatalf("meeting Markdown body changed!\n%s", string(diskMeeting))
	}
	if !strings.Contains(string(diskMeeting), "# frontmatter comment") || !strings.Contains(string(diskMeeting), `custom_note: "keep-me"`) {
		t.Fatalf("meeting frontmatter comment/custom key lost!\n%s", string(diskMeeting))
	}

	// Verify global-bookings.json was refreshed with the new start_at!
	bookingsRaw, err := os.ReadFile(filepath.Join(dataDir, "schedule", "global-bookings.json"))
	if err != nil {
		t.Fatalf("expected global-bookings.json to be refreshed: %v", err)
	}
	if !strings.Contains(string(bookingsRaw), "2026-12-02T14:30:00+08:00") {
		t.Fatalf("global-bookings.json missing updated start_at:\n%s", string(bookingsRaw))
	}

	// 5. GET /api/maxa/schedule/availability: default cross-project masking vs local single-user opt-in.
	wAvail := doReq("GET", "/api/maxa/schedule/availability?from=2026-12-02T00:00:00%2B08:00&to=2026-12-03T00:00:00%2B08:00", "", true, "127.0.0.1:50000")
	if wAvail.Code != http.StatusOK {
		t.Fatalf("GET availability = %d %s", wAvail.Code, wAvail.Body.String())
	}
	if strings.Contains(wAvail.Body.String(), "绝密项目会议") || strings.Contains(wAvail.Body.String(), "2026-12-02-secret-beta") || strings.Contains(wAvail.Body.String(), "project-beta") {
		t.Fatalf("default availability response leaked cross-project metadata: %s", wAvail.Body.String())
	}
	var availResp ScheduleAvailabilityResponse
	_ = json.Unmarshal(wAvail.Body.Bytes(), &availResp)
	if availResp.Version != "" || len(availResp.BusyBlocks) != 2 {
		t.Fatalf("unexpected availability response: %+v", availResp)
	}

	// Opt-in include_project_names=1 allowed for loopback peer.
	wLocalOptIn := doReq("GET", "/api/maxa/schedule/availability?from=2026-12-02T00:00:00%2B08:00&to=2026-12-03T00:00:00%2B08:00&include_project_names=1", "", true, "127.0.0.1:50000")
	if wLocalOptIn.Code != http.StatusOK {
		t.Fatalf("local opt-in GET availability = %d %s", wLocalOptIn.Code, wLocalOptIn.Body.String())
	}
	if !strings.Contains(wLocalOptIn.Body.String(), `"project_name":"project-beta"`) || strings.Contains(wLocalOptIn.Body.String(), "绝密项目会议") {
		t.Fatalf("local opt-in should include project_name ONLY (never title): %s", wLocalOptIn.Body.String())
	}

	// Opt-in include_project_names=1 DENIED for non-loopback peer (still masked!).
	wRemoteOptIn := doReq("GET", "/api/maxa/schedule/availability?from=2026-12-02T00:00:00%2B08:00&to=2026-12-03T00:00:00%2B08:00&include_project_names=1", "", true, "192.0.2.50:50000")
	if wRemoteOptIn.Code != http.StatusOK {
		t.Fatalf("remote opt-in GET availability = %d %s", wRemoteOptIn.Code, wRemoteOptIn.Body.String())
	}
	if strings.Contains(wRemoteOptIn.Body.String(), "project-beta") || strings.Contains(wRemoteOptIn.Body.String(), "绝密项目会议") {
		t.Fatalf("non-loopback request must NOT receive cross-project project_name: %s", wRemoteOptIn.Body.String())
	}

	// 6. PUT /api/maxa/schedule/availability: create, 0600 permissions, 409 conflict.
	putBody := `{"baseVersion":"","availability":{"version":1,"timezone":"Asia/Shanghai","weekly_hours":{"mon":[{"start":"09:00","end":"12:00"}]},"focus_blocks":[],"date_overrides":{},"buffer_minutes":10,"reminder_lead_minutes":[15,5]}}`
	wPut := doReq("PUT", "/api/maxa/schedule/availability", putBody, true, "127.0.0.1:50000")
	if wPut.Code != http.StatusOK {
		t.Fatalf("PUT availability = %d %s", wPut.Code, wPut.Body.String())
	}
	var putResp struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(wPut.Body.Bytes(), &putResp)
	if len(putResp.Version) != 64 {
		t.Fatalf("expected 64-char sha256 version, got %q", putResp.Version)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(schedule.AvailabilityPath(dataDir))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("availability.yaml perm = %v (err=%v), want 0600", st.Mode().Perm(), err)
		}
	}
	// Repeat with empty stale baseVersion -> 409 with current version.
	wPutConflict := doReq("PUT", "/api/maxa/schedule/availability", putBody, true, "127.0.0.1:50000")
	if wPutConflict.Code != http.StatusConflict || !strings.Contains(wPutConflict.Body.String(), putResp.Version) {
		t.Fatalf("stale PUT availability = %d %s, want 409 with %q", wPutConflict.Code, wPutConflict.Body.String(), putResp.Version)
	}
}

func TestMaxaScheduleMultiProjectHostIsolationAndMasking(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	projA, vaultA := setupIsolatedMaxaProject(t, "alpha-proj")
	projB, vaultB := setupIsolatedMaxaProject(t, "beta-proj")
	// Resolve symlinks for canonical project_root requirement in parseProjectRegistry.
	if resolved, err := filepath.EvalSymlinks(projA); err == nil {
		projA = resolved
		vaultA = filepath.Join(projA, ".maxa")
	}
	if resolved, err := filepath.EvalSymlinks(projB); err == nil {
		projB = resolved
		vaultB = filepath.Join(projB, ".maxa")
	}

	meetingTemplate := func(title, startAt, endAt string) string {
		return "---\n" +
			"title: \"" + title + "\"\n" +
			"type: meeting\n" +
			"tags: [\"meetings/sync\", \"status/scheduled\"]\n" +
			"sources: []\n" +
			"status: scheduled\n" +
			"start_at: \"" + startAt + "\"\n" +
			"end_at: \"" + endAt + "\"\n" +
			"meeting_type: sync\n" +
			"manager_role: chief-architect\n" +
			"participants: [\"backend-engineer\"]\n" +
			"related_tasks: []\n" +
			"chat_save_id: \"\"\n" +
			"---\n\n正文\n"
	}
	seedProjectMeeting(t, vaultA, "2026-12-05-alpha", meetingTemplate("Alpha 评审", "2026-12-05T10:00:00+08:00", "2026-12-05T11:00:00+08:00"))
	seedProjectMeeting(t, vaultB, "2026-12-05-beta", meetingTemplate("Beta 机密评审", "2026-12-05T14:00:00+08:00", "2026-12-05T15:00:00+08:00"))

	projectsFile := filepath.Join(t.TempDir(), "projects.json")
	regPayload, _ := json.Marshal(map[string]any{
		"schema": 1,
		"projects": []map[string]any{
			{"project_id": "alpha", "slug": "alpha", "name": "Alpha Workspace", "project_root": projA, "enabled": true},
			{"project_id": "beta", "slug": "beta", "name": "Beta Workspace", "project_root": projB, "enabled": true},
		},
	})
	if err := os.WriteFile(projectsFile, regPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	hostSrv, err := NewMultiProject(nil, config.Config{
		MultiProject:   true,
		ProjectsFile:   projectsFile,
		Bind:           "127.0.0.1:7878",
		AuthToken:      "multi-test-token",
		DisableWatcher: true,
		MaxNoteBytes:   10 << 20,
		MaxaDataDir:    dataDir,
	})
	if err != nil {
		t.Fatalf("NewMultiProject failed: %v", err)
	}
	defer hostSrv.Close()
	router := hostSrv.Router()

	doReq := func(method, path, body string, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:51234"
		if auth {
			r.Header.Set("Authorization", "Bearer multi-test-token")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// Unauthenticated rejected at both host and project levels.
	for _, p := range []string{"/api/maxa/schedule/availability", "/p/alpha/api/maxa/schedule", "/p/alpha/api/maxa/schedule/availability"} {
		if w := doReq("GET", p, "", false); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", p, w.Code)
		}
	}

	// Host-level /api/maxa/schedule/availability masks ALL projects by default (no bound project).
	wHost := doReq("GET", "/api/maxa/schedule/availability?from=2026-12-05T00:00:00%2B08:00&to=2026-12-06T00:00:00%2B08:00", "", true)
	if wHost.Code != http.StatusOK {
		t.Fatalf("host availability = %d %s", wHost.Code, wHost.Body.String())
	}
	for _, leak := range []string{"Alpha 评审", "Beta 机密评审", "2026-12-05-alpha", "2026-12-05-beta", "Alpha Workspace", "Beta Workspace"} {
		if strings.Contains(wHost.Body.String(), leak) {
			t.Fatalf("host availability leaked %q: %s", leak, wHost.Body.String())
		}
	}

	// Project-scoped /p/alpha/api/maxa/schedule/availability shows alpha as current and masks beta.
	wAlphaAvail := doReq("GET", "/p/alpha/api/maxa/schedule/availability?from=2026-12-05T00:00:00%2B08:00&to=2026-12-06T00:00:00%2B08:00", "", true)
	if wAlphaAvail.Code != http.StatusOK {
		t.Fatalf("alpha availability = %d %s", wAlphaAvail.Code, wAlphaAvail.Body.String())
	}
	if !strings.Contains(wAlphaAvail.Body.String(), "Alpha 评审") {
		t.Fatalf("alpha availability missing current project meeting: %s", wAlphaAvail.Body.String())
	}
	for _, leak := range []string{"Beta 机密评审", "2026-12-05-beta", "Beta Workspace", projB} {
		if strings.Contains(wAlphaAvail.Body.String(), leak) {
			t.Fatalf("alpha availability leaked beta metadata %q: %s", leak, wAlphaAvail.Body.String())
		}
	}

	// Project-scoped with include_project_names=1 on loopback shows Beta's human display name from projects.json ONLY.
	wAlphaNames := doReq("GET", "/p/alpha/api/maxa/schedule/availability?from=2026-12-05T00:00:00%2B08:00&to=2026-12-06T00:00:00%2B08:00&include_project_names=1", "", true)
	if wAlphaNames.Code != http.StatusOK {
		t.Fatalf("alpha availability with names = %d %s", wAlphaNames.Code, wAlphaNames.Body.String())
	}
	if !strings.Contains(wAlphaNames.Body.String(), `"project_name":"Beta Workspace"`) || strings.Contains(wAlphaNames.Body.String(), "Beta 机密评审") {
		t.Fatalf("alpha opt-in names response wrong: %s", wAlphaNames.Body.String())
	}

	// Project-scoped /p/alpha/api/maxa/schedule is strictly bound to alpha's Vault.
	wAlphaSched := doReq("GET", "/p/alpha/api/maxa/schedule", "", true)
	if wAlphaSched.Code != http.StatusOK {
		t.Fatalf("alpha schedule = %d %s", wAlphaSched.Code, wAlphaSched.Body.String())
	}
	if !strings.Contains(wAlphaSched.Body.String(), "2026-12-05-alpha") || strings.Contains(wAlphaSched.Body.String(), "2026-12-05-beta") {
		t.Fatalf("alpha schedule violated project Vault isolation: %s", wAlphaSched.Body.String())
	}

	// PUT /api/maxa/schedule/availability works at host level and is visible at /p/alpha.
	putHost := doReq("PUT", "/api/maxa/schedule/availability", `{"baseVersion":"","availability":{"version":1,"timezone":"Asia/Shanghai","weekly_hours":{"mon":[{"start":"09:00","end":"12:00"}]},"buffer_minutes":10,"reminder_lead_minutes":[15]}}`, true)
	if putHost.Code != http.StatusOK {
		t.Fatalf("host PUT availability = %d %s", putHost.Code, putHost.Body.String())
	}
	wAlphaAfter := doReq("GET", "/p/alpha/api/maxa/schedule/availability", "", true)
	var afterResp ScheduleAvailabilityResponse
	_ = json.Unmarshal(wAlphaAfter.Body.Bytes(), &afterResp)
	if afterResp.Version == "" || afterResp.Availability.Timezone != "Asia/Shanghai" {
		t.Fatalf("alpha did not observe host availability update: %+v", afterResp)
	}
}

func TestMaxaScheduleChecklistSyntaxKeywordSymlinksAndCrossMidnightFilter(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	// Configure availability.yaml timezone to Asia/Shanghai (+08:00).
	_, _, err := schedule.SaveAvailability(dataDir, "", []byte(`{
		"version": 1,
		"timezone": "Asia/Shanghai",
		"weekly_hours": {"mon": [{"start": "09:00", "end": "18:00"}]},
		"focus_blocks": [],
		"date_overrides": {},
		"buffer_minutes": 10,
		"reminder_lead_minutes": [15]
	}`))
	if err != nil {
		t.Fatalf("SaveAvailability failed: %v", err)
	}

	_, vaultRoot := setupIsolatedMaxaProject(t, "tz-and-todoseq")
	if err := os.MkdirAll(filepath.Join(vaultRoot, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultRoot, "tasks", "state.yaml"), []byte("currentTag: master\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	taskMeta := "name: \"TODOseq & Symlink Task\"\n" +
		"description: \"\"\n" +
		"status: in-progress\n" +
		"priority: high\n" +
		"dependencies: []\n" +
		"created: \"2026-11-29T08:00:00.000Z\"\n" +
		"updated: \"2026-11-29T08:00:00.000Z\"\n"
	seedProjectTask(
		t, vaultRoot, "master", "task_001", taskMeta,
		"# Plan\n- [ ] TODO 实现跨午夜过滤\n- [ ] 普通复选框\n",
		"# Todo\n- [/] DOING 联调甘特图\n",
	)

	makeMeeting := func(title, startAt, endAt string) string {
		return "---\n" +
			"title: \"" + title + "\"\n" +
			"type: meeting\n" +
			"tags: [\"meetings/sync\", \"status/scheduled\"]\n" +
			"sources: []\n" +
			"status: scheduled\n" +
			"start_at: \"" + startAt + "\"\n" +
			"end_at: \"" + endAt + "\"\n" +
			"meeting_type: sync\n" +
			"manager_role: chief-architect\n" +
			"participants: [\"backend-engineer\"]\n" +
			"related_tasks: []\n" +
			"chat_save_id: \"\"\n" +
			"---\n\n正文\n"
	}

	// Stored in UTC: 2026-12-01T16:30:00Z..17:30:00Z == 2026-12-02 00:30..01:30 Asia/Shanghai.
	seedProjectMeeting(t, vaultRoot, "2026-12-02-utc-early", makeMeeting("UTC 凌晨评审", "2026-12-01T16:30:00Z", "2026-12-01T17:30:00Z"))
	// Spans local midnight: 2026-12-01T15:30:00Z..16:30:00Z == 2026-12-01 23:30..2026-12-02 00:30 Asia/Shanghai.
	seedProjectMeeting(t, vaultRoot, "2026-12-01-midnight-span", makeMeeting("跨午夜评审", "2026-12-01T15:30:00Z", "2026-12-01T16:30:00Z"))

	// Symlinked meeting files (both external and intra-vault) MUST be ignored on GET and rejected on PATCH.
	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "outside-meeting.md")
		if err := os.WriteFile(outside, []byte(makeMeeting("外部符号链接会议", "2026-12-02T02:00:00Z", "2026-12-02T03:00:00Z")), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(vaultRoot, "meetings", "2026-12-02-sym-link.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(vaultRoot, "meetings", "2026-12-02-utc-early.md"), filepath.Join(vaultRoot, "meetings", "2026-12-02-sym-internal.md")); err != nil {
			t.Fatal(err)
		}
	}

	v, err := vault.New(vaultRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	s := New(v, nil, nil, config.Config{
		VaultPath:    vaultRoot,
		Bind:         "127.0.0.1:7878",
		AuthToken:    "test-token",
		MaxNoteBytes: 10 << 20,
		MaxaDataDir:  dataDir,
	})
	router := s.Router()

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50000"
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// Query 2026-12-02 in Asia/Shanghai: MUST include BOTH utc-early and midnight-span, and exclude symlinked meeting.
	wDec2 := doReq("GET", "/api/maxa/schedule?from=2026-12-02&to=2026-12-02", "")
	if wDec2.Code != http.StatusOK {
		t.Fatalf("GET Dec 2 schedule = %d %s", wDec2.Code, wDec2.Body.String())
	}
	var snapDec2 ScheduleSnapshotResponse
	if err := json.Unmarshal(wDec2.Body.Bytes(), &snapDec2); err != nil {
		t.Fatal(err)
	}

	// Verify syntax & keyword on ScheduleChecklistItem.
	if len(snapDec2.Tasks) != 1 || len(snapDec2.Tasks[0].ChecklistGroups) != 2 {
		t.Fatalf("unexpected tasks/groups: %+v", snapDec2.Tasks)
	}
	planItems := snapDec2.Tasks[0].ChecklistGroups[0].Items
	if len(planItems) != 2 {
		t.Fatalf("expected 2 plan items, got %+v", planItems)
	}
	if planItems[0].Syntax != "todoseq" || planItems[0].Keyword != "TODO" {
		t.Fatalf("expected todoseq/TODO on first plan item, got %+v", planItems[0])
	}
	if planItems[1].Syntax != "" || planItems[1].Keyword != "" {
		t.Fatalf("expected empty syntax/keyword on plain checkbox, got %+v", planItems[1])
	}
	todoItems := snapDec2.Tasks[0].ChecklistGroups[1].Items
	if len(todoItems) != 1 || todoItems[0].Syntax != "todoseq" || todoItems[0].Keyword != "DOING" {
		t.Fatalf("expected todoseq/DOING on todo item, got %+v", todoItems)
	}

	// Verify Dec 2 meetings (chronological order: midnight-span at 15:30Z before utc-early at 16:30Z).
	if len(snapDec2.Meetings) != 2 || snapDec2.Meetings[0].MeetingID != "2026-12-01-midnight-span" || snapDec2.Meetings[1].MeetingID != "2026-12-02-utc-early" {
		t.Fatalf("expected both cross-midnight meetings on 2026-12-02 (no symlink), got %+v", snapDec2.Meetings)
	}

	// Query 2026-12-01 in Asia/Shanghai: MUST include midnight-span ONLY, and exclude utc-early (which starts 00:30+08 on Dec 2).
	wDec1 := doReq("GET", "/api/maxa/schedule?from=2026-12-01&to=2026-12-01", "")
	if wDec1.Code != http.StatusOK {
		t.Fatalf("GET Dec 1 schedule = %d %s", wDec1.Code, wDec1.Body.String())
	}
	var snapDec1 ScheduleSnapshotResponse
	_ = json.Unmarshal(wDec1.Body.Bytes(), &snapDec1)
	if len(snapDec1.Meetings) != 1 || snapDec1.Meetings[0].MeetingID != "2026-12-01-midnight-span" {
		t.Fatalf("expected only midnight-span on 2026-12-01 in Asia/Shanghai, got %+v", snapDec1.Meetings)
	}

	// PATCH against external symlink (400 path escape) and intra-vault symlink (409 non-regular) MUST both be rejected.
	if runtime.GOOS != "windows" {
		wExtPatch := doReq("PATCH", "/api/maxa/schedule/meetings/2026-12-02-sym-link", `{"baseVersion":"abc","status":"cancelled"}`)
		if wExtPatch.Code != http.StatusBadRequest {
			t.Fatalf("PATCH external symlinked meeting = %d %s, want 400", wExtPatch.Code, wExtPatch.Body.String())
		}
		wIntPatch := doReq("PATCH", "/api/maxa/schedule/meetings/2026-12-02-sym-internal", `{"baseVersion":"abc","status":"cancelled"}`)
		if wIntPatch.Code != http.StatusConflict {
			t.Fatalf("PATCH internal symlinked meeting = %d %s, want 409", wIntPatch.Code, wIntPatch.Body.String())
		}
	}
}

func TestMaxaScheduleWorkflowV3TaskAndMeetingFields(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	_, vaultRoot := setupIsolatedMaxaProject(t, "v3-schedule")
	if err := os.MkdirAll(filepath.Join(vaultRoot, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultRoot, "tasks", "state.yaml"), []byte("currentTag: master\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	taskMeta := "# v3 orchestrated task\n" +
		"name: \"Workflow v3 调度切片\"\n" +
		"description: \"验证 dual-mode 字段\"\n" +
		"status: in-progress\n" +
		"priority: high\n" +
		"dependencies: []\n" +
		"created: \"2026-12-16T00:00:00.000Z\"\n" +
		"updated: \"2026-12-16T01:00:00.000Z\"\n" +
		"pipeline_ref: \"workflow-v3-refactor#P2a\"\n" +
		"execution_mode: orchestrated\n" +
		"owner_role: orchestrator\n" +
		"participants: [backend-engineer, frontend-engineer, reviewer]\n"
	seedProjectTask(t, vaultRoot, "master", "task_001", taskMeta, "# Plan\n", "- [ ] Todo\n")
	seedProjectMeeting(t, vaultRoot, "2026-12-16-spec-review",
		"---\ntitle: \"v3 规格评审\"\ntype: meeting\ntags: [\"meetings/spec-review\", \"status/scheduled\"]\nsources: []\nstatus: scheduled\nstart_at: \"2026-12-16T10:00:00+08:00\"\nend_at: \"2026-12-16T11:00:00+08:00\"\nmeeting_type: spec-review\nmanager_role: chief-architect\nparticipants: [\"backend-engineer\"]\nrelated_tasks: [\"master/task_001\"]\npipeline_ref: \"workflow-v3-refactor#P2a\"\n---\n\n正文\n",
	)

	v, err := vault.New(vaultRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	s := New(v, nil, nil, config.Config{
		VaultPath:    vaultRoot,
		Bind:         "127.0.0.1:7878",
		AuthToken:    "v3-sched-token",
		MaxNoteBytes: 10 << 20,
		MaxaDataDir:  dataDir,
	})
	router := s.Router()

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50000"
		r.Header.Set("Authorization", "Bearer v3-sched-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	wGet := doReq("GET", "/api/maxa/schedule", "")
	if wGet.Code != http.StatusOK {
		t.Fatalf("GET /api/maxa/schedule = %d %s", wGet.Code, wGet.Body.String())
	}
	var snap ScheduleSnapshotResponse
	if err := json.Unmarshal(wGet.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(snap.Tasks))
	}
	tk := snap.Tasks[0]
	if tk.PipelineRef != "workflow-v3-refactor#P2a" || tk.ExecutionMode != "orchestrated" || tk.OwnerRole != "orchestrator" || len(tk.Participants) != 3 {
		t.Fatalf("unexpected v3 task fields: %+v", tk)
	}
	if len(snap.Meetings) != 1 || snap.Meetings[0].PipelineRef != "workflow-v3-refactor#P2a" {
		t.Fatalf("unexpected v3 meeting fields: %+v", snap.Meetings)
	}

	// PATCH pipeline_ref to another v3 node preserves execution_mode, owner_role, participants.
	patchBody := `{"baseVersion":"` + tk.MetaVersion + `","pipeline_ref":"workflow-v3-refactor#P3"}`
	wPatch := doReq("PATCH", "/api/maxa/schedule/tasks/master/1", patchBody)
	if wPatch.Code != http.StatusOK {
		t.Fatalf("PATCH v3 pipeline_ref = %d %s", wPatch.Code, wPatch.Body.String())
	}
	var updated ScheduleTaskItem
	_ = json.Unmarshal(wPatch.Body.Bytes(), &updated)
	if updated.PipelineRef != "workflow-v3-refactor#P3" || updated.ExecutionMode != "orchestrated" || len(updated.Participants) != 3 {
		t.Fatalf("unexpected updated task DTO: %+v", updated)
	}
	rawDisk, _ := os.ReadFile(filepath.Join(vaultRoot, "tasks", "master", "task_001", "_meta.yaml"))
	if !strings.Contains(string(rawDisk), `pipeline_ref: "workflow-v3-refactor#P3"`) || !strings.Contains(string(rawDisk), "participants: [backend-engineer, frontend-engineer, reviewer]") {
		t.Fatalf("unexpected _meta.yaml on disk:\n%s", string(rawDisk))
	}
}
