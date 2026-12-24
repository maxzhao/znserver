package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ZenNotes/znserver/internal/schedule"
)

// CheckpointsHeader is the exact 8-column header required in <vault_dir>/checkpoints.tsv.
const CheckpointsHeader = "seq\tts\tcode_sha\tvault_sha\tbranch\treason\tpipeline_ref\ttag"

// ErrRestorePlaneAUnavailable indicates restore_plane_a cannot run (e.g. non-mounted vault or missing checkpoints).
var ErrRestorePlaneAUnavailable = errors.New("restore_plane_a requires a mounted maxa-vault with checkpoints.tsv")

// CheckpointRow represents one row from <vault_dir>/checkpoints.tsv.
type CheckpointRow struct {
	Seq         int    `json:"seq"`
	TS          string `json:"ts"`
	CodeSHA     string `json:"code_sha"`
	VaultSHA    string `json:"vault_sha"`
	Branch      string `json:"branch"`
	Reason      string `json:"reason"`
	PipelineRef string `json:"pipeline_ref"`
	Tag         string `json:"tag"`
}

// TwoPlaneBaselineDTO represents the live two-plane drift assessment.
type TwoPlaneBaselineDTO struct {
	DriftState          string `json:"drift_state"` // aligned | ahead | historical_view | code_rewound
	CurrentCodeSHA      string `json:"current_code_sha,omitempty"`
	CurrentBranch       string `json:"current_branch,omitempty"`
	Detached            bool   `json:"detached,omitempty"`
	BaselineCodeSHA     string `json:"baseline_code_sha,omitempty"`
	BaselineVaultSHA    string `json:"baseline_vault_sha,omitempty"`
	BaselineSeq         int    `json:"baseline_seq,omitempty"`
	RewoundAcknowledged bool   `json:"rewound_acknowledged"`
}

type rewoundAckRecord struct {
	Branch         string `json:"branch"`
	CodeSHA        string `json:"code_sha"`
	AcknowledgedAt string `json:"acknowledged_at"`
}

// ReadCheckpoints reads and parses <vault_dir>/checkpoints.tsv.
// A missing checkpoints.tsv yields an empty slice and nil error.
func ReadCheckpoints(vaultDir string) ([]CheckpointRow, error) {
	path := filepath.Join(vaultDir, "checkpoints.tsv")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("checkpoints.tsv must be a regular non-symlink file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	rows := make([]CheckpointRow, 0, len(lines))
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if i == 0 && line == CheckpointsHeader {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) != 8 {
			continue
		}
		seq, err := strconv.Atoi(strings.TrimSpace(cols[0]))
		if err != nil || seq <= 0 {
			continue
		}
		rows = append(rows, CheckpointRow{
			Seq:         seq,
			TS:          strings.TrimSpace(cols[1]),
			CodeSHA:     strings.TrimSpace(cols[2]),
			VaultSHA:    strings.TrimSpace(cols[3]),
			Branch:      strings.TrimSpace(cols[4]),
			Reason:      strings.TrimSpace(cols[5]),
			PipelineRef: strings.TrimSpace(cols[6]),
			Tag:         strings.TrimSpace(cols[7]),
		})
	}
	return rows, nil
}

func readRewoundAck(lockDir string) *rewoundAckRecord {
	if strings.TrimSpace(lockDir) == "" {
		return nil
	}
	path := filepath.Join(lockDir, "rewound-ack.json")
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var rec rewoundAckRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil
	}
	return &rec
}

func writeRewoundAck(lockDir, branch, codeSHA string, nowUTC time.Time) error {
	if strings.TrimSpace(lockDir) == "" {
		return errors.New("lockDir is required")
	}
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return err
	}
	rec := rewoundAckRecord{
		Branch:         branch,
		CodeSHA:        codeSHA,
		AcknowledgedAt: nowUTC.UTC().Format(time.RFC3339),
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	target := filepath.Join(lockDir, "rewound-ack.json")
	return atomicWriteFile(target, raw, 0o600)
}

func clearRewoundAck(lockDir string) {
	if strings.TrimSpace(lockDir) == "" {
		return
	}
	_ = os.Remove(filepath.Join(lockDir, "rewound-ack.json"))
}

