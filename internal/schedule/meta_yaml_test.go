package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func locateMetaRoundtripFixtures(t *testing.T) string {
	t.Helper()
	candidates := []string{
		os.Getenv("MAXA_META_ROUNDTRIP_FIXTURES"),
		"/home/maxzhao/.config/nvim/abilities/task-admin/tests/fixtures/meta_roundtrip",
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".config", "nvim", "abilities", "task-admin", "tests", "fixtures", "meta_roundtrip"))
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if st, err := os.Stat(filepath.Join(c, "expected.json")); err == nil && !st.IsDir() {
			return c
		}
	}
	t.Fatalf("shared meta_roundtrip fixtures not found (checked %v)", candidates)
	return ""
}

func normalizeExpectedValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if n, err := x.Int64(); err == nil {
				return n
			}
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return s
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeExpectedValue(item)
		}
		return out
	default:
		return v
	}
}

func assertFieldsEqual(t *testing.T, name string, got, want map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: key count mismatch: got %d (%v), want %d (%v)", name, len(got), got, len(want), want)
	}
	for k, wv := range want {
		gv, ok := got[k]
		if !ok {
			t.Fatalf("%s: missing key %q", name, k)
		}
		nwv := normalizeExpectedValue(wv)
		if !reflect.DeepEqual(gv, nwv) {
			t.Fatalf("%s: key %q mismatch: got %#v (%T), want %#v (%T)", name, k, gv, gv, nwv, nwv)
		}
	}
}

