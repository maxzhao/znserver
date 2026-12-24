package pipeline

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ZenNotes/znserver/internal/vault"
)

func gitMust(t *testing.T, dir string, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = SanitizedGitWriteEnv()
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git -C %s %v failed: %v\nstderr: %s", dir, args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func initTestRepo(t *testing.T, dir string) (string, string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	gitMust(t, dir, "", "init", "-q", "-b", "main", "--template=")
	gitMust(t, dir, "", "config", "user.name", "Pipeline Test")
	gitMust(t, dir, "", "config", "user.email", "pipeline-test@example.invalid")
	gitMust(t, dir, "", "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, dir, "", "add", "README.md")
	gitMust(t, dir, "", "commit", "-qm", "initial commit")
	canon, err := filepath.EvalSymlinks(dir)
	if err != nil {
		canon = dir
	}
	head := gitMust(t, canon, "", "rev-parse", "HEAD")
	return canon, head
}

func mountOrphanMaxaVault(t *testing.T, repo string) (vaultDir string, firstVaultSHA string) {
	t.Helper()
	tree := gitMust(t, repo, "", "mktree")
	initCommit := gitMust(t, repo, "", "commit-tree", tree, "-m", "init maxa-vault")
	gitMust(t, repo, "", "update-ref", VaultBranchRef, initCommit)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("/.maxa/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, repo, "", "add", ".gitignore")
	gitMust(t, repo, "", "commit", "-qm", "ignore .maxa")

	vaultPath := filepath.Join(repo, ".maxa")
	gitMust(t, repo, "", "worktree", "add", "-q", vaultPath, "maxa-vault")
	canonVault, err := filepath.EvalSymlinks(vaultPath)
	if err != nil {
		canonVault = vaultPath
	}
	return canonVault, initCommit
}

func TestDualRootResolutionAndEnvSanitization(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")

	// Inject hostile GIT_* env vars that must be stripped by SanitizedGitEnv.
	t.Setenv("GIT_DIR", "/nonexistent/hostile/git-dir")
	t.Setenv("GIT_WORK_TREE", "/nonexistent/hostile/work-tree")
	t.Setenv("GIT_COMMON_DIR", "/nonexistent/hostile/common-dir")
	t.Setenv("GIT_INDEX_FILE", "/nonexistent/hostile/index")
	t.Setenv("GIT_CEILING_DIRECTORIES", "/nonexistent/hostile")

	// 1. mounted maxa-vault + linked code worktree
	repoMounted, _ := initTestRepo(t, filepath.Join(base, "repo-mounted"))
	vaultMounted, _ := mountOrphanMaxaVault(t, repoMounted)
	wtFeat := filepath.Join(base, "wt-combat")
	gitMust(t, repoMounted, "", "worktree", "add", "-q", "-b", "ws/combat-ai", wtFeat)

	drMounted, err := ResolveDualRoot(vaultMounted, dataDir)
	if err != nil {
		t.Fatalf("ResolveDualRoot(mounted) failed: %v", err)
	}
	if drMounted.VaultMode != "mounted" || !drMounted.IsGit || drMounted.PrimaryRoot != repoMounted {
		t.Fatalf("unexpected mounted DualRoot: %+v", drMounted)
	}
	if !drMounted.ActiveCodeBranches["ws/combat-ai"] {
		t.Fatalf("expected active code branch ws/combat-ai, got %+v", drMounted.ActiveCodeBranches)
	}
	if drMounted.ActiveCodeBranches["maxa-vault"] {
		t.Fatalf("vault branch maxa-vault must be excluded from ActiveCodeBranches: %+v", drMounted.ActiveCodeBranches)
	}

	// 2. legacy_inline
	repoInline, _ := initTestRepo(t, filepath.Join(base, "repo-inline"))
	vaultInline := filepath.Join(repoInline, ".maxa")
	if err := os.MkdirAll(vaultInline, 0o700); err != nil {
		t.Fatal(err)
	}
	drInline, err := ResolveDualRoot(vaultInline, dataDir)
	if err != nil {
		t.Fatalf("ResolveDualRoot(legacy_inline) failed: %v", err)
	}
	if drInline.VaultMode != "legacy_inline" || !drInline.IsGit || drInline.PrimaryRoot != repoInline {
		t.Fatalf("unexpected legacy_inline DualRoot: %+v", drInline)
	}

	// 3. standalone (non-Git)
	standaloneProj := filepath.Join(base, "standalone")
	standaloneVault := filepath.Join(standaloneProj, ".maxa")
	if err := os.MkdirAll(standaloneVault, 0o700); err != nil {
		t.Fatal(err)
	}
	drStandalone, err := ResolveDualRoot(standaloneVault, dataDir)
	if err != nil {
		t.Fatalf("ResolveDualRoot(standalone) failed: %v", err)
	}
	if drStandalone.VaultMode != "standalone" || drStandalone.IsGit {
		t.Fatalf("unexpected standalone DualRoot: %+v", drStandalone)
	}

	// 4. symlink fail-closed
	repoSym, _ := initTestRepo(t, filepath.Join(base, "repo-sym"))
	symVault := filepath.Join(repoSym, ".maxa")
	if err := os.Symlink(standaloneVault, symVault); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveDualRoot(symVault, dataDir); err == nil || !strings.Contains(err.Error(), "VAULT_SYMLINK_FORBIDDEN") {
		t.Fatalf("expected VAULT_SYMLINK_FORBIDDEN, got %v", err)
	}
}

func TestGitBranchProbeFourStates(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repo, _ := initTestRepo(t, filepath.Join(base, "repo"))
	vaultDir, _ := mountOrphanMaxaVault(t, repo)
	baseSHA := gitMust(t, repo, "", "rev-parse", "HEAD")

	// State 1: unborn branch (does not exist)
	// State 2: active branch in linked worktree with 2 commits, matching verified_sha
	wtActive := filepath.Join(base, "wt-active")
	gitMust(t, repo, "", "worktree", "add", "-q", "-b", "ws/active-feat", wtActive)
	_ = os.WriteFile(filepath.Join(wtActive, "feat.txt"), []byte("a\n"), 0o644)
	gitMust(t, wtActive, "", "add", "feat.txt")
	gitMust(t, wtActive, "", "commit", "-qm", "feat 1")
	activeVerifiedSHA := gitMust(t, wtActive, "", "rev-parse", "HEAD")

	// Active branch with post-verification commit (matches_verified_sha == false)
	wtPostVerify := filepath.Join(base, "wt-post-verify")
	gitMust(t, repo, "", "worktree", "add", "-q", "-b", "ws/post-verify", wtPostVerify)
	_ = os.WriteFile(filepath.Join(wtPostVerify, "pv.txt"), []byte("v1\n"), 0o644)
	gitMust(t, wtPostVerify, "", "add", "pv.txt")
	gitMust(t, wtPostVerify, "", "commit", "-qm", "verified commit")
	pvVerifiedSHA := gitMust(t, wtPostVerify, "", "rev-parse", "HEAD")
	_ = os.WriteFile(filepath.Join(wtPostVerify, "pv.txt"), []byte("v2\n"), 0o644)
	gitMust(t, wtPostVerify, "", "add", "pv.txt")
	gitMust(t, wtPostVerify, "", "commit", "-qm", "unverified extra commit")

	// State 3: merged branch (both ref-present and ref-deleted-with-merged-sha)
	gitMust(t, repo, "", "checkout", "-q", "-b", "ws/merged-feat")
	_ = os.WriteFile(filepath.Join(repo, "merged.txt"), []byte("done\n"), 0o644)
	gitMust(t, repo, "", "add", "merged.txt")
	gitMust(t, repo, "", "commit", "-qm", "merged feature")
	mergedBranchTip := gitMust(t, repo, "", "rev-parse", "HEAD")
	gitMust(t, repo, "", "checkout", "-q", "main")
	gitMust(t, repo, "", "merge", "-q", "--no-ff", "ws/merged-feat", "-m", "merge ws/merged-feat")
	mergeCommitSHA := gitMust(t, repo, "", "rev-parse", "HEAD")

	// State 4: diverged_or_stale (force-amended away from verified_sha)
	wtDiverged := filepath.Join(base, "wt-diverged")
	gitMust(t, repo, "", "worktree", "add", "-q", "-b", "ws/diverged", wtDiverged)
	_ = os.WriteFile(filepath.Join(wtDiverged, "div.txt"), []byte("v1\n"), 0o644)
	gitMust(t, wtDiverged, "", "add", "div.txt")
	gitMust(t, wtDiverged, "", "commit", "-qm", "verified commit")
	divVerifiedSHA := gitMust(t, wtDiverged, "", "rev-parse", "HEAD")
	_ = os.WriteFile(filepath.Join(wtDiverged, "div.txt"), []byte("amended\n"), 0o644)
	gitMust(t, wtDiverged, "", "add", "div.txt")
	gitMust(t, wtDiverged, "", "commit", "-q", "--amend", "-m", "amended commit")

	dr, err := ResolveDualRoot(vaultDir, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	headSHA, _, _, ok := PrimaryHeadState(dr)
	if !ok || headSHA != mergeCommitSHA {
		t.Fatalf("PrimaryHeadState = %q (ok=%v), want %q", headSHA, ok, mergeCommitSHA)
	}

	// 1. unborn
	pUnborn := ProbeCodeBranch(dr, headSHA, "ws/not-created", baseSHA, "", "")
	if pUnborn.State != "unborn" || pUnborn.HasActiveWorktree {
		t.Fatalf("unborn probe = %+v", pUnborn)
	}

	// 2a. active matching verified_sha (and behind main by 2 commits from merge)
	pActive := ProbeCodeBranch(dr, headSHA, "ws/active-feat", baseSHA, activeVerifiedSHA, "")
	if pActive.State != "active" || pActive.HeadSHA != activeVerifiedSHA || pActive.AheadCount != 1 || pActive.BehindCount != 2 || !pActive.MatchesVerifiedSHA || !pActive.HasActiveWorktree {
		t.Fatalf("active probe = %+v", pActive)
	}

	// 2b. active with post-verification commit (matches_verified_sha == false)
	pPost := ProbeCodeBranch(dr, headSHA, "ws/post-verify", baseSHA, pvVerifiedSHA, "")
	if pPost.State != "active" || pPost.AheadCount != 2 || pPost.MatchesVerifiedSHA || !pPost.HasActiveWorktree {
		t.Fatalf("post-verify active probe = %+v", pPost)
	}

	// 3a. merged (branch ref still present)
	pMerged := ProbeCodeBranch(dr, headSHA, "ws/merged-feat", baseSHA, mergedBranchTip, mergeCommitSHA)
	if pMerged.State != "merged" || pMerged.HeadSHA != mergedBranchTip {
		t.Fatalf("merged probe = %+v", pMerged)
	}

	// 3b. merged after branch deletion (resolved via merged_sha)
	gitMust(t, repo, "", "branch", "-D", "ws/merged-feat")
	pMergedDeleted := ProbeCodeBranch(dr, headSHA, "ws/merged-feat", baseSHA, mergedBranchTip, mergeCommitSHA)
	if pMergedDeleted.State != "merged" || pMergedDeleted.HeadSHA != mergeCommitSHA {
		t.Fatalf("merged-deleted probe = %+v", pMergedDeleted)
	}

	// 4. diverged_or_stale (force-amended away from verified_sha)
	pDiv := ProbeCodeBranch(dr, headSHA, "ws/diverged", baseSHA, divVerifiedSHA, "")
	if pDiv.State != "diverged_or_stale" || pDiv.MatchesVerifiedSHA {
		t.Fatalf("diverged probe = %+v", pDiv)
	}
}

func TestTwoPlaneDriftAndForwardRestorePlaneA(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repo, _ := initTestRepo(t, filepath.Join(base, "repo"))
	vaultDir, _ := mountOrphanMaxaVault(t, repo)

	// Code commit C1
	c1 := gitMust(t, repo, "", "rev-parse", "HEAD")

	// Plane A v1 in maxa-vault + checkpoint #1
	_ = os.MkdirAll(filepath.Join(vaultDir, "specs", "changes", "active-change"), 0o700)
	_ = os.MkdirAll(filepath.Join(vaultDir, "rules"), 0o700)
	_ = os.WriteFile(filepath.Join(vaultDir, "AGENTS.md"), []byte("agents v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "specs", "core.md"), []byte("formal spec v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "rules", "r1.md"), []byte("rule v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "specs", "log.md"), []byte("log entry 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "specs", "changes", "active-change", "spec.md"), []byte("change v1\n"), 0o644)
	gitMust(t, vaultDir, "", "add", "-A")
	gitMust(t, vaultDir, "", "commit", "-qm", "vault v1")
	v1 := gitMust(t, vaultDir, "", "rev-parse", "HEAD")

	cp1 := CheckpointsHeader + "\n" + "1\t2026-11-30T01:00:00Z\t" + c1 + "\t" + v1 + "\tmain\tvault_init\t-\t-\n"
	_ = os.WriteFile(filepath.Join(vaultDir, "checkpoints.tsv"), []byte(cp1), 0o644)
	gitMust(t, vaultDir, "", "add", "checkpoints.tsv")
	gitMust(t, vaultDir, "", "commit", "-qm", "checkpoint 1")

	// Code commit C2
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("v2\n"), 0o644)
	gitMust(t, repo, "", "add", "README.md")
	gitMust(t, repo, "", "commit", "-qm", "code v2")
	c2 := gitMust(t, repo, "", "rev-parse", "HEAD")

	// Plane A v2 + Plane B updates in maxa-vault + checkpoint #2
	_ = os.WriteFile(filepath.Join(vaultDir, "AGENTS.md"), []byte("agents v2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "specs", "core.md"), []byte("formal spec v2 BREAKING\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "specs", "extra-v2.md"), []byte("only in v2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "specs", "log.md"), []byte("log entry 1\nlog entry 2 (live Plane B)\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vaultDir, "specs", "changes", "active-change", "spec.md"), []byte("live Plane B change!\n"), 0o644)
	gitMust(t, vaultDir, "", "add", "-A")
	gitMust(t, vaultDir, "", "commit", "-qm", "vault v2")
	v2 := gitMust(t, vaultDir, "", "rev-parse", "HEAD")

	cp2 := cp1 + "2\t2026-11-30T02:00:00Z\t" + c2 + "\t" + v2 + "\tmain\tspec_promote\tcombat-v2\t-\n"
	_ = os.WriteFile(filepath.Join(vaultDir, "checkpoints.tsv"), []byte(cp2), 0o644)
	gitMust(t, vaultDir, "", "add", "checkpoints.tsv")
	gitMust(t, vaultDir, "", "commit", "-qm", "checkpoint 2")

	dr, err := ResolveDualRoot(vaultDir, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ReadCheckpoints(vaultDir)
	if err != nil || len(rows) != 2 {
		t.Fatalf("ReadCheckpoints = %d, err=%v", len(rows), err)
	}

	// 1. aligned at C2
	if d := EvaluateTwoPlaneDrift(dr, rows); d.DriftState != "aligned" {
		t.Fatalf("at C2 expected aligned, got %+v", d)
	}

	// 2. ahead at C3
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("v3\n"), 0o644)
	gitMust(t, repo, "", "add", "README.md")
	gitMust(t, repo, "", "commit", "-qm", "code v3")
	if d := EvaluateTwoPlaneDrift(dr, rows); d.DriftState != "ahead" {
		t.Fatalf("at C3 expected ahead, got %+v", d)
	}

	// 3. historical_view when detached at C1
	gitMust(t, repo, "", "checkout", "-q", "--detach", c1)
	if d := EvaluateTwoPlaneDrift(dr, rows); d.DriftState != "historical_view" || !d.Detached {
		t.Fatalf("detached at C1 expected historical_view, got %+v", d)
	}

	// 4. code_rewound when named branch main resets hard to C1
	gitMust(t, repo, "", "checkout", "-q", "main")
	gitMust(t, repo, "", "reset", "-q", "--hard", c1)
	if d := EvaluateTwoPlaneDrift(dr, rows); d.DriftState != "code_rewound" || d.RewoundAcknowledged {
		t.Fatalf("reset to C1 expected unacknowledged code_rewound, got %+v", d)
	}

	// 5. inspect_only writes rewound-ack.json under lock_dir (not in vaultDir)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	_, dAck, err := ResolveCodeRewoundLocked(dr, "inspect_only", "combat-v2", now)
	if err != nil {
		t.Fatalf("inspect_only failed: %v", err)
	}
	if dAck.DriftState != "code_rewound" || !dAck.RewoundAcknowledged {
		t.Fatalf("expected acknowledged code_rewound, got %+v", dAck)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "rewound-ack.json")); !os.IsNotExist(err) {
		t.Fatalf("rewound-ack.json must NOT be created inside vaultDir")
	}

	// 6. restore_plane_a creates forward commit on maxa-vault, restores Plane A, preserves Plane B
	newCP, dRestored, err := ResolveCodeRewoundLocked(dr, "restore_plane_a", "combat-v2", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("restore_plane_a failed: %v", err)
	}
	if newCP == nil || newCP.Seq != 3 || newCP.Reason != "plane_a_restore" || newCP.CodeSHA != c1 {
		t.Fatalf("unexpected new checkpoint: %+v", newCP)
	}
	if dRestored.DriftState != "aligned" || dRestored.BaselineCodeSHA != c1 || dRestored.RewoundAcknowledged {
		t.Fatalf("expected aligned after restore_plane_a, got %+v", dRestored)
	}

	// Plane A restored to v1
	gotCore, _ := os.ReadFile(filepath.Join(vaultDir, "specs", "core.md"))
	if string(gotCore) != "formal spec v1\n" {
		t.Fatalf("specs/core.md = %q, want formal spec v1", string(gotCore))
	}
	if _, err := os.Stat(filepath.Join(vaultDir, "specs", "extra-v2.md")); !os.IsNotExist(err) {
		t.Fatalf("specs/extra-v2.md should be removed after restore_plane_a")
	}
	// Plane B untouched!
	gotLog, _ := os.ReadFile(filepath.Join(vaultDir, "specs", "log.md"))
	if !strings.Contains(string(gotLog), "live Plane B") {
		t.Fatalf("Plane B specs/log.md was clobbered: %q", string(gotLog))
	}
	gotChange, _ := os.ReadFile(filepath.Join(vaultDir, "specs", "changes", "active-change", "spec.md"))
	if string(gotChange) != "live Plane B change!\n" {
		t.Fatalf("Plane B specs/changes/ was clobbered: %q", string(gotChange))
	}
	// History strictly forward (v2 is still an ancestor of maxa-vault HEAD)
	vaultHead := gitMust(t, vaultDir, "", "rev-parse", "HEAD")
	if !isGitAncestor(vaultDir, v2, vaultHead) {
		t.Fatalf("maxa-vault history was rewritten! v2=%s not ancestor of HEAD=%s", v2, vaultHead)
	}
	// Archived newCP.VaultSHA reproduces exact v1 Plane A contract
	archivedCore := gitMust(t, vaultDir, "", "show", newCP.VaultSHA+":specs/core.md")
	if archivedCore != "formal spec v1" {
		t.Fatalf("archived Plane A specs/core.md = %q, want formal spec v1", archivedCore)
	}
}

func TestInspectSpecSemanticSHAStability(t *testing.T) {
	vaultDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(vaultDir, "specs"), 0o700)

	specV1 := "---\n" +
		"title: \"核心规格\"\n" +
		"updated: 2026-11-29\n" +
		"accepted_at: 2026-11-29\n" +
		"authority: proposed\n" +
		"status: draft\n" +
		"capability: combat\n" +
		"sources:\n  - meetings/a.md\n" +
		"---\n\n# Combat\n\n<!-- draft comment -->\nMust deal damage.  \n\n\n\n## Scenario\n- OK\n"

	// Non-semantic edits: updated, accepted_at, sources, HTML comment, CRLF, trailing spaces, extra blank lines.
	specV1Noisy := "---\n" +
		"title: \"核心规格\"\n" +
		"updated: 2026-12-05\n" +
		"accepted_at: 2026-12-05\n" +
		"authority: proposed\n" +
		"status: draft\n" +
		"capability: combat\n" +
		"sources:\n  - meetings/b.md\n" +
		"---\r\n\r\n# Combat\r\n\r\n<!-- completely different\nmultiline comment -->\r\nMust deal damage.\r\n\r\n## Scenario\r\n- OK\r\n"

	// Semantic edit: normative clause changed.
	specV2Semantic := strings.ReplaceAll(specV1, "Must deal damage.", "Must deal double damage.")

	specPath := filepath.Join(vaultDir, "specs", "s1.md")
	_ = os.WriteFile(specPath, []byte(specV1), 0o600)

	v, err := vault.New(vaultDir, vault.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	r1 := InspectSpec(v, ".maxa/specs/s1.md")
	// Overwrite same path with non-semantic edits (same vault-relative path as inspect_spec.py FILE:<rel> hashing).
	_ = os.WriteFile(specPath, []byte(specV1Noisy), 0o600)
	r1Noisy := InspectSpec(v, "specs/s1.md")
	// Overwrite same path with normative clause change.
	_ = os.WriteFile(specPath, []byte(specV2Semantic), 0o600)
	r2 := InspectSpec(v, "specs/s1.md")
	rMissing := InspectSpec(v, "specs/missing.md")

	if !r1.Exists || r1.Status != "draft" || r1.Authority != "proposed" || len(r1.SemanticSHA256) != 64 {
		t.Fatalf("unexpected r1: %+v", r1)
	}
	if r1.SemanticSHA256 != r1Noisy.SemanticSHA256 {
		t.Fatalf("semantic_sha256 changed on non-semantic edits: %s vs %s", r1.SemanticSHA256, r1Noisy.SemanticSHA256)
	}
	if r1.SemanticSHA256 == r2.SemanticSHA256 {
		t.Fatalf("semantic_sha256 did not change on normative clause edit")
	}
	if rMissing.Exists || rMissing.SemanticSHA256 != "" {
		t.Fatalf("unexpected missing spec summary: %+v", rMissing)
	}
}

func TestPipelineNoteMutationsPreserveHumanNotes(t *testing.T) {
	humanSection := "保留这行人工备注：  \n- 不能丢失空格与链接 [[specs/core]]"
	raw := []byte("---\n" +
		"title: \"战斗系统 v2 流水线\"\n" +
		"created: \"2026-11-30\"\n" +
		"updated: \"2026-11-30T08:00:00Z\"\n" +
		"type: pipeline\n" +
		"tags:\n  - pipelines/software-shape-slice\n  - status/active\n" +
		"sources: []\n" +
		"confidence: high\n" +
		"schema_version: 1\n" +
		"slug: combat-v2\n" +
		"status: active\n" +
		"preset_id: software-shape-slice\n" +
		"preset_source: global\n" +
		"preset_revision_sha256: abcdef123456\n" +
		"current_phase_id: parallel-slices\n" +
		"freeze_state: none\n" +
		"custom_extra_field: keep-me\n" +
		"phases:\n" +
		"  - id: parallel-slices\n" +
		"    title: 并行切片\n" +
		"    topology: fan_out\n" +
		"    status: active\n" +
		"    slices:\n" +
		"      - id: combat-ai\n" +
		"        title: 战斗 AI\n" +
		"        kind: code\n" +
		"        status: in_progress\n" +
		"        certainty: uphill\n" +
		"        branch: ws/combat-ai\n" +
		"        rework_count: 0\n" +
		"        max_rework: 3\n" +
		"transitions: []\n" +
		"---\n\n" +
		"# 续接卡\n\n当前阶段：并行切片\n\n" +
		"## 人工备注\n\n" +
		HumanNotesStartMarker + "\n" +
		humanSection + "\n" +
		HumanNotesEndMarker + "\n")

	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	// 1. set_slice_certainty preserves human notes & unknown keys verbatim
	afterCert, noteCert, err := PatchSetSliceCertainty(raw, "combat-v2", "pipelines/combat-v2.md", "parallel-slices", "combat-ai", "downhill", now)
	if err != nil {
		t.Fatalf("PatchSetSliceCertainty failed: %v", err)
	}
	if noteCert.Phases[0].Slices[0].Certainty != "downhill" {
		t.Fatalf("certainty = %q, want downhill", noteCert.Phases[0].Slices[0].Certainty)
	}
	if noteCert.HumanNotesMarkdown != humanSection {
		t.Fatalf("human notes altered: %q vs %q", noteCert.HumanNotesMarkdown, humanSection)
	}
	if !strings.Contains(string(afterCert), "custom_extra_field: keep-me") {
		t.Fatalf("unknown frontmatter key lost:\n%s", string(afterCert))
	}

	// 2. update_external_wait enter & resolve preserves human notes verbatim
	afterWait, noteWait, err := PatchUpdateExternalWait(afterCert, "combat-v2", "pipelines/combat-v2.md", ExternalWaitUpdate{
		Provider:      "Steam",
		SubmissionRef: "BUILD-42",
		SubmittedAt:   "2026-11-30T10:00:00Z",
		ExpectedBy:    "2026-12-05T10:00:00Z",
		Note:          "store review",
	}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("enter external_wait failed: %v", err)
	}
	if noteWait.Status != "external_wait" || noteWait.ExternalWait == nil || noteWait.ExternalWait.Provider != "Steam" || noteWait.HumanNotesMarkdown != humanSection {
		t.Fatalf("unexpected note after enter external_wait: %+v", noteWait)
	}
	afterResolve, noteResolved, err := PatchUpdateExternalWait(afterWait, "combat-v2", "pipelines/combat-v2.md", ExternalWaitUpdate{
		Resolve: true,
		Outcome: "approved",
		Note:    "passed certification",
	}, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("resolve external_wait failed: %v", err)
	}
	if noteResolved.Status != "active" || noteResolved.ExternalWait.Outcome != "approved" || noteResolved.HumanNotesMarkdown != humanSection {
		t.Fatalf("unexpected note after resolve external_wait: %+v", noteResolved)
	}

	// 3. update_human_notes preserves frontmatter & Continuation Card byte-for-byte
	markerPos := bytes.Index(afterResolve, []byte(HumanNotesStartMarker))
	prefixBefore := string(afterResolve[:markerPos+len(HumanNotesStartMarker)])
	afterNotes, noteUpdated, err := PatchUpdateHumanNotes(afterResolve, "combat-v2", "pipelines/combat-v2.md", "更新后的人工备注\n第二行")
	if err != nil {
		t.Fatalf("PatchUpdateHumanNotes failed: %v", err)
	}
	if !strings.HasPrefix(string(afterNotes), prefixBefore) {
		t.Fatalf("frontmatter or continuation card modified by PatchUpdateHumanNotes!")
	}
	if noteUpdated.HumanNotesMarkdown != "更新后的人工备注\n第二行" {
		t.Fatalf("updated human notes = %q", noteUpdated.HumanNotesMarkdown)
	}
}

func TestParsePipelinePhaseNestedAppetiteBackfill(t *testing.T) {
	raw := []byte("---\n" +
		"title: \"嵌套 Appetite 解析验证\"\n" +
		"created: \"2026-11-30\"\n" +
		"updated: \"2026-11-30T02:11:17Z\"\n" +
		"type: pipeline\n" +
		"tags: [\"pipelines/software-lite\", \"status/active\"]\n" +
		"sources: []\n" +
		"confidence: high\n" +
		"schema_version: 1\n" +
		"slug: nested-appetite\n" +
		"status: active\n" +
		"preset_id: software-lite\n" +
		"preset_source: global\n" +
		"current_phase_id: shape\n" +
		"freeze_state: none\n" +
		"phases:\n" +
		"  - id: shape\n" +
		"    title: 塑形与规格\n" +
		"    topology: trunk\n" +
		"    status: active\n" +
		"    appetite:\n" +
		"      budget_days: 7\n" +
		"      started_at: '2026-11-30T02:11:17Z'\n" +
		"      due_at: '2026-12-07T02:11:17Z'\n" +
		"    slices: []\n" +
		"  - id: override-check\n" +
		"    title: 顶层优先校验\n" +
		"    topology: trunk\n" +
		"    status: pending\n" +
		"    appetite_days: 10\n" +
		"    started_at: '2026-12-01T00:00:00Z'\n" +
		"    due_at: '2026-12-11T00:00:00Z'\n" +
		"    appetite:\n" +
		"      budget_days: 5\n" +
		"      started_at: '2026-11-01T00:00:00Z'\n" +
		"      due_at: '2026-11-06T00:00:00Z'\n" +
		"    slices: []\n" +
		"transitions: []\n" +
		"---\n\n# 续接卡\n")

	note, err := ParsePipelineNote(raw, "nested-appetite", "pipelines/nested-appetite.md")
	if err != nil || note == nil {
		t.Fatalf("ParsePipelineNote failed: note=%v err=%v", note, err)
	}
	if len(note.Phases) != 2 {
		t.Fatalf("expected 2 phases, got %d", len(note.Phases))
	}

	p0 := note.Phases[0]
	if p0.Appetite == nil || p0.Appetite.BudgetDays == nil || *p0.Appetite.BudgetDays != 7 {
		t.Fatalf("expected phase[0].Appetite preserved, got %+v", p0.Appetite)
	}
	if p0.AppetiteDays == nil || *p0.AppetiteDays != 7 {
		t.Fatalf("phase[0].AppetiteDays = %v, want 7", p0.AppetiteDays)
	}
	if p0.StartedAt != "2026-11-30T02:11:17Z" || p0.DueAt != "2026-12-07T02:11:17Z" {
		t.Fatalf("phase[0] timestamps = (%q, %q), want (2026-11-30T02:11:17Z, 2026-12-07T02:11:17Z)", p0.StartedAt, p0.DueAt)
	}

	// Explicit top-level fields must take precedence over nested appetite.
	p1 := note.Phases[1]
	if p1.AppetiteDays == nil || *p1.AppetiteDays != 10 || p1.StartedAt != "2026-12-01T00:00:00Z" || p1.DueAt != "2026-12-11T00:00:00Z" {
		t.Fatalf("explicit top-level phase fields overwritten: %+v", p1)
	}
}

func TestParseWorkflowV3MarkdownAndHumanNotes(t *testing.T) {
	rawMain := []byte("---\n" +
		"title: Workflow v3 交付流\n" +
		"type: pipeline\n" +
		"kind: main\n" +
		"status: active\n" +
		"current_node: P2\n" +
		"driver_save_id: \"save-orch-main\"\n" +
		"created: 2026-12-15\n" +
		"updated: 2026-12-16\n" +
		"---\n\n" +
		"# Workflow v3 交付流\n\n" +
		"```markdown\n" +
		"### [ACTIVE] FAKE: fenced example must be ignored\n" +
		"- [x] [TASK: fake/task_999] must be ignored\n" +
		"```\n\n" +
		"### [DONE] P1: 规格收敛\n\n" +
		"- [X] [TASK: wf-v3/task_001] 梳理范围 (single_role; owner: architect)\n" +
		"- [x] [MEETING: spec-review] 规格评审 -> [[meetings/2026-12-15-spec-review]] (verdict: APPROVE_SPEC)\n" +
		"- [x] [MILESTONE: spec-locked] 规格锁定 (gate: meeting:spec-review)\n\n" +
		"### [ACTIVE] P2: 并行实现\n\n" +
		"- [ ] [TASK: wf-v3/task_002] 核心服务端实现 (single_role; owner: backend-engineer)\n" +
		"- [ ] [SUB: sub-ui] 前端工作树切片 -> [[pipelines/sub-ui]]\n" +
		"- [ ] [MEETING: gate-review] 门禁终审 -> [[meetings/YYYY-MM-DD-gate-review]] (verdict: GO)\n" +
		"- [ ] [MILESTONE: impl-ready] 实现准出 (gate: meeting:gate-review)\n\n" +
		"### [SKIPPED] P3: 旧兼容分支\n\n" +
		"- [ ] 说明条目\n\n" +
		"### 演进记录\n\n" +
		"- 2026-12-16: 跳过 P3。\n\n" +
		"### 人工备注\n\n" +
		"<!-- 人类异步备注区：Agent 推进前必读，禁止覆写本节内容 -->\n" +
		"请先收敛 Go API 契约。\n")

	note, err := ParsePipelineNote(rawMain, "wf-v3", "pipelines/wf-v3.md")
	if err != nil || note == nil {
		t.Fatalf("ParsePipelineNote(v3) failed: note=%v err=%v", note, err)
	}
	if !note.IsV3() || note.Kind != "main" || note.Status != "active" || note.CurrentNode != "P2" || note.CurrentPhaseID != "P2" {
		t.Fatalf("unexpected v3 header fields: %+v", note)
	}
	if note.DriverSaveID != "save-orch-main" || note.Created != "2026-12-15" || note.Updated != "2026-12-16" {
		t.Fatalf("unexpected v3 date/save fields: driver=%q created=%q updated=%q", note.DriverSaveID, note.Created, note.Updated)
	}
	if note.HumanNotesMarkdown != "请先收敛 Go API 契约。" {
		t.Fatalf("HumanNotesMarkdown = %q", note.HumanNotesMarkdown)
	}
	if strings.Contains(note.RenderedCardMarkdown, "请先收敛 Go API 契约。") {
		t.Fatalf("RenderedCardMarkdown should omit ### 人工备注 section:\n%s", note.RenderedCardMarkdown)
	}
	if len(note.Phases) != 3 {
		t.Fatalf("expected 3 phases (fenced fake ignored), got %d: %+v", len(note.Phases), note.Phases)
	}

	p0 := note.Phases[0]
	if p0.ID != "P1" || p0.Status != "done" || p0.Topology != "trunk" {
		t.Fatalf("unexpected P1: %+v", p0)
	}
	if p0.JoinGate == nil || p0.JoinGate.EffectiveMeetingID() != "2026-12-15-spec-review" || p0.JoinGate.Verdict != "APPROVE_SPEC" || p0.JoinGate.Status != "completed" {
		t.Fatalf("unexpected P1 JoinGate: %+v", p0.JoinGate)
	}
	if len(p0.Checklist) != 3 || p0.Checklist[0].Kind != "task" || !p0.Checklist[0].Checked || p0.Checklist[0].TaskRef != "wf-v3/task_001" {
		t.Fatalf("unexpected P1 checklist: %+v", p0.Checklist)
	}
	if p0.Checklist[1].Kind != "meeting" || p0.Checklist[1].MeetingStem != "2026-12-15-spec-review" || p0.Checklist[1].ExpectedVerdict != "APPROVE_SPEC" {
		t.Fatalf("unexpected P1 meeting item: %+v", p0.Checklist[1])
	}
	if p0.Checklist[2].Kind != "milestone" || p0.Checklist[2].MilestoneID != "spec-locked" || p0.Checklist[2].Gate != "meeting:spec-review" {
		t.Fatalf("unexpected P1 milestone item: %+v", p0.Checklist[2])
	}

	p1 := note.Phases[1]
	if p1.ID != "P2" || p1.Status != "active" || p1.Topology != "fan_out" || len(p1.Slices) != 2 {
		t.Fatalf("unexpected P2: %+v", p1)
	}
	if p1.Slices[0].TaskRef != "wf-v3/task_002" || p1.Slices[1].SubSlug != "sub-ui" {
		t.Fatalf("unexpected P2 slices: %+v", p1.Slices)
	}
	// Placeholder template stem YYYY-MM-DD-gate-review must NOT be treated as a concrete meeting_id.
	if p1.JoinGate == nil || p1.JoinGate.EffectiveMeetingID() != "" || p1.JoinGate.Meeting == nil || p1.JoinGate.Meeting.MeetingType != "gate-review" {
		t.Fatalf("unexpected P2 JoinGate: %+v", p1.JoinGate)
	}

	if note.Phases[2].ID != "P3" || note.Phases[2].Status != "skipped" {
		t.Fatalf("unexpected P3: %+v", note.Phases[2])
	}

	// PatchUpdateHumanNotes on v3 heading preserves ### [DONE], ### 演进记录, and instruction comment.
	updatedBytes, updatedNote, err := PatchUpdateHumanNotes(rawMain, "wf-v3", "pipelines/wf-v3.md", "新增备注一行\n第二行")
	if err != nil {
		t.Fatalf("PatchUpdateHumanNotes(v3) failed: %v", err)
	}
	updatedStr := string(updatedBytes)
	if strings.Contains(updatedStr, HumanNotesStartMarker) {
		t.Fatalf("v3 human notes patch should not inject v2 HTML markers:\n%s", updatedStr)
	}
	if !strings.Contains(updatedStr, "<!-- 人类异步备注区：Agent 推进前必读，禁止覆写本节内容 -->") ||
		!strings.Contains(updatedStr, "### [DONE] P1: 规格收敛") ||
		!strings.Contains(updatedStr, "- 2026-12-16: 跳过 P3。") {
		t.Fatalf("v3 sections or instruction comment lost:\n%s", updatedStr)
	}
	if updatedNote.HumanNotesMarkdown != "新增备注一行\n第二行" {
		t.Fatalf("updated HumanNotesMarkdown = %q", updatedNote.HumanNotesMarkdown)
	}

	// Sub-workflow parsing (kind: sub, parent, waiting_human)
	rawSub := []byte("---\n" +
		"title: 前端切片子流\n" +
		"type: pipeline\n" +
		"kind: sub\n" +
		"status: waiting_human\n" +
		"current_node: W1\n" +
		"parent: \"wf-v3#P2\"\n" +
		"driver_save_id: \"save-sub-1\"\n" +
		"created: 2026-12-16\n" +
		"updated: 2026-12-16\n" +
		"---\n\n" +
		"### [ACTIVE] W1: 构建组件\n\n" +
		"- [ ] [TASK: slice-ui/task_001] 实现视图\n\n" +
		"### 演进记录\n\n### 人工备注\n")

	subNote, err := ParsePipelineNote(rawSub, "sub-ui", "pipelines/sub-ui.md")
	if err != nil || subNote == nil {
		t.Fatalf("ParsePipelineNote(sub) failed: err=%v", err)
	}
	if subNote.Kind != "sub" || subNote.Parent != "wf-v3#P2" || subNote.Status != "waiting_human" || subNote.CurrentNode != "W1" || subNote.DriverSaveID != "save-sub-1" {
		t.Fatalf("unexpected subNote: %+v", subNote)
	}
	if !reflect.DeepEqual(len(subNote.ChecklistItems), 1) {
		t.Fatalf("unexpected subNote checklist len=%d", len(subNote.ChecklistItems))
	}

	// v2-only mutations (set_slice_certainty and update_external_wait) must be rejected on v3 notes.
	if _, _, err := PatchSetSliceCertainty(updatedBytes, "wf-v3", "pipelines/wf-v3.md", "P2", "task-1", "downhill", time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)); !errors.Is(err, ErrInvalidPipelineMutation) {
		t.Fatalf("PatchSetSliceCertainty(v3) err = %v, want ErrInvalidPipelineMutation", err)
	}
	if _, _, err := PatchUpdateExternalWait(updatedBytes, "wf-v3", "pipelines/wf-v3.md", ExternalWaitUpdate{
		Provider:    "CI",
		SubmittedAt: "2026-12-16T02:00:00Z",
	}, time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)); !errors.Is(err, ErrInvalidPipelineMutation) {
		t.Fatalf("PatchUpdateExternalWait enter(v3) err = %v, want ErrInvalidPipelineMutation", err)
	}
	if _, _, err := PatchUpdateExternalWait(updatedBytes, "wf-v3", "pipelines/wf-v3.md", ExternalWaitUpdate{
		Resolve: true,
		Outcome: "approved",
	}, time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)); !errors.Is(err, ErrInvalidPipelineMutation) {
		t.Fatalf("PatchUpdateExternalWait resolve(v3) err = %v, want ErrInvalidPipelineMutation", err)
	}

	// v3 frontmatter updated date keeps YYYY-MM-DD and clamps so created <= updated always holds,
	// without injecting v2 baseline or transitions blocks.
	rewoundBytes, rewoundNote, err := PatchRecordRewoundResolution(
		updatedBytes, "wf-v3", "pipelines/wf-v3.md", "inspect_only", nil,
		time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("PatchRecordRewoundResolution(v3) failed: %v", err)
	}
	if rewoundNote.Updated != "2026-12-16" || !strings.Contains(string(rewoundBytes), `updated: "2026-12-16"`) {
		t.Fatalf("expected YYYY-MM-DD updated on v3 note, got %q\n%s", rewoundNote.Updated, string(rewoundBytes))
	}
	if strings.Contains(string(rewoundBytes), "baseline:") || strings.Contains(string(rewoundBytes), "transitions:") {
		t.Fatalf("v3 inspect_only should not inject baseline or transitions:\n%s", string(rewoundBytes))
	}

	// When UTC date is behind local-timezone created ("2026-12-15"), updated clamps to created ("2026-12-15").
	clampedBytes, clampedNote, err := PatchRecordRewoundResolution(
		updatedBytes, "wf-v3", "pipelines/wf-v3.md", "inspect_only", nil,
		time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("PatchRecordRewoundResolution(v3 clamp) failed: %v", err)
	}
	if clampedNote.Updated != "2026-12-15" || !strings.Contains(string(clampedBytes), `updated: "2026-12-15"`) {
		t.Fatalf("expected clamped updated=\"2026-12-15\" (>= created), got %q\n%s", clampedNote.Updated, string(clampedBytes))
	}
}