// EvaluateTwoPlaneDrift computes the 4-state read-time drift classification
// (aligned | ahead | historical_view | code_rewound) without writing disk or Git refs.
func EvaluateTwoPlaneDrift(root *DualRoot, rows []CheckpointRow) TwoPlaneBaselineDTO {
	dto := TwoPlaneBaselineDTO{
		DriftState: "aligned",
	}
	if len(rows) > 0 {
		last := rows[len(rows)-1]
		dto.BaselineCodeSHA = last.CodeSHA
		dto.BaselineVaultSHA = last.VaultSHA
		dto.BaselineSeq = last.Seq
	}
	headSHA, branch, detached, ok := PrimaryHeadState(root)
	if !ok {
		return dto
	}
	dto.CurrentCodeSHA = headSHA
	dto.CurrentBranch = branch
	dto.Detached = detached

	if len(rows) == 0 {
		dto.DriftState = "aligned"
		return dto
	}
	last := rows[len(rows)-1]
	if headSHA == last.CodeSHA {
		dto.DriftState = "aligned"
		return dto
	}
	if isGitAncestor(root.PrimaryRoot, last.CodeSHA, headSHA) {
		dto.DriftState = "ahead"
		return dto
	}
	if detached {
		dto.DriftState = "historical_view"
		return dto
	}

	dto.DriftState = "code_rewound"
	if root != nil && root.LockDir != "" {
		if ack := readRewoundAck(root.LockDir); ack != nil && ack.Branch == branch && ack.CodeSHA == headSHA {
			dto.RewoundAcknowledged = true
		}
	}
	return dto
}

// IsPlaneAPath classifies whether a vault-relative POSIX path belongs to Plane A
// (AGENTS.md, rules/**, and formal specs/** excluding specs/changes/** and specs/log.md).
func IsPlaneAPath(relPosix string) bool {
	p := strings.TrimPrefix(strings.ReplaceAll(relPosix, "\\", "/"), "./")
	if p == "AGENTS.md" {
		return true
	}
	if strings.HasPrefix(p, "rules/") {
		return true
	}
	if strings.HasPrefix(p, "specs/") {
		if p == "specs/log.md" || p == "specs/changes" || strings.HasPrefix(p, "specs/changes/") {
			return false
		}
		return true
	}
	return false
}

func runGitWrite(dir string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = SanitizedGitWriteEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := strings.TrimSuffix(stdout.String(), "\n")
	out = strings.TrimSuffix(out, "\r")
	if err != nil {
		return out, strings.TrimSpace(stderr.String()), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, strings.TrimSpace(stderr.String()), nil
}

func gitCommitArgsWithAuthorFallback(vaultDir, message string, extraArgs ...string) []string {
	args := make([]string, 0, len(extraArgs)+8)
	if name, _, _, err := runGitReadOnly(vaultDir, "config", "--get", "user.name"); err != nil || strings.TrimSpace(name) == "" {
		args = append(args, "-c", "user.name=Maxa Vault")
	}
	if email, _, _, err := runGitReadOnly(vaultDir, "config", "--get", "user.email"); err != nil || strings.TrimSpace(email) == "" {
		args = append(args, "-c", "user.email=maxa-vault@localhost")
	}
	args = append(args, "-c", "commit.gpgsign=false", "commit", "-m", message)
	args = append(args, extraArgs...)
	return args
}

func selectRestoreTargetRow(root *DualRoot, rows []CheckpointRow, currentCodeSHA string) CheckpointRow {
	// 1. Highest-seq row where T.code_sha == current_code_sha.
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].CodeSHA == currentCodeSHA {
			return rows[i]
		}
	}
	// 2. Highest-seq row where T.code_sha is an ancestor of current_code_sha.
	for i := len(rows) - 1; i >= 0; i-- {
		if isGitAncestor(root.PrimaryRoot, rows[i].CodeSHA, currentCodeSHA) {
			return rows[i]
		}
	}
	// 3. Fallback to earliest row seq = 1.
	return rows[0]
}