func TestSharedMetaRoundtripFixtures(t *testing.T) {
	fixtureDir := locateMetaRoundtripFixtures(t)
	rawExpected, err := os.ReadFile(filepath.Join(fixtureDir, "expected.json"))
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}

	var spec struct {
		Valid   map[string]map[string]any `json:"valid"`
		Invalid []string                  `json:"invalid"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawExpected))
	dec.UseNumber()
	if err := dec.Decode(&spec); err != nil {
		t.Fatalf("decode expected.json: %v", err)
	}
	if len(spec.Valid) == 0 || len(spec.Invalid) == 0 {
		t.Fatalf("expected non-empty valid and invalid fixtures, got valid=%d invalid=%d", len(spec.Valid), len(spec.Invalid))
	}

	for filename, expectedFields := range spec.Valid {
		t.Run("valid/"+filename, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(fixtureDir, filename))
			if err != nil {
				t.Fatalf("read fixture %s: %v", filename, err)
			}
			doc, err := ParseTaskMeta(raw)
			if err != nil {
				t.Fatalf("ParseTaskMeta(%s) failed: %v", filename, err)
			}
			if err := ValidateTaskScheduleFields(doc.Fields); err != nil {
				t.Fatalf("ValidateTaskScheduleFields(%s) failed: %v", filename, err)
			}
			assertFieldsEqual(t, filename+" initial parse", doc.Fields, expectedFields)

			// 1. Lossless Serialize() preserves comments & unknown keys verbatim.
			ser := doc.Serialize()
			if bytes.HasPrefix(ser, []byte("---")) {
				t.Fatalf("%s: serialized output must not contain --- fences:\n%s", filename, string(ser))
			}
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "#") && !strings.Contains(string(ser), line) {
					t.Fatalf("%s: comment line lost on Serialize(): %q", filename, line)
				}
			}
			reparsed, err := ParseTaskMeta(ser)
			if err != nil {
				t.Fatalf("%s: re-parse Serialize() failed: %v\n%s", filename, err, string(ser))
			}
			assertFieldsEqual(t, filename+" round-trip Serialize", reparsed.Fields, expectedFields)

			// 2. Full re-encoding (SerializeReencoded) must also round-trip identically
			// with single-line key: value + inline [1, 2] arrays and zero block sequences.
			reenc := doc.SerializeReencoded()
			if bytes.HasPrefix(reenc, []byte("---")) {
				t.Fatalf("%s: SerializeReencoded must not start with ---:\n%s", filename, string(reenc))
			}
			for _, line := range strings.Split(string(reenc), "\n") {
				if strings.HasPrefix(line, "  -") || strings.HasPrefix(line, "- ") {
					t.Fatalf("%s: SerializeReencoded produced block sequence line %q:\n%s", filename, line, string(reenc))
				}
			}
			reparsedReenc, err := ParseTaskMeta(reenc)
			if err != nil {
				t.Fatalf("%s: re-parse SerializeReencoded failed: %v\n%s", filename, err, string(reenc))
			}
			assertFieldsEqual(t, filename+" round-trip SerializeReencoded", reparsedReenc.Fields, expectedFields)
		})
	}

	for _, filename := range spec.Invalid {
		t.Run("invalid/"+filename, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(fixtureDir, filename))
			if err != nil {
				t.Fatalf("read invalid fixture %s: %v", filename, err)
			}
			if _, err := ParseTaskMeta(raw); err == nil {
				t.Fatalf("ParseTaskMeta(%s) succeeded, want rejection", filename)
			} else if !errors.Is(err, ErrInvalidTaskMeta) {
				t.Fatalf("ParseTaskMeta(%s) error = %v, want ErrInvalidTaskMeta", filename, err)
			}
		})
	}
}

func TestUpdateTaskMetaPreservesCommentsUnknownKeysAndValidates(t *testing.T) {
	fixtureDir := locateMetaRoundtripFixtures(t)
	raw, err := os.ReadFile(filepath.Join(fixtureDir, "full_schedule.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 3, 15, 4, 5, 0, time.UTC)
	updated, doc, err := UpdateTaskMeta(raw, TaskMetaPatch{
		StartDate:        OptionalString{Set: true, Value: "2026-12-03"},
		DueDate:          OptionalString{Set: true, Value: "2026-12-15"},
		Milestone:        OptionalString{Set: true, Value: "M3: ZenNotes UI #live"},
		BlockedByMeeting: OptionalString{Set: true, Null: true},
		Status:           OptionalString{Set: true, Value: "review"},
	}, now)
	if err != nil {
		t.Fatalf("UpdateTaskMeta failed: %v", err)
	}

	outStr := string(updated)
	for _, mustContain := range []string{
		"# TaskAdmin full 12-field schedule & unknown-key round-trip fixture",
		"# Unknown future keys must survive round-trip untouched",
		`future_owner: "team:core #v2"`,
		"future_flag: true",
		"future_count: 42",
		"dependencies: [1, 2]",
		"start_date: 2026-12-03",
		"due_date: 2026-12-15",
		`milestone: "M3: ZenNotes UI #live"`,
		"status: review",
		`updated: "2026-12-03T15:04:05.000Z"`,
	} {
		if !strings.Contains(outStr, mustContain) {
			t.Fatalf("expected %q in updated YAML:\n%s", mustContain, outStr)
		}
	}
	if strings.Contains(outStr, "blocked_by_meeting:") {
		t.Fatalf("expected blocked_by_meeting to be cleared, got:\n%s", outStr)
	}
	if doc.StringField("blocked_by_meeting") != "" || doc.StringField("status") != "review" {
		t.Fatalf("unexpected parsed fields: %+v", doc.Fields)
	}

	// Reject start_date > due_date.
	if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
		StartDate: OptionalString{Set: true, Value: "2026-12-20"},
		DueDate:   OptionalString{Set: true, Value: "2026-12-10"},
	}, now); !errors.Is(err, ErrInvalidTaskMeta) {
		t.Fatalf("expected ErrInvalidTaskMeta for start_date > due_date, got %v", err)
	}

	// Reject invalid calendar date.
	if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
		StartDate: OptionalString{Set: true, Value: "2026-02-30"},
	}, now); !errors.Is(err, ErrInvalidTaskMeta) {
		t.Fatalf("expected ErrInvalidTaskMeta for invalid calendar date, got %v", err)
	}

	// Reject bare YAML literal milestone ("true" / "null").
	for _, bad := range []string{"", "   ", "true", "null", "~", "bad\nline", strings.Repeat("x", 129)} {
		if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
			Milestone: OptionalString{Set: true, Value: bad},
		}, now); !errors.Is(err, ErrInvalidTaskMeta) {
			t.Fatalf("expected ErrInvalidTaskMeta for milestone %q, got %v", bad, err)
		}
	}

	// Reject invalid blocked_by_meeting ID.
	if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
		BlockedByMeeting: OptionalString{Set: true, Value: "../etc/passwd"},
	}, now); !errors.Is(err, ErrInvalidTaskMeta) {
		t.Fatalf("expected ErrInvalidTaskMeta for bad blocked_by_meeting, got %v", err)
	}

	// Reject invalid or null status.
	for _, patch := range []TaskMetaPatch{
		{Status: OptionalString{Set: true, Value: "bogus"}},
		{Status: OptionalString{Set: true, Null: true}},
	} {
		if _, _, err := UpdateTaskMeta(raw, patch, now); !errors.Is(err, ErrInvalidTaskMeta) {
			t.Fatalf("expected ErrInvalidTaskMeta for bad status patch %+v, got %v", patch, err)
		}
	}
}

func TestTaskMetaPipelineRefRoundtripAndValidation(t *testing.T) {
	raw := []byte(
		"# TaskAdmin 13-field pipeline_ref round-trip fixture\n" +
			"name: \"战斗系统 AI: 切片开发\"\n" +
			"description: \"单行 YAML 往返验证\"\n" +
			"status: in-progress\n" +
			"priority: high\n" +
			"dependencies: [1, 2]\n" +
			"created: \"2026-11-30T08:00:00.000Z\"\n" +
			"updated: \"2026-11-30T09:00:00.000Z\"\n" +
			"workspace: ws-combat-ai\n" +
			"start_date: 2026-12-01\n" +
			"due_date: 2026-12-10\n" +
			"milestone: \"M4: Pipeline v2\"\n" +
			"blocked_by_meeting: 2026-12-02-spec-review\n" +
			"pipeline_ref: combat-v2/parallel_slices/combat-ai\n" +
			"# Unknown field preserved\n" +
			"custom_tag: \"keep:me #ok\"\n",
	)

	doc, err := ParseTaskMeta(raw)
	if err != nil {
		t.Fatalf("ParseTaskMeta failed: %v", err)
	}
	if err := ValidateTaskScheduleFields(doc.Fields); err != nil {
		t.Fatalf("ValidateTaskScheduleFields failed: %v", err)
	}
	if got := doc.StringField("pipeline_ref"); got != "combat-v2/parallel_slices/combat-ai" {
		t.Fatalf("pipeline_ref = %q, want combat-v2/parallel_slices/combat-ai", got)
	}

	// Round-trip via Serialize() and SerializeReencoded().
	for label, ser := range map[string][]byte{
		"Serialize":          doc.Serialize(),
		"SerializeReencoded": doc.SerializeReencoded(),
	} {
		if bytes.HasPrefix(ser, []byte("---")) {
			t.Fatalf("%s must not have --- fence:\n%s", label, string(ser))
		}
		if !strings.Contains(string(ser), "pipeline_ref: combat-v2/parallel_slices/combat-ai") {
			t.Fatalf("%s missing single-line pipeline_ref:\n%s", label, string(ser))
		}
		if !strings.Contains(string(ser), "# TaskAdmin 13-field pipeline_ref round-trip fixture") || !strings.Contains(string(ser), `custom_tag: "keep:me #ok"`) {
			t.Fatalf("%s lost comment or unknown key:\n%s", label, string(ser))
		}
		reparsed, err := ParseTaskMeta(ser)
		if err != nil {
			t.Fatalf("%s re-parse failed: %v", label, err)
		}
		if reparsed.StringField("pipeline_ref") != "combat-v2/parallel_slices/combat-ai" {
			t.Fatalf("%s re-parsed pipeline_ref = %q", label, reparsed.StringField("pipeline_ref"))
		}
	}

	// Patch update & clear pipeline_ref.
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	updated, udoc, err := UpdateTaskMeta(raw, TaskMetaPatch{
		PipelineRef: OptionalString{Set: true, Value: "game-alpha/phase_2/slice-net_1"},
	}, now)
	if err != nil {
		t.Fatalf("UpdateTaskMeta set pipeline_ref failed: %v", err)
	}
	if udoc.StringField("pipeline_ref") != "game-alpha/phase_2/slice-net_1" {
		t.Fatalf("updated pipeline_ref = %q", udoc.StringField("pipeline_ref"))
	}
	cleared, cdoc, err := UpdateTaskMeta(updated, TaskMetaPatch{
		PipelineRef: OptionalString{Set: true, Null: true},
	}, now)
	if err != nil {
		t.Fatalf("UpdateTaskMeta clear pipeline_ref failed: %v", err)
	}
	if cdoc.StringField("pipeline_ref") != "" || strings.Contains(string(cleared), "pipeline_ref:") {
		t.Fatalf("expected pipeline_ref cleared, got:\n%s", string(cleared))
	}

	// Support relaxed v3 <slug>#<NodeID> (both quoted and unquoted on input) and round-trip with quoting.
	for _, refVariant := range []struct {
		name string
		line string
		want string
	}{
		{"quoted_v3", `pipeline_ref: "workflow-v3-refactor#P2a"`, "workflow-v3-refactor#P2a"},
		{"unquoted_v3", `pipeline_ref: workflow-v3-refactor#P2a`, "workflow-v3-refactor#P2a"},
		{"sub_node_v3", `pipeline_ref: sub-asset#S1_rig-1`, "sub-asset#S1_rig-1"},
	} {
		v3Raw := strings.Replace(string(raw), "pipeline_ref: combat-v2/parallel_slices/combat-ai", refVariant.line, 1)
		v3Doc, err := ParseTaskMeta([]byte(v3Raw))
		if err != nil {
			t.Fatalf("%s: ParseTaskMeta failed: %v", refVariant.name, err)
		}
		if err := ValidateTaskScheduleFields(v3Doc.Fields); err != nil {
			t.Fatalf("%s: ValidateTaskScheduleFields failed: %v", refVariant.name, err)
		}
		if got := v3Doc.StringField("pipeline_ref"); got != refVariant.want {
			t.Fatalf("%s: pipeline_ref = %q, want %q", refVariant.name, got, refVariant.want)
		}
		reenc := v3Doc.SerializeReencoded()
		wantQuotedLine := `pipeline_ref: "` + refVariant.want + `"`
		if !strings.Contains(string(reenc), wantQuotedLine) {
			t.Fatalf("%s: SerializeReencoded missing quoted %q:\n%s", refVariant.name, wantQuotedLine, string(reenc))
		}
		reparsed, err := ParseTaskMeta(reenc)
		if err != nil || reparsed.StringField("pipeline_ref") != refVariant.want {
			t.Fatalf("%s: re-parse SerializeReencoded failed: err=%v got=%q", refVariant.name, err, reparsed.StringField("pipeline_ref"))
		}
	}

	// Patch update with v3 <slug>#<NodeID>
	v3Updated, v3PatchedDoc, err := UpdateTaskMeta(raw, TaskMetaPatch{
		PipelineRef: OptionalString{Set: true, Value: "workflow-v3#P1"},
	}, now)
	if err != nil {
		t.Fatalf("UpdateTaskMeta set v3 pipeline_ref failed: %v", err)
	}
	if v3PatchedDoc.StringField("pipeline_ref") != "workflow-v3#P1" || !strings.Contains(string(v3Updated), `pipeline_ref: "workflow-v3#P1"`) {
		t.Fatalf("unexpected v3 patched output:\n%s", string(v3Updated))
	}

	// Reject malformed pipeline_ref values.
	for _, bad := range []string{
		"",
		"combat-v2",
		"combat-v2/phase1",
		"combat-v2/phase1/slice1/extra",
		"Combat-V2/phase1/slice1",
		"Combat-V2#P1",
		"combat-v2#",
		"#P1",
		"combat-v2#bad space",
		"combat-v2#P1/extra",
		"combat-v2#P1#P2",
		"../escape/phase1/slice1",
		"../escape#P1",
		"combat_v2/phase1/slice1", // slug does not allow underscore
		"combat_v2#P1",
		"combat-v2/phase 1/slice1",
	} {
		if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
			PipelineRef: OptionalString{Set: true, Value: bad},
		}, now); !errors.Is(err, ErrInvalidTaskMeta) {
			t.Fatalf("expected ErrInvalidTaskMeta for pipeline_ref %q, got %v", bad, err)
		}
	}
}