func TestPatchRecordRewoundResolutionV3MinimalVsV2(t *testing.T) {
	v3Raw := []byte("---\n" +
		"title: Minimal v3\n" +
		"type: pipeline\n" +
		"kind: main\n" +
		"status: active\n" +
		"current_node: P1\n" +
		"created: 2026-12-15\n" +
		"updated: 2026-12-15\n" +
		"---\n\n" +
		"### [ACTIVE] P1: Step\n\n" +
		"- [ ] [TASK: wf/task_001] Work\n\n" +
		"### 人工备注\n\nKeep me.\n")

	cp := &CheckpointRow{
		Seq:      7,
		CodeSHA:  "abc1234",
		VaultSHA: "def5678",
	}

	// v3 restore_plane_a with a checkpoint must refresh updated only and must NOT inject baseline or transitions.
	v3Patched, v3Note, err := PatchRecordRewoundResolution(
		v3Raw, "wf-min", "pipelines/wf-min.md", "restore_plane_a", cp,
		time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("PatchRecordRewoundResolution(v3 restore_plane_a) failed: %v", err)
	}
	v3Str := string(v3Patched)
	if v3Note.Updated != "2026-12-17" || !strings.Contains(v3Str, `updated: "2026-12-17"`) {
		t.Fatalf("expected updated=2026-12-17, got %q\n%s", v3Note.Updated, v3Str)
	}
	if strings.Contains(v3Str, "baseline:") || strings.Contains(v3Str, "transitions:") {
		t.Fatalf("v3 restore_plane_a must not inject baseline or transitions:\n%s", v3Str)
	}
	if v3Note.Baseline != nil || len(v3Note.Transitions) != 0 {
		t.Fatalf("expected nil Baseline and empty Transitions on v3 note, got baseline=%+v transitions=%+v", v3Note.Baseline, v3Note.Transitions)
	}
	if v3Note.HumanNotesMarkdown != "Keep me." {
		t.Fatalf("human notes altered: %q", v3Note.HumanNotesMarkdown)
	}

	// v2 notes retain baseline and transitions updates.
	v2Raw := []byte("---\n" +
		"title: \"Legacy v2\"\n" +
		"created: \"2026-11-29\"\n" +
		"updated: \"2026-11-29T00:00:00Z\"\n" +
		"type: pipeline\n" +
		"tags: [\"pipelines/software\", \"status/active\"]\n" +
		"sources: []\n" +
		"confidence: high\n" +
		"schema_version: 1\n" +
		"slug: legacy-v2\n" +
		"status: active\n" +
		"preset_id: software\n" +
		"preset_source: global\n" +
		"current_phase_id: p1\n" +
		"freeze_state: none\n" +
		"phases: []\n" +
		"transitions: []\n" +
		"---\n\n# Legacy\n")

	v2Patched, v2Note, err := PatchRecordRewoundResolution(
		v2Raw, "legacy-v2", "pipelines/legacy-v2.md", "restore_plane_a", cp,
		time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("PatchRecordRewoundResolution(v2) failed: %v", err)
	}
	if v2Note.Baseline == nil || v2Note.Baseline.LastCheckpointSeq != 7 || v2Note.Baseline.LastCodeSHA != "abc1234" || v2Note.Baseline.LastVaultSHA != "def5678" {
		t.Fatalf("expected v2 baseline updated, got %+v\n%s", v2Note.Baseline, string(v2Patched))
	}
	if len(v2Note.Transitions) != 1 || v2Note.Transitions[0].Action != "resolve_code_rewound" || v2Note.Transitions[0].CheckpointSeq == nil || *v2Note.Transitions[0].CheckpointSeq != 7 {
		t.Fatalf("expected v2 transition recorded, got %+v", v2Note.Transitions)
	}
}

