package httpserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/pipeline"
	"github.com/ZenNotes/znserver/internal/vault"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = pipeline.SanitizedGitWriteEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func setupMountedPipelineRepo(t *testing.T, base, name string) (repoRoot, vaultRoot, c1, c2, v1, v2 string) {
	t.Helper()
	rawRoot := filepath.Join(base, name)
	if err := os.MkdirAll(rawRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, rawRoot, "init", "-q", "-b", "main", "--template=")
	runGitTest(t, rawRoot, "config", "user.name", "HTTP Pipeline Test")
	runGitTest(t, rawRoot, "config", "user.email", "http-pipeline@example.invalid")
	runGitTest(t, rawRoot, "config", "commit.gpgsign", "false")
	_ = os.WriteFile(filepath.Join(rawRoot, "README.md"), []byte("v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rawRoot, ".gitignore"), []byte("/.maxa/\n"), 0o644)
	runGitTest(t, rawRoot, "add", "README.md", ".gitignore")
	runGitTest(t, rawRoot, "commit", "-qm", "code c1")

	repoRoot, err := filepath.EvalSymlinks(rawRoot)
	if err != nil {
		repoRoot = rawRoot
	}
	c1 = runGitTest(t, repoRoot, "rev-parse", "HEAD")

	// Orphan maxa-vault branch mounted at <repoRoot>/.maxa
	tree := runGitTest(t, repoRoot, "mktree")
	initVault := runGitTest(t, repoRoot, "commit-tree", tree, "-m", "init maxa-vault")
	runGitTest(t, repoRoot, "update-ref", pipeline.VaultBranchRef, initVault)
	vaultPath := filepath.Join(repoRoot, ".maxa")
	runGitTest(t, repoRoot, "worktree", "add", "-q", vaultPath, "maxa-vault")
	vaultRoot, err = filepath.EvalSymlinks(vaultPath)
	if err != nil {
		vaultRoot = vaultPath
	}

	// Seed Vault settings + Plane A v1
	_ = os.MkdirAll(filepath.Join(vaultRoot, ".zennotes"), 0o700)
	_ = os.WriteFile(filepath.Join(vaultRoot, ".zennotes", "vault.json"), []byte(`{"primaryNotesLocation":"root","projectPathPrefix":".maxa/","excludedPaths":[".git","checkpoints.tsv","pipelines/secret.md"]}`), 0o600)
	_ = os.MkdirAll(filepath.Join(vaultRoot, "specs", "changes", "combat-v2"), 0o700)
	_ = os.WriteFile(filepath.Join(vaultRoot, "AGENTS.md"), []byte("# Vault v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultRoot, "specs", "combat.md"), []byte("---\nauthority: formal\nstatus: accepted\ncapability: combat\n---\n# Combat v1\nOriginal clause.\n"), 0o644)
	runGitTest(t, vaultRoot, "add", "-A")
	runGitTest(t, vaultRoot, "commit", "-qm", "vault v1")
	v1 = runGitTest(t, vaultRoot, "rev-parse", "HEAD")

	cp1 := pipeline.CheckpointsHeader + "\n" + "1\t2026-11-30T01:00:00Z\t" + c1 + "\t" + v1 + "\tmain\tvault_init\t-\t-\n"
	_ = os.WriteFile(filepath.Join(vaultRoot, "checkpoints.tsv"), []byte(cp1), 0o644)
	runGitTest(t, vaultRoot, "add", "checkpoints.tsv")
	runGitTest(t, vaultRoot, "commit", "-qm", "checkpoint 1")

	// Code commit C2
	_ = os.WriteFile(filepath.Join(repoRoot, "README.md"), []byte("v2\n"), 0o644)
	runGitTest(t, repoRoot, "add", "README.md")
	runGitTest(t, repoRoot, "commit", "-qm", "code c2")
	c2 = runGitTest(t, repoRoot, "rev-parse", "HEAD")

	// Plane A v2 + Plane B specs/changes/
	_ = os.WriteFile(filepath.Join(vaultRoot, "specs", "combat.md"), []byte("---\nauthority: formal\nstatus: accepted\ncapability: combat\n---\n# Combat v2\nUpdated clause.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultRoot, "specs", "changes", "combat-v2", "spec.md"), []byte("---\nauthority: proposed\nstatus: draft\ncapability: combat-ai\nupdated: 2026-11-30\n---\n# Delta\nMust dodge attacks.\n"), 0o644)
	runGitTest(t, vaultRoot, "add", "-A")
	runGitTest(t, vaultRoot, "commit", "-qm", "vault v2")
	v2 = runGitTest(t, vaultRoot, "rev-parse", "HEAD")

	cp2 := cp1 + "2\t2026-11-30T02:00:00Z\t" + c2 + "\t" + v2 + "\tmain\tspec_promote\tcombat-v2\t-\n"
	_ = os.WriteFile(filepath.Join(vaultRoot, "checkpoints.tsv"), []byte(cp2), 0o644)
	runGitTest(t, vaultRoot, "add", "checkpoints.tsv")
	runGitTest(t, vaultRoot, "commit", "-qm", "checkpoint 2")

	return repoRoot, vaultRoot, c1, c2, v1, v2
}

func TestMaxaPipelinesSingleVaultEndpoints(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	repoRoot, vaultRoot, c1, c2, _, _ := setupMountedPipelineRepo(t, base, "game-proj")

	// Create linked worktree for active code slice (verified)
	wtCombat := filepath.Join(base, "secret-local-worktree-combat")
	runGitTest(t, repoRoot, "worktree", "add", "-q", "-b", "ws/combat-ai", wtCombat)
	_ = os.WriteFile(filepath.Join(wtCombat, "ai.go"), []byte("package ai\n"), 0o644)
	runGitTest(t, wtCombat, "add", "ai.go")
	runGitTest(t, wtCombat, "commit", "-qm", "implement combat ai")
	verifiedSHA := runGitTest(t, wtCombat, "rev-parse", "HEAD")

	// Seed TaskAdmin tasks (with pipeline_ref!)
	_ = os.MkdirAll(filepath.Join(vaultRoot, "tasks"), 0o700)
	_ = os.WriteFile(filepath.Join(vaultRoot, "tasks", "state.yaml"), []byte("currentTag: master\n"), 0o600)
	seedProjectTask(t, vaultRoot, "combat-ai", "task_001",
		"name: \"行为树核心\"\nstatus: done\npriority: high\ndependencies: []\ncreated: \"2026-11-30T01:00:00.000Z\"\nupdated: \"2026-11-30T02:00:00.000Z\"\npipeline_ref: combat-v2/parallel-production/combat-ai\n",
		"", "",
	)
	seedProjectTask(t, vaultRoot, "combat-ai", "task_002",
		"name: \"Boss 技能衔接\"\nstatus: in-progress\npriority: high\ndependencies: [1]\ncreated: \"2026-11-30T01:00:00.000Z\"\nupdated: \"2026-11-30T02:00:00.000Z\"\nblocked_by_meeting: 2026-11-30-gate-combat\npipeline_ref: combat-v2/parallel-production/combat-ai\n",
		"", "",
	)

	// Seed Meeting notes with pipeline_ref & verdict
	seedProjectMeeting(t, vaultRoot, "2026-11-30-gate-combat",
		"---\n"+
			"title: \"战斗阶段准入评审\"\n"+
			"type: meeting\n"+
			"tags: [\"meetings/gate-review\", \"status/completed\"]\n"+
			"sources: []\n"+
			"status: completed\n"+
			"start_at: \"2026-11-30T10:00:00+08:00\"\n"+
			"end_at: \"2026-11-30T11:00:00+08:00\"\n"+
			"meeting_type: gate-review\n"+
			"manager_role: review-chair\n"+
			"participants: [\"backend-engineer\", \"reviewer\"]\n"+
			"related_tasks: []\n"+
			"verdict: GO\n"+
			"pipeline_ref: combat-v2/parallel-production\n"+
			"---\n\n正文\n",
	)
	seedProjectMeeting(t, vaultRoot, "2026-11-30-dailies-art",
		"---\n"+
			"title: \"美术资产晨审\"\n"+
			"type: meeting\n"+
			"tags: [\"meetings/media-dailies\", \"status/completed\"]\n"+
			"sources: []\n"+
			"status: completed\n"+
			"start_at: \"2026-11-30T14:00:00+08:00\"\n"+
			"end_at: \"2026-11-30T14:30:00+08:00\"\n"+
			"meeting_type: media-dailies\n"+
			"manager_role: review-chair\n"+
			"participants: [\"game-artist\"]\n"+
			"related_tasks: []\n"+
			"verdict: APPROVE_ASSETS\n"+
			"pipeline_ref: combat-v2/parallel-production/boss-vfx\n"+
			"---\n\n正文\n",
	)

	// Seed pipelines: active combat-v2, archived old-ship, excluded secret.md, and index.md/log.md
	pipeDir := filepath.Join(vaultRoot, "pipelines")
	_ = os.MkdirAll(pipeDir, 0o700)
	_ = os.WriteFile(filepath.Join(pipeDir, "index.md"), []byte("# Pipelines\n"), 0o600)
	_ = os.WriteFile(filepath.Join(pipeDir, "log.md"), []byte("# Log\n"), 0o600)

	combatPipeMD := "---\n" +
		"title: \"战斗系统 v2 制作流水线\"\n" +
		"created: \"2026-11-28\"\n" +
		"updated: \"2026-11-30T09:00:00Z\"\n" +
		"type: pipeline\n" +
		"tags:\n  - pipelines/game-production\n  - status/active\n" +
		"sources: []\n" +
		"confidence: high\n" +
		"schema_version: 1\n" +
		"slug: combat-v2\n" +
		"status: active\n" +
		"preset_id: game-production\n" +
		"preset_source: global\n" +
		"preset_revision_sha256: deadbeef01\n" +
		"current_phase_id: parallel-production\n" +
		"freeze_state: none\n" +
		"appetite:\n" +
		"  budget_days: 14\n" +
		"  started_at: \"2026-11-28T00:00:00Z\"\n" +
		"  due_at: \"2026-12-12T00:00:00Z\"\n" +
		"  circuit_breaker_tripped: false\n" +
		"baseline:\n" +
		"  created_code_sha: \"" + c1 + "\"\n" +
		"  last_checkpoint_seq: 2\n" +
		"  last_code_sha: \"" + c2 + "\"\n" +
		"phases:\n" +
		"  - id: parallel-production\n" +
		"    title: 并行制作\n" +
		"    topology: fan_out\n" +
		"    status: active\n" +
		"    appetite:\n" +
		"      budget_days: 7\n" +
		"      started_at: '2026-11-30T02:11:17Z'\n" +
		"      due_at: '2026-12-07T02:11:17Z'\n" +
		"    join_gate:\n" +
		"      meeting_id: 2026-11-30-gate-combat\n" +
		"      meeting:\n" +
		"        meeting_type: gate-review\n" +
		"        allowed_verdicts: [GO]\n" +
		"    slices:\n" +
		"      - id: combat-ai\n" +
		"        title: 战斗 AI 切片\n" +
		"        kind: code\n" +
		"        status: verified\n" +
		"        certainty: uphill\n" +
		"        workspace: ws-combat\n" +
		"        branch: ws/combat-ai\n" +
		"        base_sha: \"" + c2 + "\"\n" +
		"        verified_sha: \"" + verifiedSHA + "\"\n" +
		"        task_tag: combat-ai\n" +
		"        spec_ref: specs/changes/combat-v2/spec.md\n" +
		"        rework_count: 1\n" +
		"        max_rework: 3\n" +
		"      - id: boss-vfx\n" +
		"        title: Boss 特效资产包\n" +
		"        kind: asset_pack\n" +
		"        status: accepted\n" +
		"        budget_approval:\n" +
		"          required: true\n" +
		"          status: approved\n" +
		"          approved_at: \"2026-11-29T12:00:00Z\"\n" +
		"        deliverables: [\"attachments/boss-vfx.png\"]\n" +
		"        dailies_meeting_id: 2026-11-30-dailies-art\n" +
		"        rework_count: 0\n" +
		"        max_rework: 3\n" +
		"      - id: unborn-net\n" +
		"        title: 尚未拉分支的网络切片\n" +
		"        kind: code\n" +
		"        status: pending\n" +
		"        branch: ws/not-yet\n" +
		"        rework_count: 0\n" +
		"        max_rework: 3\n" +
		"transitions: []\n" +
		"---\n\n" +
		"# 续接卡\n\n当前处于并行制作阶段。\n\n" +
		"## 人工备注\n\n" +
		pipeline.HumanNotesStartMarker + "\n" +
		"初始人工备注：不能丢！\n" +
		pipeline.HumanNotesEndMarker + "\n"

	archivedPipeMD := "---\n" +
		"title: \"已归档旧流水线\"\n" +
		"created: \"2026-11-01\"\n" +
		"updated: \"2026-12-01T12:00:00Z\"\n" +
		"type: pipeline\n" +
		"tags: [\"pipelines/software-lite\", \"status/archived\"]\n" +
		"sources: []\n" +
		"confidence: high\n" +
		"schema_version: 1\n" +
		"slug: old-ship\n" +
		"status: archived\n" +
		"preset_id: software-lite\n" +
		"preset_source: global\n" +
		"current_phase_id: release\n" +
		"freeze_state: none\n" +
		"phases: []\n" +
		"transitions: []\n" +
		"---\n\n# 已归档\n"

	_ = os.WriteFile(filepath.Join(pipeDir, "combat-v2.md"), []byte(combatPipeMD), 0o600)
	_ = os.WriteFile(filepath.Join(pipeDir, "old-ship.md"), []byte(archivedPipeMD), 0o600)
	_ = os.WriteFile(filepath.Join(pipeDir, "secret.md"), []byte(strings.ReplaceAll(archivedPipeMD, "old-ship", "secret")), 0o600)

	v, err := vault.New(vaultRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	s := New(v, nil, nil, config.Config{
		VaultPath:    vaultRoot,
		Bind:         "127.0.0.1:7878",
		AuthToken:    "pipe-token",
		MaxNoteBytes: 10 << 20,
		MaxaDataDir:  dataDir,
	})
	router := s.Router()

	doReq := func(method, path, body string, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50000"
		if auth {
			r.Header.Set("Authorization", "Bearer pipe-token")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// 1. Auth enforcement (401)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/maxa/pipelines", ""},
		{"GET", "/api/maxa/pipelines/combat-v2", ""},
		{"PATCH", "/api/maxa/pipelines/combat-v2", `{"baseVersion":"x","action":"update_human_notes","human_notes_markdown":"hi"}`},
	} {
		if w := doReq(tc.method, tc.path, tc.body, false); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s = %d, want 401", tc.method, tc.path, w.Code)
		}
	}

	// Capture git HEAD before GET requests to ensure zero mutations.
	codeHeadBefore := runGitTest(t, repoRoot, "rev-parse", "HEAD")
	vaultHeadBefore := runGitTest(t, vaultRoot, "rev-parse", "HEAD")

	// 2. GET /api/maxa/pipelines
	wList := doReq("GET", "/api/maxa/pipelines", "", true)
	if wList.Code != http.StatusOK {
		t.Fatalf("GET /api/maxa/pipelines = %d %s", wList.Code, wList.Body.String())
	}
	if strings.Contains(wList.Body.String(), "secret-local-worktree-combat") {
		t.Fatalf("list response leaked raw host worktree path!")
	}
	var listResp PipelineListResponse
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.VaultMode != "mounted" || listResp.DriftState != "aligned" || listResp.LatestCheckpoint == nil || listResp.LatestCheckpoint.Seq != 2 {
		t.Fatalf("unexpected list metadata: %+v", listResp)
	}
	// active combat-v2 MUST come before archived old-ship despite old-ship having newer updated; secret.md excluded
	if len(listResp.Items) != 2 || listResp.Items[0].Slug != "combat-v2" || listResp.Items[1].Slug != "old-ship" {
		t.Fatalf("unexpected list ordering/filtering: %+v", listResp.Items)
	}
	if listResp.Items[0].TaskSummary.Total != 2 || listResp.Items[0].TaskSummary.Done != 1 || listResp.Items[0].TaskSummary.InProgress != 1 || listResp.Items[0].TaskSummary.BlockedByMeetingCount != 1 {
		t.Fatalf("unexpected aggregated task summary: %+v", listResp.Items[0].TaskSummary)
	}
	if listResp.Items[0].BranchStates.Active != 1 || listResp.Items[0].BranchStates.Unborn != 1 {
		t.Fatalf("unexpected branch states: %+v", listResp.Items[0].BranchStates)
	}

	// 3. GET /api/maxa/pipelines/combat-v2
	wDetail := doReq("GET", "/api/maxa/pipelines/combat-v2", "", true)
	if wDetail.Code != http.StatusOK {
		t.Fatalf("GET detail = %d %s", wDetail.Code, wDetail.Body.String())
	}
	if strings.Contains(wDetail.Body.String(), "secret-local-worktree-combat") {
		t.Fatalf("detail response leaked raw host worktree path!")
	}
	var detail PipelineDetailDTO
	if err := json.Unmarshal(wDetail.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Version) != 64 || detail.VaultMode != "mounted" || detail.TwoPlane.DriftState != "aligned" {
		t.Fatalf("unexpected detail header: version=%q mode=%q twoPlane=%+v", detail.Version, detail.VaultMode, detail.TwoPlane)
	}
	if detail.HumanNotesMarkdown != "初始人工备注：不能丢！" {
		t.Fatalf("human_notes_markdown = %q", detail.HumanNotesMarkdown)
	}
	if len(detail.Phases) != 1 || detail.Phases[0].MeetingSummary == nil || detail.Phases[0].MeetingSummary.Verdict != "GO" {
		t.Fatalf("unexpected phase meeting summary: %+v", detail.Phases)
	}
	ph0 := detail.Phases[0]
	if ph0.AppetiteDays == nil || *ph0.AppetiteDays != 7 || ph0.StartedAt != "2026-11-30T02:11:17Z" || ph0.DueAt != "2026-12-07T02:11:17Z" {
		t.Fatalf("expected nested phase.appetite projected to phases[0].{appetite_days,started_at,due_at}, got %+v", ph0)
	}
	if ph0.Appetite == nil || ph0.Appetite.BudgetDays == nil || *ph0.Appetite.BudgetDays != 7 || ph0.Appetite.StartedAt != "2026-11-30T02:11:17Z" || ph0.Appetite.DueAt != "2026-12-07T02:11:17Z" {
		t.Fatalf("expected phases[0].appetite preserved in DTO, got %+v", ph0.Appetite)
	}
	codeSlice := detail.Phases[0].Slices[0]
	if codeSlice.GitProbe == nil || codeSlice.GitProbe.State != "active" || !codeSlice.GitProbe.MatchesVerifiedSHA || !codeSlice.GitProbe.HasActiveWorktree {
		t.Fatalf("unexpected code slice git_probe: %+v", codeSlice.GitProbe)
	}
	if codeSlice.SpecSummary == nil || !codeSlice.SpecSummary.Exists || codeSlice.SpecSummary.Status != "draft" || len(codeSlice.SpecSummary.SemanticSHA256) != 64 {
		t.Fatalf("unexpected code slice spec_summary: %+v", codeSlice.SpecSummary)
	}
	if codeSlice.TaskSummary == nil || codeSlice.TaskSummary.Tag != "combat-ai" || codeSlice.TaskSummary.Total != 2 || codeSlice.TaskSummary.Done != 1 || codeSlice.TaskSummary.BlockedByMeetingCount != 1 {
		t.Fatalf("unexpected code slice task_summary: %+v", codeSlice.TaskSummary)
	}
	assetSlice := detail.Phases[0].Slices[1]
	if assetSlice.MeetingSummary == nil || assetSlice.MeetingSummary.Verdict != "APPROVE_ASSETS" || assetSlice.GitProbe != nil {
		t.Fatalf("unexpected asset slice projections: %+v", assetSlice)
	}

	// Excluded pipeline returns 404.
	if w := doReq("GET", "/api/maxa/pipelines/secret", "", true); w.Code != http.StatusNotFound {
		t.Fatalf("excluded pipeline GET = %d, want 404", w.Code)
	}

	// Verify GET did not mutate git repos.
	if runGitTest(t, repoRoot, "rev-parse", "HEAD") != codeHeadBefore || runGitTest(t, vaultRoot, "rev-parse", "HEAD") != vaultHeadBefore {
		t.Fatalf("GET request mutated Git HEAD!")
	}

	// 4. PATCH set_slice_certainty + 409 Conflict preserving ## 人工备注
	v1Version := detail.Version
	certPayload := `{"baseVersion":"` + v1Version + `","action":"set_slice_certainty","phase_id":"parallel-production","slice_id":"combat-ai","certainty":"downhill"}`
	wCert := doReq("PATCH", "/api/maxa/pipelines/combat-v2", certPayload, true)
	if wCert.Code != http.StatusOK {
		t.Fatalf("PATCH set_slice_certainty = %d %s", wCert.Code, wCert.Body.String())
	}
	var afterCert PipelineDetailDTO
	_ = json.Unmarshal(wCert.Body.Bytes(), &afterCert)
	if afterCert.Phases[0].Slices[0].Certainty != "downhill" || afterCert.HumanNotesMarkdown != "初始人工备注：不能丢！" || afterCert.Version == v1Version {
		t.Fatalf("unexpected afterCert: %+v", afterCert)
	}

	// Submit stale baseVersion=v1Version -> 409 with latest version & PipelineDetailDTO intact!
	wConflict := doReq("PATCH", "/api/maxa/pipelines/combat-v2", `{"baseVersion":"`+v1Version+`","action":"update_human_notes","human_notes_markdown":"SHOULD NOT OVERWRITE"}`, true)
	if wConflict.Code != http.StatusConflict {
		t.Fatalf("stale PATCH = %d %s, want 409", wConflict.Code, wConflict.Body.String())
	}
	var conflictBody struct {
		Code     string            `json:"code"`
		Version  string            `json:"version"`
		Pipeline PipelineDetailDTO `json:"pipeline"`
	}
	if err := json.Unmarshal(wConflict.Body.Bytes(), &conflictBody); err != nil {
		t.Fatal(err)
	}
	if conflictBody.Code != "VERSION_CONFLICT" || conflictBody.Version != afterCert.Version || conflictBody.Pipeline.HumanNotesMarkdown != "初始人工备注：不能丢！" {
		t.Fatalf("unexpected 409 body: %+v", conflictBody)
	}

	// 5. PATCH update_human_notes with latest baseVersion
	wNotes := doReq("PATCH", "/api/maxa/pipelines/combat-v2", `{"baseVersion":"`+afterCert.Version+`","action":"update_human_notes","human_notes_markdown":"前端保存的新备注\n第二行"}`, true)
	if wNotes.Code != http.StatusOK {
		t.Fatalf("PATCH update_human_notes = %d %s", wNotes.Code, wNotes.Body.String())
	}
	var afterNotes PipelineDetailDTO
	_ = json.Unmarshal(wNotes.Body.Bytes(), &afterNotes)
	if afterNotes.HumanNotesMarkdown != "前端保存的新备注\n第二行" {
		t.Fatalf("updated human_notes_markdown = %q", afterNotes.HumanNotesMarkdown)
	}

	// 6. PATCH update_external_wait (enter + resolve)
	wWait := doReq("PATCH", "/api/maxa/pipelines/combat-v2", `{"baseVersion":"`+afterNotes.Version+`","action":"update_external_wait","provider":"Steam","submission_ref":"SUB-99","submitted_at":"2026-11-30T12:00:00Z","expected_by":"2026-12-03T12:00:00Z","note":"store check"}`, true)
	if wWait.Code != http.StatusOK {
		t.Fatalf("PATCH enter external_wait = %d %s", wWait.Code, wWait.Body.String())
	}
	var afterWait PipelineDetailDTO
	_ = json.Unmarshal(wWait.Body.Bytes(), &afterWait)
	if afterWait.Status != "external_wait" || afterWait.ExternalWait == nil || afterWait.ExternalWait.Provider != "Steam" || afterWait.HumanNotesMarkdown != "前端保存的新备注\n第二行" {
		t.Fatalf("unexpected afterWait: %+v", afterWait)
	}

	wResWait := doReq("PATCH", "/api/maxa/pipelines/combat-v2", `{"baseVersion":"`+afterWait.Version+`","action":"update_external_wait","resolve":true,"outcome":"approved","note":"ready to ship"}`, true)
	if wResWait.Code != http.StatusOK {
		t.Fatalf("PATCH resolve external_wait = %d %s", wResWait.Code, wResWait.Body.String())
	}
	var afterResWait PipelineDetailDTO
	_ = json.Unmarshal(wResWait.Body.Bytes(), &afterResWait)
	if afterResWait.Status != "active" || afterResWait.ExternalWait.Outcome != "approved" {
		t.Fatalf("unexpected afterResWait: %+v", afterResWait)
	}

	// 7. Rewind code branch main -> C1 => code_rewound -> inspect_only -> restore_plane_a via PATCH
	runGitTest(t, repoRoot, "reset", "-q", "--hard", c1)
	wRewound := doReq("GET", "/api/maxa/pipelines/combat-v2", "", true)
	var rewoundDetail PipelineDetailDTO
	_ = json.Unmarshal(wRewound.Body.Bytes(), &rewoundDetail)
	if rewoundDetail.TwoPlane.DriftState != "code_rewound" || rewoundDetail.TwoPlane.RewoundAcknowledged {
		t.Fatalf("expected unacknowledged code_rewound, got %+v", rewoundDetail.TwoPlane)
	}

	wInspect := doReq("PATCH", "/api/maxa/pipelines/combat-v2", `{"baseVersion":"`+rewoundDetail.Version+`","action":"resolve_code_rewound","mode":"inspect_only"}`, true)
	if wInspect.Code != http.StatusOK {
		t.Fatalf("PATCH inspect_only = %d %s", wInspect.Code, wInspect.Body.String())
	}
	var afterInspect PipelineDetailDTO
	_ = json.Unmarshal(wInspect.Body.Bytes(), &afterInspect)
	if afterInspect.TwoPlane.DriftState != "code_rewound" || !afterInspect.TwoPlane.RewoundAcknowledged {
		t.Fatalf("expected acknowledged code_rewound, got %+v", afterInspect.TwoPlane)
	}

	wRestore := doReq("PATCH", "/api/maxa/pipelines/combat-v2", `{"baseVersion":"`+afterInspect.Version+`","action":"resolve_code_rewound","mode":"restore_plane_a"}`, true)
	if wRestore.Code != http.StatusOK {
		t.Fatalf("PATCH restore_plane_a = %d %s", wRestore.Code, wRestore.Body.String())
	}
	var afterRestore PipelineDetailDTO
	_ = json.Unmarshal(wRestore.Body.Bytes(), &afterRestore)
	if afterRestore.TwoPlane.DriftState != "aligned" || afterRestore.TwoPlane.BaselineCodeSHA != c1 || afterRestore.LatestCheckpoint == nil || afterRestore.LatestCheckpoint.Seq != 3 || afterRestore.LatestCheckpoint.Reason != "plane_a_restore" {
		t.Fatalf("expected aligned after restore_plane_a, got twoPlane=%+v latest=%+v", afterRestore.TwoPlane, afterRestore.LatestCheckpoint)
	}
	if afterRestore.HumanNotesMarkdown != "前端保存的新备注\n第二行" {
		t.Fatalf("human notes lost during restore_plane_a: %q", afterRestore.HumanNotesMarkdown)
	}
	restoredSpec, _ := os.ReadFile(filepath.Join(vaultRoot, "specs", "combat.md"))
	if !strings.Contains(string(restoredSpec), "Original clause.") {
		t.Fatalf("Plane A specs/combat.md was not restored to v1: %s", string(restoredSpec))
	}

	// 8. Schedule endpoint exposes pipeline_ref on tasks & meetings, and creates zero .lock files inside vaultRoot!
	wSched := doReq("GET", "/api/maxa/schedule?tag=combat-ai", "", true)
	if wSched.Code != http.StatusOK {
		t.Fatalf("GET schedule = %d %s", wSched.Code, wSched.Body.String())
	}
	var snap ScheduleSnapshotResponse
	_ = json.Unmarshal(wSched.Body.Bytes(), &snap)
	if len(snap.Tasks) != 2 || snap.Tasks[0].PipelineRef != "combat-v2/parallel-production/combat-ai" {
		t.Fatalf("expected pipeline_ref on ScheduleTaskItem, got %+v", snap.Tasks)
	}
	if len(snap.Meetings) < 1 || snap.Meetings[0].PipelineRef == "" {
		t.Fatalf("expected pipeline_ref on ScheduleMeetingItem, got %+v", snap.Meetings)
	}

	// Verify zero .lock files inside vaultRoot.
	_ = filepath.WalkDir(vaultRoot, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(d.Name(), ".lock") {
			t.Fatalf("found forbidden .lock file inside vaultRoot: %s", p)
		}
		return nil
	})
}

func TestMaxaPipelinesMultiProjectParity(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	// Project alpha: mounted maxa-vault
	projA, vaultA, _, _, _, _ := setupMountedPipelineRepo(t, base, "alpha-mounted")
	_ = os.MkdirAll(filepath.Join(vaultA, "pipelines"), 0o700)
	_ = os.WriteFile(filepath.Join(vaultA, "pipelines", "alpha-flow.md"), []byte(
		"---\ntitle: \"Alpha 流水线\"\ncreated: \"2026-11-30\"\nupdated: \"2026-11-30T10:00:00Z\"\ntype: pipeline\ntags: [\"pipelines/software-lite\", \"status/active\"]\nsources: []\nconfidence: high\nschema_version: 1\nslug: alpha-flow\nstatus: active\npreset_id: software-lite\npreset_source: global\ncurrent_phase_id: build\nfreeze_state: none\nphases: []\ntransitions: []\n---\n\n# Alpha\n\n## 人工备注\n\n"+pipeline.HumanNotesStartMarker+"\nalpha note\n"+pipeline.HumanNotesEndMarker+"\n",
	), 0o600)

	// Project beta: legacy_inline git repo
	rawBeta := filepath.Join(base, "beta-inline")
	_ = os.MkdirAll(rawBeta, 0o700)
	runGitTest(t, rawBeta, "init", "-q", "-b", "main", "--template=")
	runGitTest(t, rawBeta, "config", "user.name", "Beta Test")
	runGitTest(t, rawBeta, "config", "user.email", "beta@example.invalid")
	runGitTest(t, rawBeta, "config", "commit.gpgsign", "false")
	_ = os.MkdirAll(filepath.Join(rawBeta, ".maxa", "pipelines"), 0o700)
	_ = os.MkdirAll(filepath.Join(rawBeta, ".maxa", ".zennotes"), 0o700)
	_ = os.WriteFile(filepath.Join(rawBeta, ".maxa", ".zennotes", "vault.json"), []byte(`{"primaryNotesLocation":"root"}`), 0o600)
	_ = os.WriteFile(filepath.Join(rawBeta, ".maxa", "pipelines", "beta-flow.md"), []byte(
		"---\ntitle: \"Beta 流水线\"\ncreated: \"2026-11-30\"\nupdated: \"2026-11-30T10:00:00Z\"\ntype: pipeline\ntags: [\"pipelines/software-lite\", \"status/active\"]\nsources: []\nconfidence: high\nschema_version: 1\nslug: beta-flow\nstatus: active\npreset_id: software-lite\npreset_source: global\ncurrent_phase_id: build\nfreeze_state: none\nphases: []\ntransitions: []\n---\n\n# Beta\n",
	), 0o600)
	runGitTest(t, rawBeta, "add", "-A")
	runGitTest(t, rawBeta, "commit", "-qm", "init beta")
	projB, err := filepath.EvalSymlinks(rawBeta)
	if err != nil {
		projB = rawBeta
	}

	projectsFile := filepath.Join(t.TempDir(), "projects.json")
	regPayload, _ := json.Marshal(map[string]any{
		"schema": 1,
		"projects": []map[string]any{
			{"project_id": "alpha", "slug": "alpha", "name": "Alpha", "project_root": projA, "enabled": true},
			{"project_id": "beta", "slug": "beta", "name": "Beta", "project_root": projB, "enabled": true},
		},
	})
	if err := os.WriteFile(projectsFile, regPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	hostSrv, err := NewMultiProject(nil, config.Config{
		MultiProject:   true,
		ProjectsFile:   projectsFile,
		Bind:           "127.0.0.1:7878",
		AuthToken:      "multi-pipe-token",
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
			r.Header.Set("Authorization", "Bearer multi-pipe-token")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// Unauthenticated -> 401
	if w := doReq("GET", "/p/alpha/api/maxa/pipelines", "", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /p/alpha/api/maxa/pipelines = %d, want 401", w.Code)
	}

	// Alpha mounted project
	wA := doReq("GET", "/p/alpha/api/maxa/pipelines", "", true)
	if wA.Code != http.StatusOK {
		t.Fatalf("GET /p/alpha/api/maxa/pipelines = %d %s", wA.Code, wA.Body.String())
	}
	var listA PipelineListResponse
	_ = json.Unmarshal(wA.Body.Bytes(), &listA)
	if listA.VaultMode != "mounted" || len(listA.Items) != 1 || listA.Items[0].Slug != "alpha-flow" {
		t.Fatalf("unexpected alpha list: %+v", listA)
	}

	// Beta legacy_inline project (isolated from alpha)
	wB := doReq("GET", "/p/beta/api/maxa/pipelines", "", true)
	if wB.Code != http.StatusOK {
		t.Fatalf("GET /p/beta/api/maxa/pipelines = %d %s", wB.Code, wB.Body.String())
	}
	var listB PipelineListResponse
	_ = json.Unmarshal(wB.Body.Bytes(), &listB)
	if listB.VaultMode != "legacy_inline" || len(listB.Items) != 1 || listB.Items[0].Slug != "beta-flow" {
		t.Fatalf("unexpected beta list: %+v", listB)
	}
	if w := doReq("GET", "/p/beta/api/maxa/pipelines/alpha-flow", "", true); w.Code != http.StatusNotFound {
		t.Fatalf("cross-project pipeline read = %d, want 404", w.Code)
	}

	// PATCH on /p/alpha/api/maxa/pipelines/alpha-flow
	wDetailA := doReq("GET", "/p/alpha/api/maxa/pipelines/alpha-flow", "", true)
	var detailA PipelineDetailDTO
	_ = json.Unmarshal(wDetailA.Body.Bytes(), &detailA)
	wPatchA := doReq("PATCH", "/p/alpha/api/maxa/pipelines/alpha-flow", `{"baseVersion":"`+detailA.Version+`","action":"update_human_notes","human_notes_markdown":"multi-project updated"}`, true)
	if wPatchA.Code != http.StatusOK {
		t.Fatalf("PATCH /p/alpha/api/maxa/pipelines/alpha-flow = %d %s", wPatchA.Code, wPatchA.Body.String())
	}
	var updatedA PipelineDetailDTO
	_ = json.Unmarshal(wPatchA.Body.Bytes(), &updatedA)
	if updatedA.HumanNotesMarkdown != "multi-project updated" {
		t.Fatalf("unexpected multi-project updated human notes: %q", updatedA.HumanNotesMarkdown)
	}
}

func TestMaxaPipelinesWorkflowV3MarkdownEndpoints(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	t.Setenv("MAXA_DATA_DIR", dataDir)
	t.Setenv("ZENNOTES_MAXA_DATA_DIR", "")

	_, vaultRoot, _, _, _, _ := setupMountedPipelineRepo(t, base, "v3-proj")

	// Seed TaskAdmin tasks bound via [TASK:] and Workflow v3 <slug>#<NodeID> pipeline_ref.
	_ = os.MkdirAll(filepath.Join(vaultRoot, "tasks"), 0o700)
	_ = os.WriteFile(filepath.Join(vaultRoot, "tasks", "state.yaml"), []byte("currentTag: wf-v3\n"), 0o600)
	seedProjectTask(t, vaultRoot, "wf-v3", "task_001",
		"name: \"梳理需求边界\"\nstatus: done\npriority: high\ndependencies: []\ncreated: \"2026-12-16T00:00:00.000Z\"\nupdated: \"2026-12-16T01:00:00.000Z\"\npipeline_ref: \"wf-v3#P1\"\nexecution_mode: single_role\nowner_role: architect\n",
		"# Plan\n", "- [x] Done\n",
	)
	seedProjectTask(t, vaultRoot, "wf-v3", "task_002",
		"name: \"后端实现与联调\"\nstatus: in-progress\npriority: high\ndependencies: [1]\ncreated: \"2026-12-16T00:00:00.000Z\"\nupdated: \"2026-12-16T01:00:00.000Z\"\nblocked_by_meeting: 2026-12-16-gate-review\npipeline_ref: \"wf-v3#P2\"\nexecution_mode: orchestrated\nowner_role: orchestrator\nparticipants: [backend-engineer, frontend-engineer]\n",
		"# Plan\n", "- [ ] Implementing\n",
	)

	// Seed v3 meetings bound via <slug>#<NodeID>.
	seedProjectMeeting(t, vaultRoot, "2026-12-16-spec-review",
		"---\ntitle: \"v3 规格评审\"\ntype: meeting\ntags: [\"meetings/spec-review\", \"status/completed\"]\nsources: []\nstatus: completed\nstart_at: \"2026-12-16T10:00:00+08:00\"\nend_at: \"2026-12-16T11:00:00+08:00\"\nmeeting_type: spec-review\nmanager_role: chief-architect\nparticipants: [\"architect\", \"backend-engineer\"]\nrelated_tasks: [\"wf-v3/task_001\"]\nverdict: APPROVE_SPEC\npipeline_ref: \"wf-v3#P1\"\n---\n\n正文\n",
	)
	seedProjectMeeting(t, vaultRoot, "2026-12-16-gate-review",
		"---\ntitle: \"v3 交付门禁终审\"\ntype: meeting\ntags: [\"meetings/gate-review\", \"status/scheduled\"]\nsources: []\nstatus: scheduled\nstart_at: \"2026-12-16T15:00:00+08:00\"\nend_at: \"2026-12-16T16:00:00+08:00\"\nmeeting_type: gate-review\nmanager_role: review-chair\nparticipants: [\"backend-engineer\", \"reviewer\"]\nrelated_tasks: [\"wf-v3/task_002\"]\npipeline_ref: \"wf-v3#P2\"\n---\n\n正文\n",
	)

	pipeDir := filepath.Join(vaultRoot, "pipelines")
	_ = os.MkdirAll(pipeDir, 0o700)

	mainMD := "---\n" +
		"title: \"Workflow v3 交付主工作流\"\n" +
		"type: pipeline\n" +
		"kind: main\n" +
		"status: active\n" +
		"current_node: P2\n" +
		"driver_save_id: \"save-orch-main\"\n" +
		"created: 2026-12-15\n" +
		"updated: 2026-12-16\n" +
		"---\n\n" +
		"# Workflow v3 交付主工作流\n\n" +
		"### [DONE] P1: 范围界定与规格收敛\n\n" +
		"- [x] [TASK: wf-v3/task_001] 梳理需求边界 (single_role; owner: architect)\n" +
		"- [x] [MEETING: spec-review] 规格评审 -> [[meetings/2026-12-16-spec-review]] (verdict: APPROVE_SPEC)\n" +
		"- [x] [MILESTONE: spec-locked] 规格锁定 (gate: meeting:spec-review)\n\n" +
		"### [ACTIVE] P2: 实现与准出\n\n" +
		"- [ ] [TASK: wf-v3/task_002] 后端实现与联调 (orchestrated; owner: orchestrator)\n" +
		"- [ ] [SUB: sub-ui] 前端切片子流 -> [[pipelines/sub-ui]]\n" +
		"- [ ] [MEETING: gate-review] 交付门禁 -> [[meetings/YYYY-MM-DD-gate-review]] (verdict: GO)\n" +
		"- [ ] [MILESTONE: impl-ready] 实现准出 (gate: meeting:gate-review)\n\n" +
		"### 演进记录\n\n" +
		"- 2026-12-16: 初始化。\n\n" +
		"### 人工备注\n\n" +
		"<!-- 人类异步备注区 -->\n" +
		"请先合入服务端接口。\n"

	subWaitingMD := "---\n" +
		"title: \"前端切片子工作流\"\n" +
		"type: pipeline\n" +
		"kind: sub\n" +
		"status: waiting_human\n" +
		"current_node: W1\n" +
		"parent: \"wf-v3#P2\"\n" +
		"driver_save_id: \"save-orch-sub\"\n" +
		"created: 2026-12-16\n" +
		"updated: 2026-12-16\n" +
		"---\n\n" +
		"### [ACTIVE] W1: 组件开发\n\n" +
		"- [ ] 等待确认视觉风格\n\n" +
		"### 演进记录\n\n### 人工备注\n"

	subActiveMD := "---\n" +
		"title: \"并行辅助子工作流\"\n" +
		"type: pipeline\n" +
		"kind: sub\n" +
		"status: active\n" +
		"current_node: W1\n" +
		"parent: \"wf-v3#P2\"\n" +
		"driver_save_id: \"save-orch-sub2\"\n" +
		"created: 2026-12-16\n" +
		"updated: 2026-12-17\n" +
		"---\n\n" +
		"### [ACTIVE] W1: 文档同步\n\n" +
		"- [ ] 更新手册\n\n" +
		"### 演进记录\n\n### 人工备注\n"

	completedMainMD := "---\n" +
		"title: \"已完成历史 v3 流\"\n" +
		"type: pipeline\n" +
		"kind: main\n" +
		"status: completed\n" +
		"created: 2026-12-01\n" +
		"updated: 2026-12-18\n" +
		"---\n\n" +
		"### [DONE] P1: 完成\n\n- [x] 收尾\n"

	_ = os.WriteFile(filepath.Join(pipeDir, "wf-v3.md"), []byte(mainMD), 0o600)
	_ = os.WriteFile(filepath.Join(pipeDir, "sub-ui.md"), []byte(subWaitingMD), 0o600)
	_ = os.WriteFile(filepath.Join(pipeDir, "sub-docs.md"), []byte(subActiveMD), 0o600)
	_ = os.WriteFile(filepath.Join(pipeDir, "old-v3.md"), []byte(completedMainMD), 0o600)

	v, err := vault.New(vaultRoot, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	s := New(v, nil, nil, config.Config{
		VaultPath:    vaultRoot,
		Bind:         "127.0.0.1:7878",
		AuthToken:    "v3-pipe-token",
		MaxNoteBytes: 10 << 20,
		MaxaDataDir:  dataDir,
	})
	router := s.Router()

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50000"
		r.Header.Set("Authorization", "Bearer v3-pipe-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// 1. GET /api/maxa/pipelines orders waiting_human -> active (main before newer sub) -> completed.
	wList := doReq("GET", "/api/maxa/pipelines", "")
	if wList.Code != http.StatusOK {
		t.Fatalf("GET /api/maxa/pipelines = %d %s", wList.Code, wList.Body.String())
	}
	var listResp PipelineListResponse
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 4 {
		t.Fatalf("expected 4 pipelines, got %d: %+v", len(listResp.Items), listResp.Items)
	}
	gotOrder := []string{listResp.Items[0].Slug, listResp.Items[1].Slug, listResp.Items[2].Slug, listResp.Items[3].Slug}
	wantOrder := []string{"sub-ui", "wf-v3", "sub-docs", "old-v3"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("list order = %v, want %v", gotOrder, wantOrder)
		}
	}

	mainSum := listResp.Items[1]
	if mainSum.Kind != "main" || mainSum.CurrentNode != "P2" || mainSum.CurrentPhaseID != "P2" || mainSum.DriverSaveID != "save-orch-main" {
		t.Fatalf("unexpected main v3 summary header: %+v", mainSum)
	}
	if mainSum.PhaseCount != 2 || mainSum.SliceCount != 3 || mainSum.SlicesDoneCount != 1 {
		t.Fatalf("unexpected main v3 counts: phase=%d slice=%d done=%d", mainSum.PhaseCount, mainSum.SliceCount, mainSum.SlicesDoneCount)
	}
	if mainSum.TaskSummary.Total != 2 || mainSum.TaskSummary.Done != 1 || mainSum.TaskSummary.InProgress != 1 || mainSum.TaskSummary.BlockedByMeetingCount != 1 {
		t.Fatalf("unexpected main v3 TaskSummary: %+v", mainSum.TaskSummary)
	}
	if mainSum.CurrentGateMeeting == nil || mainSum.CurrentGateMeeting.MeetingID != "2026-12-16-gate-review" {
		t.Fatalf("expected CurrentGateMeeting resolved via wf-v3#P2, got %+v", mainSum.CurrentGateMeeting)
	}
	if listResp.Items[0].Kind != "sub" || listResp.Items[0].Parent != "wf-v3#P2" || listResp.Items[0].Status != "waiting_human" {
		t.Fatalf("unexpected sub-workflow summary: %+v", listResp.Items[0])
	}

	// 2. GET /api/maxa/pipelines/wf-v3
	wDetail := doReq("GET", "/api/maxa/pipelines/wf-v3", "")
	if wDetail.Code != http.StatusOK {
		t.Fatalf("GET detail = %d %s", wDetail.Code, wDetail.Body.String())
	}
	var detail PipelineDetailDTO
	if err := json.Unmarshal(wDetail.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Kind != "main" || detail.SchemaVersion != 3 || detail.CurrentNode != "P2" || detail.DriverSaveID != "save-orch-main" || detail.HumanNotesMarkdown != "请先合入服务端接口。" {
		t.Fatalf("unexpected v3 detail: kind=%q schema=%d node=%q save=%q notes=%q", detail.Kind, detail.SchemaVersion, detail.CurrentNode, detail.DriverSaveID, detail.HumanNotesMarkdown)
	}
	if len(detail.Phases) != 2 || detail.Phases[0].MeetingSummary == nil || detail.Phases[0].MeetingSummary.Verdict != "APPROVE_SPEC" {
		t.Fatalf("unexpected v3 detail phases: %+v", detail.Phases)
	}
	if len(detail.Phases[1].Checklist) != 4 || detail.Phases[1].Slices[0].Status != "in-progress" || detail.Phases[1].Slices[1].Status != "waiting_human" {
		t.Fatalf("expected live task/sub enrichment on P2 slices/checklist: slices=%+v checklist=%+v", detail.Phases[1].Slices, detail.Phases[1].Checklist)
	}
	if detail.Phases[1].Slices[0].TaskSummary == nil || detail.Phases[1].Slices[0].TaskSummary.Total != 1 || detail.Phases[1].Slices[0].TaskSummary.InProgress != 1 {
		t.Fatalf("unexpected P2 slice 0 task summary: %+v", detail.Phases[1].Slices[0].TaskSummary)
	}

	// 3. PATCH update_human_notes works on v3 `### 人工备注` without injecting v2 markers.
	wPatch := doReq("PATCH", "/api/maxa/pipelines/wf-v3", `{"baseVersion":"`+detail.Version+`","action":"update_human_notes","human_notes_markdown":"第二条人工补充"}`)
	if wPatch.Code != http.StatusOK {
		t.Fatalf("PATCH v3 update_human_notes = %d %s", wPatch.Code, wPatch.Body.String())
	}
	var afterPatch PipelineDetailDTO
	_ = json.Unmarshal(wPatch.Body.Bytes(), &afterPatch)
	if afterPatch.HumanNotesMarkdown != "第二条人工补充" {
		t.Fatalf("afterPatch.HumanNotesMarkdown = %q", afterPatch.HumanNotesMarkdown)
	}
	diskRaw, _ := os.ReadFile(filepath.Join(pipeDir, "wf-v3.md"))
	if !strings.Contains(string(diskRaw), "### [DONE] P1: 范围界定与规格收敛") || !strings.Contains(string(diskRaw), "<!-- 人类异步备注区 -->") {
		t.Fatalf("v3 Markdown lost phase or instruction comment:\n%s", string(diskRaw))
	}

	// 4. PATCH set_slice_certainty and update_external_wait return HTTP 400 on v3 notes.
	wBadCert := doReq("PATCH", "/api/maxa/pipelines/wf-v3", `{"baseVersion":"`+afterPatch.Version+`","action":"set_slice_certainty","phase_id":"P2","slice_id":"s1","certainty":"downhill"}`)
	if wBadCert.Code != http.StatusBadRequest {
		t.Fatalf("PATCH v3 set_slice_certainty = %d %s, want 400", wBadCert.Code, wBadCert.Body.String())
	}
	wBadWait := doReq("PATCH", "/api/maxa/pipelines/wf-v3", `{"baseVersion":"`+afterPatch.Version+`","action":"update_external_wait","provider":"CI","submitted_at":"2026-12-16T02:00:00Z"}`)
	if wBadWait.Code != http.StatusBadRequest {
		t.Fatalf("PATCH v3 update_external_wait = %d %s, want 400", wBadWait.Code, wBadWait.Body.String())
	}
	diskAfterBad, _ := os.ReadFile(filepath.Join(pipeDir, "wf-v3.md"))
	if !bytes.Equal(diskRaw, diskAfterBad) {
		t.Fatalf("rejected v2-only PATCH mutated v3 file on disk")
	}
}