func TestTaskMetaWorkflowV3DualModeRoundtripAndValidation(t *testing.T) {
	fixtureDir := locateMetaRoundtripFixtures(t)
	raw, err := os.ReadFile(filepath.Join(fixtureDir, "workflow_v3_orchestrated.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := ParseTaskMeta(raw)
	if err != nil {
		t.Fatalf("ParseTaskMeta failed: %v", err)
	}
	if err := ValidateTaskScheduleFields(doc.Fields); err != nil {
		t.Fatalf("ValidateTaskScheduleFields failed: %v", err)
	}
	wantParticipants := []string{"backend-engineer", "frontend-engineer", "reviewer"}
	if !reflect.DeepEqual(doc.Participants(), wantParticipants) {
		t.Fatalf("Participants() = %v, want %v", doc.Participants(), wantParticipants)
	}

	now := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)

	// Patch participants + owner_role + execution_mode and verify canonical ordering & inline array formatting.
	updated, udoc, err := UpdateTaskMeta(raw, TaskMetaPatch{
		OwnerRole:    OptionalString{Set: true, Value: "reviewer"},
		Participants: OptionalStringSlice{Set: true, Value: []string{"backend-engineer", "reviewer"}},
	}, now)
	if err != nil {
		t.Fatalf("UpdateTaskMeta failed: %v", err)
	}
	outStr := string(updated)
	for _, want := range []string{
		`pipeline_ref: "workflow-v3-refactor#P2a"`,
		`execution_mode: orchestrated`,
		`owner_role: reviewer`,
		`participants: [backend-engineer, reviewer]`,
	} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("expected %q in serialized output:\n%s", want, outStr)
		}
	}
	if got := udoc.Participants(); !reflect.DeepEqual(got, []string{"backend-engineer", "reviewer"}) {
		t.Fatalf("updated Participants() = %v", got)
	}

	// Clearing or switching execution_mode to single_role while non-empty participants remain MUST fail.
	if _, _, err := UpdateTaskMeta(updated, TaskMetaPatch{
		ExecutionMode: OptionalString{Set: true, Value: "single_role"},
	}, now); !errors.Is(err, ErrInvalidTaskMeta) {
		t.Fatalf("expected ErrInvalidTaskMeta when switching to single_role with non-empty participants, got %v", err)
	}
	if _, _, err := UpdateTaskMeta(updated, TaskMetaPatch{
		ExecutionMode: OptionalString{Set: true, Null: true},
	}, now); !errors.Is(err, ErrInvalidTaskMeta) {
		t.Fatalf("expected ErrInvalidTaskMeta when clearing execution_mode with non-empty participants, got %v", err)
	}

	// Switching to single_role while simultaneously clearing participants succeeds.
	cleared, cdoc, err := UpdateTaskMeta(updated, TaskMetaPatch{
		ExecutionMode: OptionalString{Set: true, Value: "single_role"},
		Participants:  OptionalStringSlice{Set: true, Null: true},
	}, now)
	if err != nil {
		t.Fatalf("expected single_role + clear participants to succeed, got %v", err)
	}
	if cdoc.StringField("execution_mode") != "single_role" || len(cdoc.Participants()) != 0 || strings.Contains(string(cleared), "participants:") {
		t.Fatalf("unexpected cleared result:\n%s", string(cleared))
	}

	// Validation rejections for invalid execution_mode, owner_role, and participants.
	if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
		ExecutionMode: OptionalString{Set: true, Value: "parallel"},
	}, now); !errors.Is(err, ErrInvalidTaskMeta) {
		t.Fatalf("expected ErrInvalidTaskMeta for bad execution_mode, got %v", err)
	}
	if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
		OwnerRole: OptionalString{Set: true, Value: "Backend_Engineer"},
	}, now); !errors.Is(err, ErrInvalidTaskMeta) {
		t.Fatalf("expected ErrInvalidTaskMeta for bad owner_role, got %v", err)
	}
	for _, badParts := range [][]string{
		{"backend-engineer", "backend-engineer"},
		{"BadRole"},
	} {
		if _, _, err := UpdateTaskMeta(raw, TaskMetaPatch{
			Participants: OptionalStringSlice{Set: true, Value: badParts},
		}, now); !errors.Is(err, ErrInvalidTaskMeta) {
			t.Fatalf("expected ErrInvalidTaskMeta for participants %v, got %v", badParts, err)
		}
	}
}