func TestWorkflowV3VerdictRegexSupportsHyphenAndBounds(t *testing.T) {
	raw := []byte("---\n" +
		"title: Verdict Regex Test\n" +
		"type: pipeline\n" +
		"kind: main\n" +
		"status: active\n" +
		"current_node: P1\n" +
		"created: 2026-12-16\n" +
		"updated: 2026-12-16\n" +
		"---\n\n" +
		"### [DONE] P1: Hyphenated Verdict\n\n" +
		"- [x] [MEETING: gate-review] 门禁终审 -> [[meetings/2026-12-16-gate-review]] (verdict: NO-GO)\n" +
		"- [x] [MILESTONE: m1] Gate (gate: meeting:gate-review)\n\n" +
		"### [ACTIVE] P2: Max Length 32\n\n" +
		"- [ ] [MEETING: spec-review] 评审 -> [[meetings/YYYY-MM-DD-spec-review]] (verdict: A_23456789-123456789_12345678901)\n" +
		"- [ ] [MILESTONE: m2] Gate (gate: meeting:spec-review)\n\n" +
		"### [PENDING] P3: Single Char and Invalid Tokens\n\n" +
		"- [ ] [MEETING: single] 单字符 -> [[meetings/YYYY-MM-DD-single]] (verdict: 0)\n" +
		"- [ ] [MEETING: bad-lead] 非法前导 -> [[meetings/YYYY-MM-DD-bad-lead]] (verdict: -NO-GO)\n" +
		"- [ ] [MEETING: too-long] 超长 -> [[meetings/YYYY-MM-DD-too-long]] (verdict: A_23456789-123456789_123456789012)\n" +
		"- [ ] [MEETING: lower] 小写 -> [[meetings/YYYY-MM-DD-lower]] (verdict: no-go)\n")

	note, err := ParsePipelineNote(raw, "verdict-re", "pipelines/verdict-re.md")
	if err != nil || note == nil {
		t.Fatalf("ParsePipelineNote failed: note=%v err=%v", note, err)
	}
	if len(note.Phases) != 3 {
		t.Fatalf("expected 3 phases, got %d", len(note.Phases))
	}

	p1 := note.Phases[0]
	if p1.Checklist[0].ExpectedVerdict != "NO-GO" {
		t.Fatalf("P1 ExpectedVerdict = %q, want NO-GO", p1.Checklist[0].ExpectedVerdict)
	}
	if p1.JoinGate == nil || p1.JoinGate.Verdict != "NO-GO" || !reflect.DeepEqual(p1.JoinGate.Meeting.AllowedVerdicts, []string{"NO-GO"}) {
		t.Fatalf("P1 JoinGate = %+v, want verdict NO-GO", p1.JoinGate)
	}

	p2 := note.Phases[1]
	want32 := "A_23456789-123456789_12345678901"
	if len(want32) != 32 {
		t.Fatalf("test bug: len(want32) = %d", len(want32))
	}
	if p2.Checklist[0].ExpectedVerdict != want32 {
		t.Fatalf("P2 ExpectedVerdict = %q, want %q", p2.Checklist[0].ExpectedVerdict, want32)
	}

	p3 := note.Phases[2]
	if p3.Checklist[0].ExpectedVerdict != "0" {
		t.Fatalf("P3 single-char ExpectedVerdict = %q, want 0", p3.Checklist[0].ExpectedVerdict)
	}
	for idx, name := range []string{"bad-lead", "too-long", "lower"} {
		if got := p3.Checklist[idx+1].ExpectedVerdict; got != "" {
			t.Fatalf("P3 %s ExpectedVerdict = %q, want empty", name, got)
		}
	}
}
