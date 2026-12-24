package schedule

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
)

func TestResolveMaxaDataDirPrecedence(t *testing.T) {
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "/tmp/zn-maxa-env")
	t.Setenv("MAXA_DATA_DIR", "/tmp/maxa-env")
	t.Setenv("XDG_DATA_HOME", "/tmp/xdg-data")
	t.Setenv("NVIM_APPNAME", "nvim-custom")

	if got := config.ResolveMaxaDataDir("/tmp/explicit-cli"); got != "/tmp/explicit-cli" {
		t.Fatalf("explicit precedence failed: got %q", got)
	}
	if got := config.ResolveMaxaDataDir(""); got != "/tmp/zn-maxa-env" {
		t.Fatalf("ZENNOTES_MAXA_DATA_DIR precedence failed: got %q", got)
	}

	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")
	if got := config.ResolveMaxaDataDir(""); got != "/tmp/maxa-env" {
		t.Fatalf("MAXA_DATA_DIR precedence failed: got %q", got)
	}

	t.Setenv("MAXA_DATA_DIR", "")
	wantDefault := filepath.Join("/tmp/xdg-data", "nvim-custom", "maxa")
	if got := config.ResolveMaxaDataDir(""); got != wantDefault {
		t.Fatalf("XDG/NVIM default failed: got %q, want %q", got, wantDefault)
	}
}