func TestVaultLockDirectoryAndAsciiOrdering(t *testing.T) {
	dataDir := t.TempDir()
	vaultDir := filepath.Join(t.TempDir(), ".maxa")
	if err := os.MkdirAll(vaultDir, 0o700); err != nil {
		t.Fatal(err)
	}

	tagLock, err := TasksTagLockName("combat-ai")
	if err != nil {
		t.Fatal(err)
	}
	pipeLock, err := PipelineLockName("combat-v2")
	if err != nil {
		t.Fatal(err)
	}

	called := false
	if err := WithVaultLocks(dataDir, vaultDir, []string{VaultLifecycleLockName, pipeLock, tagLock, pipeLock}, time.Second, func() error {
		called = true
		return nil
	}); err != nil {
		t.Fatalf("WithVaultLocks failed: %v", err)
	}
	if !called {
		t.Fatal("lock callback was not invoked")
	}

	lockDir, err := VaultLockDir(dataDir, vaultDir, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(lockDir, filepath.Join(canonicalDir(dataDir), "locks")) {
		t.Fatalf("lockDir outside dataDir/locks: %s", lockDir)
	}
	for _, name := range []string{VaultLifecycleLockName, pipeLock, tagLock} {
		st, err := os.Stat(filepath.Join(lockDir, name))
		if err != nil {
			t.Fatalf("expected retained lock file %s: %v", name, err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("lock file %s mode = %v, want 0600", name, st.Mode().Perm())
		}
	}

	// Path traversal rejected
	if _, err := PipelineLockName("../escape"); err == nil {
		t.Fatal("expected traversal rejection")
	}
	if err := WithVaultLock(dataDir, vaultDir, "../escape.lock", time.Second, func() error { return nil }); err == nil {
		t.Fatal("expected traversal rejection in WithVaultLock")
	}

	// Zero lock files inside vaultDir
	entries, _ := os.ReadDir(vaultDir)
	if len(entries) != 0 {
		t.Fatalf("vaultDir must contain zero lock files, got %v", entries)
	}
}