func listWorkingPlaneAFiles(vaultDir string) ([]string, error) {
	var files []string
	// AGENTS.md
	agentsPath := filepath.Join(vaultDir, "AGENTS.md")
	if info, err := os.Lstat(agentsPath); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		files = append(files, "AGENTS.md")
	}
	for _, rootSub := range []string{"rules", "specs"} {
		subAbs := filepath.Join(vaultDir, rootSub)
		info, err := os.Lstat(subAbs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(subAbs, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, rerr := filepath.Rel(vaultDir, p)
			if rerr != nil {
				return rerr
			}
			relPosix := filepath.ToSlash(rel)
			if d.IsDir() {
				if relPosix == "specs/changes" {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if IsPlaneAPath(relPosix) {
				files = append(files, relPosix)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func pruneEmptyPlaneADirs(vaultDir string) {
	for _, sub := range []string{"rules", "specs"} {
		base := filepath.Join(vaultDir, sub)
		if _, err := os.Lstat(base); err != nil {
			continue
		}
		var dirs []string
		_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(vaultDir, p)
			if rerr != nil {
				return nil
			}
			relPosix := filepath.ToSlash(rel)
			if relPosix == "specs/changes" {
				return filepath.SkipDir
			}
			if p != base {
				dirs = append(dirs, p)
			}
			return nil
		})
		// Remove deepest directories first.
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = os.Remove(dirs[i]) // only succeeds if empty
		}
	}
}

// ResolveCodeRewoundLocked executes code_rewound resolution while the caller holds
// vault.lifecycle.lock (and pipelines.<slug>.lock when invoked from pipeline PATCH).
func ResolveCodeRewoundLocked(root *DualRoot, mode, pipelineRef string, nowUTC time.Time) (*CheckpointRow, TwoPlaneBaselineDTO, error) {
	if root == nil {
		return nil, TwoPlaneBaselineDTO{}, errors.New("dual root is required")
	}
	rows, err := ReadCheckpoints(root.VaultDir)
	if err != nil {
		return nil, TwoPlaneBaselineDTO{}, err
	}
	headSHA, branch, _, ok := PrimaryHeadState(root)
	if !ok {
		return nil, EvaluateTwoPlaneDrift(root, rows), fmt.Errorf("%w: primary git HEAD unavailable", ErrRestorePlaneAUnavailable)
	}

	switch mode {
	case "inspect_only":
		lockDir := root.LockDir
		if lockDir == "" && root.DataDir != "" {
			if ld, lerr := schedule.VaultLockDir(root.DataDir, root.VaultDir, true); lerr == nil {
				lockDir = ld
				root.LockDir = ld
			}
		}
		if err := writeRewoundAck(lockDir, branch, headSHA, nowUTC); err != nil {
			return nil, TwoPlaneBaselineDTO{}, err
		}
		return nil, EvaluateTwoPlaneDrift(root, rows), nil

	case "restore_plane_a":
		if root.VaultMode != "mounted" {
			return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("%w (vault_mode=%s)", ErrRestorePlaneAUnavailable, root.VaultMode)
		}
		if len(rows) == 0 {
			return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("%w: checkpoints.tsv has no rows", ErrRestorePlaneAUnavailable)
		}

		target := selectRestoreTargetRow(root, rows, headSHA)
		if _, _, _, verr := runGitReadOnly(root.VaultDir, "cat-file", "-e", target.VaultSHA+"^{commit}"); verr != nil {
			return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("%w: target vault commit %s not found", ErrRestorePlaneAUnavailable, target.VaultSHA)
		}

		// Enumerate target Plane A files from target.VaultSHA.
		rawTree, _, _, lerr := runGitReadOnlyBytes(root.VaultDir, "ls-tree", "-r", "-z", "--name-only", target.VaultSHA, "--", "AGENTS.md", "rules", "specs")
		if lerr != nil {
			return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("list Plane A tree in %s: %w", target.VaultSHA, lerr)
		}
		targetPlaneA := map[string]bool{}
		for _, entry := range bytes.Split(rawTree, []byte{0}) {
			if len(entry) == 0 {
				continue
			}
			relPosix := string(entry)
			if IsPlaneAPath(relPosix) {
				targetPlaneA[relPosix] = true
			}
		}

		// Remove current working Plane A files absent from target.VaultSHA (never touching specs/changes/ or specs/log.md).
		existingPlaneA, err := listWorkingPlaneAFiles(root.VaultDir)
		if err != nil {
			return nil, TwoPlaneBaselineDTO{}, err
		}
		touchedPaths := map[string]bool{}
		for _, relPosix := range existingPlaneA {
			if !targetPlaneA[relPosix] {
				if rerr := os.Remove(filepath.Join(root.VaultDir, filepath.FromSlash(relPosix))); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					return nil, TwoPlaneBaselineDTO{}, rerr
				}
				touchedPaths[relPosix] = true
			}
		}
		pruneEmptyPlaneADirs(root.VaultDir)

		// Materialize every Plane A file from target.VaultSHA into working <vault_dir>.
		for relPosix := range targetPlaneA {
			blob, stderr, _, serr := runGitReadOnlyBytes(root.VaultDir, "show", target.VaultSHA+":"+relPosix)
			if serr != nil {
				return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("extract %s from %s: %w (%s)", relPosix, target.VaultSHA, serr, stderr)
			}
			dest := filepath.Join(root.VaultDir, filepath.FromSlash(relPosix))
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return nil, TwoPlaneBaselineDTO{}, err
			}
			if err := atomicWriteFile(dest, blob, 0o644); err != nil {
				return nil, TwoPlaneBaselineDTO{}, err
			}
			touchedPaths[relPosix] = true
		}

		// Step 1 of self-reference-free two-step commit: stage ONLY Plane A paths and commit forward on maxa-vault.
		var changedPlaneA []string
		if len(touchedPaths) > 0 {
			addArgs := make([]string, 0, len(touchedPaths)+3)
			addArgs = append(addArgs, "add", "-A", "--")
			for relPosix := range touchedPaths {
				addArgs = append(addArgs, relPosix)
			}
			if _, _, err := runGitWrite(root.VaultDir, addArgs...); err != nil {
				return nil, TwoPlaneBaselineDTO{}, err
			}
			diffArgs := make([]string, 0, len(touchedPaths)+4)
			diffArgs = append(diffArgs, "diff", "--cached", "--name-only", "-z", "--")
			for relPosix := range touchedPaths {
				diffArgs = append(diffArgs, relPosix)
			}
			rawChanged, _, _, _ := runGitReadOnlyBytes(root.VaultDir, diffArgs...)
			for _, item := range bytes.Split(rawChanged, []byte{0}) {
				if len(item) > 0 {
					changedPlaneA = append(changedPlaneA, string(item))
				}
			}
		}

		shortCode := headSHA
		if len(shortCode) > 12 {
			shortCode = shortCode[:12]
		}
		commitMsg1 := fmt.Sprintf("chore(vault): forward restore Plane A to %s (from seq #%d)", shortCode, target.Seq)
		var newVaultSHA string
		if len(changedPlaneA) > 0 {
			extra := make([]string, 0, len(changedPlaneA)+2)
			extra = append(extra, "--only", "--")
			extra = append(extra, changedPlaneA...)
			if _, _, err := runGitWrite(root.VaultDir, gitCommitArgsWithAuthorFallback(root.VaultDir, commitMsg1, extra...)...); err != nil {
				return nil, TwoPlaneBaselineDTO{}, err
			}
			sha, _, _, herr := runGitReadOnly(root.VaultDir, "rev-parse", "--verify", "HEAD")
			if herr != nil || strings.TrimSpace(sha) == "" {
				return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("resolve new maxa-vault HEAD: %w", herr)
			}
			newVaultSHA = strings.TrimSpace(sha)
		} else {
			// Plane A tree already matches target.VaultSHA; create a forward no-op commit without sweeping unrelated staged files.
			curHead, _, _, herr := runGitReadOnly(root.VaultDir, "rev-parse", "--verify", "HEAD")
			if herr != nil || strings.TrimSpace(curHead) == "" {
				return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("resolve current maxa-vault HEAD: %w", herr)
			}
			curTree, _, _, terr := runGitReadOnly(root.VaultDir, "rev-parse", "--verify", "HEAD^{tree}")
			if terr != nil || strings.TrimSpace(curTree) == "" {
				return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("resolve current maxa-vault tree: %w", terr)
			}
			commitTreeArgs := []string{}
			if name, _, _, err := runGitReadOnly(root.VaultDir, "config", "--get", "user.name"); err != nil || strings.TrimSpace(name) == "" {
				commitTreeArgs = append(commitTreeArgs, "-c", "user.name=Maxa Vault")
			}
			if email, _, _, err := runGitReadOnly(root.VaultDir, "config", "--get", "user.email"); err != nil || strings.TrimSpace(email) == "" {
				commitTreeArgs = append(commitTreeArgs, "-c", "user.email=maxa-vault@localhost")
			}
			commitTreeArgs = append(commitTreeArgs, "-c", "commit.gpgsign=false", "commit-tree", strings.TrimSpace(curTree), "-p", strings.TrimSpace(curHead), "-m", commitMsg1)
			created, _, cerr := runGitWrite(root.VaultDir, commitTreeArgs...)
			if cerr != nil {
				return nil, TwoPlaneBaselineDTO{}, cerr
			}
			newVaultSHA = strings.TrimSpace(created)
			if _, _, uerr := runGitWrite(root.VaultDir, "update-ref", VaultBranchRef, newVaultSHA, strings.TrimSpace(curHead)); uerr != nil {
				return nil, TwoPlaneBaselineDTO{}, uerr
			}
		}

		// Step 2: append checkpoints.tsv row referencing (currentCodeSHA, newVaultSHA) and commit ONLY checkpoints.tsv.
		nextSeq := rows[len(rows)-1].Seq + 1
		if strings.TrimSpace(pipelineRef) == "" {
			pipelineRef = "-"
		}
		newRow := CheckpointRow{
			Seq:         nextSeq,
			TS:          nowUTC.UTC().Format(time.RFC3339),
			CodeSHA:     headSHA,
			VaultSHA:    newVaultSHA,
			Branch:      branch,
			Reason:      "plane_a_restore",
			PipelineRef: pipelineRef,
			Tag:         "-",
		}
		if err := appendCheckpointRow(root.VaultDir, newRow); err != nil {
			return nil, TwoPlaneBaselineDTO{}, err
		}
		if _, _, err := runGitWrite(root.VaultDir, "add", "--", "checkpoints.tsv"); err != nil {
			return nil, TwoPlaneBaselineDTO{}, err
		}
		commitMsg2 := fmt.Sprintf("chore(vault): record checkpoint #%d (plane_a_restore)", nextSeq)
		if _, _, err := runGitWrite(root.VaultDir, gitCommitArgsWithAuthorFallback(root.VaultDir, commitMsg2, "--", "checkpoints.tsv")...); err != nil {
			return nil, TwoPlaneBaselineDTO{}, err
		}

		clearRewoundAck(root.LockDir)
		updatedRows := append(rows, newRow)
		return &newRow, EvaluateTwoPlaneDrift(root, updatedRows), nil

	default:
		return nil, TwoPlaneBaselineDTO{}, fmt.Errorf("invalid resolve_code_rewound mode %q (expected inspect_only|restore_plane_a)", mode)
	}
}

func appendCheckpointRow(vaultDir string, row CheckpointRow) error {
	path := filepath.Join(vaultDir, "checkpoints.tsv")
	var buf bytes.Buffer
	if raw, err := os.ReadFile(path); err == nil {
		buf.Write(raw)
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			buf.WriteByte('\n')
		}
	} else if errors.Is(err, os.ErrNotExist) {
		buf.WriteString(CheckpointsHeader)
		buf.WriteByte('\n')
	} else {
		return err
	}
	fmt.Fprintf(&buf, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
		row.Seq, row.TS, row.CodeSHA, row.VaultSHA, row.Branch, row.Reason, row.PipelineRef, row.Tag)
	return atomicWriteFile(path, buf.Bytes(), 0o644)
}

func atomicWriteFile(target string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o600
	}
	temp := fmt.Sprintf("%s.%d.%d.tmp", target, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	cleanup := func() { _ = os.Remove(temp) }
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
	_ = os.Chmod(temp, perm)
	if err := os.Rename(temp, target); err != nil {
		cleanup()
		return err
	}
	return nil
}