func TestAvailabilityValidationPermissionsAndConflicts(t *testing.T) {
	dataDir := t.TempDir()

	// Missing availability.yaml returns defaults with empty version "".
	avail, ver, exists, err := LoadAvailability(dataDir)
	if err != nil {
		t.Fatalf("LoadAvailability default failed: %v", err)
	}
	if exists || ver != "" || avail.Version != 1 || avail.BufferMinutes != 10 {
		t.Fatalf("unexpected default availability: exists=%v ver=%q avail=%+v", exists, ver, avail)
	}

	validJSON := []byte(`{
		"version": 1,
		"timezone": "Asia/Shanghai",
		"weekly_hours": {
			"mon": [{"start": "09:00", "end": "12:00"}, {"start": "14:00", "end": "18:00"}],
			"tue": [{"start": "09:30", "end": "17:30"}]
		},
		"focus_blocks": [
			{"days": ["mon", "wed"], "start": "10:00", "end": "11:00", "label": "Deep Work"}
		],
		"date_overrides": {
			"2026-12-25": {"unavailable": true, "reason": "Holiday"}
		},
		"buffer_minutes": 15,
		"reminder_lead_minutes": [30, 10, 5]
	}`)

	saved, newVer, err := SaveAvailability(dataDir, "", validJSON)
	if err != nil {
		t.Fatalf("SaveAvailability failed: %v", err)
	}
	if len(newVer) != 64 || saved.Timezone != "Asia/Shanghai" || saved.BufferMinutes != 15 {
		t.Fatalf("unexpected saved result: ver=%q saved=%+v", newVer, saved)
	}

	// Verify 0700 directory and 0600 file permissions on Unix.
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Join(dataDir, "schedule"))
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("schedule dir mode = %o, want 0700", perm)
		}
		fileInfo, err := os.Stat(AvailabilityPath(dataDir))
		if err != nil {
			t.Fatal(err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("availability.yaml mode = %o, want 0600", perm)
		}
	}

	// Verify PyYAML 1.1 safe quoting for YYYY-MM-DD keys and HH:MM times on disk.
	rawYAML, err := os.ReadFile(AvailabilityPath(dataDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"2026-12-25":`, `start: "09:00"`, `end: "12:00"`, `start: "10:00"`} {
		if !containsString(string(rawYAML), want) {
			t.Fatalf("expected quoted scalar %s in availability.yaml for PyYAML compatibility:\n%s", want, string(rawYAML))
		}
	}

	// Reload matches saved version and config.
	reloaded, reloadVer, exists, err := LoadAvailability(dataDir)
	if err != nil || !exists || reloadVer != newVer || reloaded.Timezone != "Asia/Shanghai" {
		t.Fatalf("reload mismatch: err=%v exists=%v ver=%q want=%q", err, exists, reloadVer, newVer)
	}

	// Stale baseVersion must fail with ConflictError without overwriting disk.
	staleJSON := []byte(`{"version":1,"timezone":"UTC","weekly_hours":{},"buffer_minutes":5,"reminder_lead_minutes":[10]}`)
	_, _, err = SaveAvailability(dataDir, "0000000000000000000000000000000000000000000000000000000000000000", staleJSON)
	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Version != newVer {
		t.Fatalf("expected ConflictError with current version %q, got %v", newVer, err)
	}
	afterConflict, afterVer, _, err := LoadAvailability(dataDir)
	if err != nil || afterVer != newVer || afterConflict.Timezone != "Asia/Shanghai" {
		t.Fatalf("stale write mutated file: ver=%q tz=%q", afterVer, afterConflict.Timezone)
	}

	// Invalid payloads must be rejected.
	invalidCases := []struct {
		name string
		raw  string
	}{
		{"wrong_version", `{"version":2,"timezone":"UTC","weekly_hours":{}}`},
		{"bad_timezone", `{"version":1,"timezone":"Mars/Olympus","weekly_hours":{}}`},
		{"local_timezone", `{"version":1,"timezone":"Local","weekly_hours":{}}`},
		{"bad_weekday", `{"version":1,"timezone":"UTC","weekly_hours":{"monday":[]}}`},
		{"start_ge_end", `{"version":1,"timezone":"UTC","weekly_hours":{"mon":[{"start":"12:00","end":"12:00"}]}}`},
		{"buffer_too_large", `{"version":1,"timezone":"UTC","weekly_hours":{},"buffer_minutes":121}`},
		{"buffer_negative", `{"version":1,"timezone":"UTC","weekly_hours":{},"buffer_minutes":-1}`},
		{"dup_leads", `{"version":1,"timezone":"UTC","weekly_hours":{},"reminder_lead_minutes":[15,15]}`},
		{"zero_lead", `{"version":1,"timezone":"UTC","weekly_hours":{},"reminder_lead_minutes":[0]}`},
		{"unknown_field", `{"version":1,"timezone":"UTC","weekly_hours":{},"extra":1}`},
		{"bad_override_date", `{"version":1,"timezone":"UTC","weekly_hours":{},"date_overrides":{"2026-02-30":{"unavailable":true}}}`},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, _, err := SaveAvailability(dataDir, newVer, []byte(tc.raw)); !errors.Is(err, ErrInvalidAvailability) {
				t.Fatalf("case %s: expected ErrInvalidAvailability, got %v", tc.name, err)
			}
		})
	}
}

func writeTestMeeting(t *testing.T, projectRoot, meetingID, title, status, startAt, endAt string) string {
	t.Helper()
	dir := filepath.Join(projectRoot, ".maxa", "meetings")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, meetingID+".md")
	content := "---\n" +
		"title: \"" + title + "\"\n" +
		"type: meeting\n" +
		"tags: [\"meetings/review\", \"status/" + status + "\"]\n" +
		"sources: []\n" +
		"status: " + status + "\n" +
		"start_at: \"" + startAt + "\"\n" +
		"end_at: \"" + endAt + "\"\n" +
		"meeting_type: review\n" +
		"manager_role: chief-architect\n" +
		"participants: [\"backend-engineer\"]\n" +
		"related_tasks: [\"master/task_001\"]\n" +
		"chat_save_id: \"\"\n" +
		"---\n\n会议纪要正文\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBookingsSelfHealReceiptsAndCrossProjectMasking(t *testing.T) {
	dataDir := t.TempDir()
	projA := filepath.Join(t.TempDir(), "alpha-app")
	projB := filepath.Join(t.TempDir(), "secret-beta")
	staleProj := filepath.Join(t.TempDir(), "deleted-project")

	mA := writeTestMeeting(t, projA, "2026-12-02-alpha-sync", "Alpha 架构同步", "scheduled", "2026-12-02T10:00:00+08:00", "2026-12-02T11:00:00+08:00")
	mB := writeTestMeeting(t, projB, "2026-12-02-secret-merger", "绝密并购评审", "in_progress", "2026-12-02T14:00:00+08:00", "2026-12-02T15:00:00+08:00")
	_ = writeTestMeeting(t, projB, "2026-12-02-done-item", "已完成会议", "completed", "2026-12-02T16:00:00+08:00", "2026-12-02T17:00:00+08:00")

	// Seed known-projects.json including a deleted/missing project root.
	knownPayload, _ := json.Marshal(map[string]any{
		"projects": map[string]any{
			projA:     map[string]any{"root": projA},
			projB:     map[string]any{"root": projB},
			staleProj: map[string]any{"root": staleProj},
		},
	})
	if err := os.WriteFile(filepath.Join(dataDir, "known-projects.json"), knownPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed reminder-receipts.json to prove sent_reminders survive cache rebuilds.
	sdir, err := ScheduleDir(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	receiptKey := projA + "|2026-12-02-alpha-sync|2026-12-02T10:00:00+08:00|15"
	receiptsJSON, _ := json.Marshal(map[string]any{
		"version":        1,
		"sent_reminders": map[string]string{receiptKey: "2026-12-02T09:45:00Z"},
	})
	if err := os.WriteFile(filepath.Join(sdir, "reminder-receipts.json"), receiptsJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	cache, _, err := SelfHealBookings(dataDir, ReconcileOptions{
		ProjectNames: map[string]string{projB: "Beta Portal"},
	})
	if err != nil {
		t.Fatalf("SelfHealBookings failed: %v", err)
	}
	if len(cache.Projects) != 2 {
		t.Fatalf("expected 2 valid projects (stale pruned), got %v", cache.Projects)
	}
	if len(cache.Bookings) != 2 {
		t.Fatalf("expected 2 active bookings (completed excluded), got %+v", cache.Bookings)
	}
	if cache.SentReminders[receiptKey] != "2026-12-02T09:45:00Z" {
		t.Fatalf("sent_reminders lost across rebuild: %+v", cache.SentReminders)
	}

	// 1. Default cross-project masking (include_project_names=false).
	fromT, _ := time.Parse(time.RFC3339, "2026-12-02T00:00:00+08:00")
	toT, _ := time.Parse(time.RFC3339, "2026-12-03T00:00:00+08:00")
	blocks := BuildBusyBlocks(cache, BusyBlocksOptions{
		CurrentProjectRoot:      projA,
		From:                    &fromT,
		To:                      &toT,
		IncludeProjectNames:     false,
		VerifiedLocalSingleUser: true,
		ProjectNames:            map[string]string{projB: "Beta Portal"},
	})
	if len(blocks) != 2 {
		t.Fatalf("expected 2 busy blocks, got %+v", blocks)
	}
	rawJSON, _ := json.Marshal(blocks)
	rawStr := string(rawJSON)
	for _, forbidden := range []string{"绝密并购评审", "2026-12-02-secret-merger", "secret-beta", "Beta Portal", "backend-engineer", "master/task_001"} {
		if containsString(rawStr, forbidden) {
			t.Fatalf("cross-project secret leaked in default masked busy_blocks: %q in %s", forbidden, rawStr)
		}
	}
	// Verify exact JSON keys of cross-project block.
	var decoded []map[string]any
	_ = json.Unmarshal(rawJSON, &decoded)
	cross := decoded[1]
	if cross["is_current_project"] != false || cross["status"] != "busy" || len(cross) != 4 {
		t.Fatalf("cross-project block must emit ONLY {start_at,end_at,status:\"busy\",is_current_project:false}, got %+v", cross)
	}
	if decoded[0]["is_current_project"] != true || decoded[0]["meeting_id"] != "2026-12-02-alpha-sync" {
		t.Fatalf("current-project block missing metadata: %+v", decoded[0])
	}

	// 2. Opt-in include_project_names=true MUST still mask when VerifiedLocalSingleUser=false.
	blocksRemote := BuildBusyBlocks(cache, BusyBlocksOptions{
		CurrentProjectRoot:      projA,
		IncludeProjectNames:     true,
		VerifiedLocalSingleUser: false,
		ProjectNames:            map[string]string{projB: "Beta Portal"},
	})
	if blocksRemote[1].ProjectName != "" {
		t.Fatalf("non-local mode leaked project_name: %+v", blocksRemote[1])
	}

	// 3. Opt-in include_project_names=true in verified local single-user mode emits human name ONLY.
	blocksLocal := BuildBusyBlocks(cache, BusyBlocksOptions{
		CurrentProjectRoot:      projA,
		IncludeProjectNames:     true,
		VerifiedLocalSingleUser: true,
		ProjectNames:            map[string]string{projB: "Beta Portal"},
	})
	if blocksLocal[1].ProjectName != "Beta Portal" || blocksLocal[1].Title != "" || blocksLocal[1].MeetingID != "" || blocksLocal[1].NotePath != "" {
		t.Fatalf("unexpected local opt-in block: %+v", blocksLocal[1])
	}

	// 4. External disk delete & concurrent flock self-healing.
	if err := os.Remove(mB); err != nil {
		t.Fatal(err)
	}
	_ = mA
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, rerr := SelfHealBookings(dataDir, ReconcileOptions{})
			if rerr != nil {
				errs <- rerr
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent SelfHealBookings failed: %v", e)
	}

	afterDelete, _, err := SelfHealBookings(dataDir, ReconcileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterDelete.Bookings) != 1 || afterDelete.Bookings[0].MeetingID != "2026-12-02-alpha-sync" {
		t.Fatalf("deleted meeting was not pruned on self-heal: %+v", afterDelete.Bookings)
	}
	if afterDelete.SentReminders[receiptKey] != "2026-12-02T09:45:00Z" {
		t.Fatalf("sent_reminders lost after concurrent rebuild")
	}
}

func TestScheduleSymlinkAndNonRegularRejection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink tests require Unix symlink permissions")
	}

	// 1. <data_dir>/schedule as symlink MUST be rejected by ScheduleDir, WithScheduleLock, LoadAvailability, and SelfHealBookings.
	t.Run("schedule_dir_symlink", func(t *testing.T) {
		dataDir := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dataDir, "schedule")); err != nil {
			t.Fatal(err)
		}
		if _, err := ScheduleDir(dataDir, true); err == nil {
			t.Fatal("ScheduleDir should reject symlinked schedule dir")
		}
		if err := WithScheduleLock(dataDir, func() error { return nil }); err == nil {
			t.Fatal("WithScheduleLock should reject symlinked schedule dir")
		}
		if _, _, _, err := LoadAvailability(dataDir); err == nil {
			t.Fatal("LoadAvailability should reject symlinked schedule dir")
		}
		if _, _, err := SelfHealBookings(dataDir, ReconcileOptions{}); err == nil {
			t.Fatal("SelfHealBookings should reject symlinked schedule dir")
		}
	})

	// 2. <data_dir>/schedule as a regular file (non-directory) MUST be rejected.
	t.Run("schedule_dir_non_dir", func(t *testing.T) {
		dataDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dataDir, "schedule"), []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ScheduleDir(dataDir, true); err == nil {
			t.Fatal("ScheduleDir should reject non-directory schedule path")
		}
	})

	// 3. global-bookings.json as symlink MUST be rejected without modifying the symlink target.
	t.Run("global_bookings_symlink", func(t *testing.T) {
		dataDir := t.TempDir()
		sdir, err := ScheduleDir(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(t.TempDir(), "sentinel.json")
		if err := os.WriteFile(sentinel, []byte(`{"sentinel":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(sentinel, filepath.Join(sdir, "global-bookings.json")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SelfHealBookings(dataDir, ReconcileOptions{}); err == nil {
			t.Fatal("SelfHealBookings should reject symlinked global-bookings.json")
		}
		after, err := os.ReadFile(sentinel)
		if err != nil || string(after) != `{"sentinel":true}` {
			t.Fatalf("symlink target was modified: %q (err=%v)", string(after), err)
		}
	})

	// 4. reminder-receipts.json as symlink MUST be rejected without reading the target.
	t.Run("reminder_receipts_symlink", func(t *testing.T) {
		dataDir := t.TempDir()
		sdir, err := ScheduleDir(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		secret := filepath.Join(t.TempDir(), "secret.json")
		if err := os.WriteFile(secret, []byte(`{"sent_reminders":{"k":"secret"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secret, filepath.Join(sdir, "reminder-receipts.json")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SelfHealBookings(dataDir, ReconcileOptions{}); err == nil {
			t.Fatal("SelfHealBookings should reject symlinked reminder-receipts.json")
		}
	})

	// 5. global-bookings.lock as symlink MUST be rejected.
	t.Run("lock_file_symlink", func(t *testing.T) {
		dataDir := t.TempDir()
		sdir, err := ScheduleDir(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "lock-target")
		if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(sdir, "global-bookings.lock")); err != nil {
			t.Fatal(err)
		}
		if err := WithScheduleLock(dataDir, func() error { return nil }); err == nil {
			t.Fatal("WithScheduleLock should reject symlinked lock file")
		}
	})

	// 6. <vault>/meetings as symlink and symlinked meeting .md file MUST be skipped safely.
	t.Run("vault_meetings_dir_and_file_symlinks", func(t *testing.T) {
		dataDir := t.TempDir()

		// Project with symlinked .maxa/meetings dir pointing to external meetings.
		projSymDir := filepath.Join(t.TempDir(), "proj-sym-dir")
		if err := os.MkdirAll(filepath.Join(projSymDir, ".maxa"), 0o700); err != nil {
			t.Fatal(err)
		}
		extMeetings := filepath.Join(t.TempDir(), "ext-meetings")
		if err := os.MkdirAll(extMeetings, 0o700); err != nil {
			t.Fatal(err)
		}
		extNote := filepath.Join(extMeetings, "2026-12-04-external.md")
		extContent := "---\ntitle: \"外部泄露会议\"\ntype: meeting\nstatus: scheduled\nstart_at: \"2026-12-04T10:00:00+08:00\"\nend_at: \"2026-12-04T11:00:00+08:00\"\n---\n"
		if err := os.WriteFile(extNote, []byte(extContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extMeetings, filepath.Join(projSymDir, ".maxa", "meetings")); err != nil {
			t.Fatal(err)
		}

		// Project with real meetings dir containing one real meeting and one symlinked meeting .md.
		projMixed := filepath.Join(t.TempDir(), "proj-mixed")
		_ = writeTestMeeting(t, projMixed, "2026-12-04-real", "真实会议", "scheduled", "2026-12-04T14:00:00+08:00", "2026-12-04T15:00:00+08:00")
		if err := os.Symlink(extNote, filepath.Join(projMixed, ".maxa", "meetings", "2026-12-04-sym.md")); err != nil {
			t.Fatal(err)
		}

		cache, _, err := SelfHealBookings(dataDir, ReconcileOptions{
			ExtraProjectRoots: []string{projSymDir, projMixed},
		})
		if err != nil {
			t.Fatalf("SelfHealBookings failed: %v", err)
		}
		if len(cache.Bookings) != 1 || cache.Bookings[0].MeetingID != "2026-12-04-real" {
			t.Fatalf("expected only real regular meeting, got %+v", cache.Bookings)
		}
	})
}

func containsString(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
