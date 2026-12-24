package pipeline

import (
	"strconv"
	"strings"
)

// GitBranchProbe is the read-only 4-state Git branch projection for a code slice.
// It never exposes raw host filesystem paths.
type GitBranchProbe struct {
	State              string `json:"state"` // unborn | active | merged | diverged_or_stale
	Branch             string `json:"branch"`
	HeadSHA            string `json:"head_sha,omitempty"`
	AheadCount         int    `json:"ahead_count"`
	BehindCount        int    `json:"behind_count"`
	MatchesVerifiedSHA bool   `json:"matches_verified_sha"`
	HasActiveWorktree  bool   `json:"has_active_worktree"`
}

// PrimaryHeadState returns the current HEAD SHA, short branch name, and detached state of primaryRoot.
func PrimaryHeadState(root *DualRoot) (headSHA string, branch string, detached bool, ok bool) {
	if root == nil || !root.IsGit || root.PrimaryRoot == "" {
		return "", "", false, false
	}
	sha, _, _, err := runGitReadOnly(root.PrimaryRoot, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil || strings.TrimSpace(sha) == "" {
		return "", "", false, false
	}
	headSHA = strings.TrimSpace(sha)
	sym, _, _, serr := runGitReadOnly(root.PrimaryRoot, "symbolic-ref", "--quiet", "--short", "HEAD")
	if serr != nil || strings.TrimSpace(sym) == "" {
		return headSHA, "DETACHED", true, true
	}
	return headSHA, strings.TrimSpace(sym), false, true
}

func isGitAncestor(repoDir, ancestor, descendant string) bool {
	if strings.TrimSpace(ancestor) == "" || strings.TrimSpace(descendant) == "" {
		return false
	}
	_, _, exitCode, err := runGitReadOnly(repoDir, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil && exitCode == 0
}

func hasCommonAncestor(repoDir, a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	out, _, exitCode, err := runGitReadOnly(repoDir, "merge-base", a, b)
	return err == nil && exitCode == 0 && strings.TrimSpace(out) != ""
}

func aheadBehindCounts(repoDir, primaryHead, branchHead string) (ahead int, behind int) {
	out, _, exitCode, err := runGitReadOnly(repoDir, "rev-list", "--left-right", "--count", primaryHead+"..."+branchHead)
	if err != nil || exitCode != 0 {
		return 0, 0
	}
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, 0
	}
	behind, _ = strconv.Atoi(fields[0])
	ahead, _ = strconv.Atoi(fields[1])
	return ahead, behind
}

// ProbeCodeBranch executes the read-only 4-state Git branch probe against primary_root
// using GIT_OPTIONAL_LOCKS=0 and sanitized GIT_* env.
func ProbeCodeBranch(root *DualRoot, primaryHeadSHA, branch, baseSHA, verifiedSHA, mergedSHA string) GitBranchProbe {
	branch = strings.TrimSpace(branch)
	baseSHA = strings.TrimSpace(baseSHA)
	verifiedSHA = strings.TrimSpace(verifiedSHA)
	mergedSHA = strings.TrimSpace(mergedSHA)

	probe := GitBranchProbe{
		State:  "unborn",
		Branch: branch,
	}
	if root == nil || !root.IsGit || root.PrimaryRoot == "" || branch == "" {
		return probe
	}

	if primaryHeadSHA == "" {
		head, _, _, ok := PrimaryHeadState(root)
		if !ok {
			return probe
		}
		primaryHeadSHA = head
	}

	ref := "refs/heads/" + branch
	branchHead, _, exitCode, err := runGitReadOnly(root.PrimaryRoot, "rev-parse", "--verify", "--quiet", ref)
	if err != nil || exitCode != 0 || strings.TrimSpace(branchHead) == "" {
		// Branch ref does not exist locally; if merged_sha was recorded and is an ancestor of HEAD, report merged.
		if mergedSHA != "" && isGitAncestor(root.PrimaryRoot, mergedSHA, primaryHeadSHA) {
			probe.State = "merged"
			probe.HeadSHA = mergedSHA
			probe.MatchesVerifiedSHA = verifiedSHA != "" && mergedSHA == verifiedSHA
		}
		return probe
	}

	branchHead = strings.TrimSpace(branchHead)
	ahead, behind := aheadBehindCounts(root.PrimaryRoot, primaryHeadSHA, branchHead)
	probe.HeadSHA = branchHead
	probe.AheadCount = ahead
	probe.BehindCount = behind
	probe.MatchesVerifiedSHA = verifiedSHA != "" && branchHead == verifiedSHA
	if root.ActiveCodeBranches != nil {
		probe.HasActiveWorktree = root.ActiveCodeBranches[branch]
	}

	// 1. merged: branch head_sha or recorded slice.merged_sha is an ancestor of primary_root HEAD.
	if isGitAncestor(root.PrimaryRoot, branchHead, primaryHeadSHA) ||
		(mergedSHA != "" && isGitAncestor(root.PrimaryRoot, mergedSHA, primaryHeadSHA)) {
		probe.State = "merged"
		return probe
	}

	// 2. diverged_or_stale: force-rewritten away from base_sha / verified_sha,
	// or diverged non-fast-forward where base_sha is no longer on primary_root / unrelated histories.
	if baseSHA != "" && !isGitAncestor(root.PrimaryRoot, baseSHA, branchHead) {
		probe.State = "diverged_or_stale"
		return probe
	}
	if verifiedSHA != "" && branchHead != verifiedSHA && !isGitAncestor(root.PrimaryRoot, verifiedSHA, branchHead) {
		probe.State = "diverged_or_stale"
		return probe
	}
	if baseSHA != "" && !isGitAncestor(root.PrimaryRoot, baseSHA, primaryHeadSHA) {
		probe.State = "diverged_or_stale"
		return probe
	}
	if !hasCommonAncestor(root.PrimaryRoot, primaryHeadSHA, branchHead) {
		probe.State = "diverged_or_stale"
		return probe
	}

	// 3. active: branch exists, not an ancestor of primary_root HEAD, and valid ancestry from base_sha.
	probe.State = "active"
	return probe
}
