package schedule

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestPatchMeetingNotePreservesBodyAndFrontmatterComments(t *testing.T) {
	bodySection := "\n# 会议议程\n\n- 保留原始空格   \n- 代码块:\n```go\nfmt.Println(\"unchanged\")\n```\n\n[[specs/arch|架构文档]]\n"
	raw := []byte("---\n" +
		"# 顶部注释必须保留\n" +
		"title: \"核心架构评审\"\n" +
		"type: meeting\n" +
		"tags: [\"meetings/arch-review\", \"status/scheduled\", \"custom/keep\"]\n" +
		"sources: [\"specs/arch.md\"]\n" +
		"status: scheduled # inline status comment\n" +
		"start_at: \"2026-12-02T10:00:00+08:00\"\n" +
		"end_at: \"2026-12-02T11:00:00+08:00\"\n" +
		"meeting_type: arch-review\n" +
		"manager_role: chief-architect\n" +
		"participants: [\"backend-engineer\", \"frontend-engineer\"]\n" +
		"related_tasks: [\"master/task_001\"]\n" +
		"chat_save_id: \"save-123\"\n" +
		"custom_extra: \"must-survive\"\n" +
		"---" + bodySection)

	newStart := "2026-12-02T14:00:00+08:00"
	newEnd := "2026-12-02T15:30:00+08:00"
	newStatus := "in_progress"
	patched, parsed, err := PatchMeetingNote(raw, "2026-12-02-arch-review", "meetings/2026-12-02-arch-review.md", MeetingNotePatch{
		StartAt: &newStart,
		EndAt:   &newEnd,
		Status:  &newStatus,
	})
	if err != nil {
		t.Fatalf("PatchMeetingNote failed: %v", err)
	}

	// Complete Markdown body (after closing ---) MUST be byte-identical.
	if !bytes.HasSuffix(patched, []byte("---"+bodySection)) {
		t.Fatalf("Markdown body was mutated!\ngot:\n%s", string(patched))
	}

	patchedStr := string(patched)
	for _, want := range []string{
		"# 顶部注释必须保留",
		`custom_extra: "must-survive"`,
		`status: in_progress # inline status comment`,
		`"status/in_progress"`,
		`"custom/keep"`,
		`start_at: "2026-12-02T14:00:00+08:00"`,
		`end_at: "2026-12-02T15:30:00+08:00"`,
	} {
		if !strings.Contains(patchedStr, want) {
			t.Fatalf("expected %q in patched note:\n%s", want, patchedStr)
		}
	}
	if parsed.StartAt != newStart || parsed.EndAt != newEnd || parsed.Status != newStatus {
		t.Fatalf("unexpected parsed meeting note: %+v", parsed)
	}

	// Reject end_at <= start_at.
	badEnd := "2026-12-02T10:00:00+08:00"
	if _, _, err := PatchMeetingNote(raw, "2026-12-02-arch-review", "meetings/2026-12-02-arch-review.md", MeetingNotePatch{
		EndAt: &badEnd,
	}); !errors.Is(err, ErrInvalidMeetingNote) {
		t.Fatalf("expected ErrInvalidMeetingNote for end_at <= start_at, got %v", err)
	}

	// Reject timestamp missing timezone offset.
	noTZ := "2026-12-02T14:00:00"
	if _, _, err := PatchMeetingNote(raw, "2026-12-02-arch-review", "meetings/2026-12-02-arch-review.md", MeetingNotePatch{
		StartAt: &noTZ,
	}); !errors.Is(err, ErrInvalidMeetingNote) {
		t.Fatalf("expected ErrInvalidMeetingNote for missing TZ offset, got %v", err)
	}

	// Reject invalid status.
	badStatus := "deleted"
	if _, _, err := PatchMeetingNote(raw, "2026-12-02-arch-review", "meetings/2026-12-02-arch-review.md", MeetingNotePatch{
		Status: &badStatus,
	}); !errors.Is(err, ErrInvalidMeetingNote) {
		t.Fatalf("expected ErrInvalidMeetingNote for bad status, got %v", err)
	}
}

func TestValidateMeetingPipelineRefV3AndLegacy(t *testing.T) {
	for _, valid := range []string{
		"workflow-v3#P1",
		"release-v3#P2a",
		"feat-auth#phase_1",
		"sub-asset#S1-rig",
		"legacy-pipe",
		"legacy-pipe/phase-1",
		"legacy-pipe/phase_1/slice-1",
	} {
		got, err := ValidateMeetingPipelineRef(valid)
		if err != nil || got != valid {
			t.Fatalf("ValidateMeetingPipelineRef(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
		}
	}

	for _, invalid := range []string{
		"",
		"UPPER#P1",
		"slug#",
		"#P1",
		"slug#bad space",
		"slug#a/b",
		"slug#P1#P2",
		"../escape#P1",
		"slug/a/b/c",
	} {
		if _, err := ValidateMeetingPipelineRef(invalid); !errors.Is(err, ErrInvalidMeetingNote) {
			t.Fatalf("ValidateMeetingPipelineRef(%q) err = %v, want ErrInvalidMeetingNote", invalid, err)
		}
	}
}
