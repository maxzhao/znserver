package httpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ZenNotes/znserver/internal/pipeline"
	"github.com/ZenNotes/znserver/internal/schedule"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/go-chi/chi/v5"
)

// PipelineTaskSummaryDTO aggregates TaskAdmin task status for a pipeline or slice.
type PipelineTaskSummaryDTO struct {
	Tag                   string `json:"tag"`
	Total                 int    `json:"total"`
	Done                  int    `json:"done"`
	InProgress            int    `json:"in_progress"`
	BlockedByMeetingCount int    `json:"blocked_by_meeting_count"`
}

// PipelineMeetingSummaryDTO projects a bound phase/slice meeting note.
type PipelineMeetingSummaryDTO struct {
	MeetingID   string `json:"meeting_id"`
	Path        string `json:"path"`
	Title       string `json:"title,omitempty"`
	MeetingType string `json:"meeting_type,omitempty"`
	Status      string `json:"status"`
	Verdict     string `json:"verdict,omitempty"`
	StartAt     string `json:"start_at"`
	EndAt       string `json:"end_at"`
}

// PipelineBranchStateCounts summarizes 4-state Git branch probe counts for a pipeline.
type PipelineBranchStateCounts struct {
	Unborn          int `json:"unborn"`
	Active          int `json:"active"`
	Merged          int `json:"merged"`
	DivergedOrStale int `json:"diverged_or_stale"`
}

// PipelineSummaryDTO is one item in GET .../api/maxa/pipelines.
type PipelineSummaryDTO struct {
	Slug               string                     `json:"slug"`
	Path               string                     `json:"path"`
	Version            string                     `json:"version"`
	Title              string                     `json:"title"`
	Kind               string                     `json:"kind,omitempty"`
	Parent             string                     `json:"parent,omitempty"`
	Status             string                     `json:"status"`
	PresetID           string                     `json:"preset_id"`
	PresetSource       string                     `json:"preset_source"`
	CurrentPhaseID     string                     `json:"current_phase_id"`
	CurrentNode        string                     `json:"current_node,omitempty"`
	DriverSaveID       string                     `json:"driver_save_id,omitempty"`
	FreezeState        string                     `json:"freeze_state"`
	Created            string                     `json:"created"`
	Updated            string                     `json:"updated"`
	Appetite           *pipeline.AppetiteInfo     `json:"appetite,omitempty"`
	ExternalWait       *pipeline.ExternalWaitInfo `json:"external_wait,omitempty"`
	PhaseCount         int                        `json:"phase_count"`
	SliceCount         int                        `json:"slice_count"`
	SlicesDoneCount    int                        `json:"slices_done_count"`
	ReworkTotal        int                        `json:"rework_total"`
	MaxRework          int                        `json:"max_rework"`
	TaskSummary        PipelineTaskSummaryDTO     `json:"task_summary"`
	BranchStates       PipelineBranchStateCounts  `json:"branch_states"`
	CurrentGateMeeting *PipelineMeetingSummaryDTO `json:"current_gate_meeting,omitempty"`
}

// PipelineListResponse is returned by GET .../api/maxa/pipelines.
type PipelineListResponse struct {
	VaultMode        string                  `json:"vault_mode"`
	DriftState       string                  `json:"drift_state"`
	TwoPlane         pipeline.TwoPlaneBaselineDTO `json:"two_plane"`
	LatestCheckpoint *pipeline.CheckpointRow `json:"latest_checkpoint,omitempty"`
	Items            []PipelineSummaryDTO    `json:"items"`
}

// PipelineSliceDetailDTO is a heterogeneous slice enriched with live read-only projections.
type PipelineSliceDetailDTO struct {
	pipeline.PipelineSlice
	TaskSummary    *PipelineTaskSummaryDTO    `json:"task_summary,omitempty"`
	SpecSummary    *pipeline.SpecSummaryDTO   `json:"spec_summary,omitempty"`
	MeetingSummary *PipelineMeetingSummaryDTO `json:"meeting_summary,omitempty"`
	GitProbe       *pipeline.GitBranchProbe   `json:"git_probe,omitempty"`
}

// PipelinePhaseDetailDTO is a phase enriched with its JoinGate meeting and projected slices.
type PipelinePhaseDetailDTO struct {
	ID                string                           `json:"id"`
	Title             string                           `json:"title"`
	Topology          string                           `json:"topology"`
	Status            string                           `json:"status"`
	Appetite          *pipeline.AppetiteInfo           `json:"appetite,omitempty"`
	AppetiteDays      *int                             `json:"appetite_days,omitempty"`
	FreezeLock        string                           `json:"freeze_lock,omitempty"`
	ExplorationExempt bool                             `json:"exploration_exempt,omitempty"`
	StartedAt         string                           `json:"started_at,omitempty"`
	CompletedAt       string                           `json:"completed_at,omitempty"`
	DueAt             string                           `json:"due_at,omitempty"`
	IterativeLoop     *pipeline.IterativeLoopInfo      `json:"iterative_loop,omitempty"`
	JoinGate          *pipeline.JoinGateInfo           `json:"join_gate,omitempty"`
	MeetingSummary    *PipelineMeetingSummaryDTO       `json:"meeting_summary,omitempty"`
	Slices            []PipelineSliceDetailDTO         `json:"slices"`
	Checklist         []pipeline.WorkflowChecklistItem `json:"checklist,omitempty"`
}

// PipelineDetailDTO is returned by GET .../api/maxa/pipelines/{slug} and PATCH .../api/maxa/pipelines/{slug}.
type PipelineDetailDTO struct {
	Slug                 string                        `json:"slug"`
	Path                 string                        `json:"path"`
	Version              string                        `json:"version"`
	VaultMode            string                        `json:"vault_mode"`
	Title                string                        `json:"title"`
	Kind                 string                        `json:"kind,omitempty"`
	Parent               string                        `json:"parent,omitempty"`
	Created              string                        `json:"created"`
	Updated              string                        `json:"updated"`
	Tags                 []string                      `json:"tags"`
	Sources              []string                      `json:"sources"`
	Confidence           string                        `json:"confidence"`
	SchemaVersion        int                           `json:"schema_version"`
	Status               string                        `json:"status"`
	PresetID             string                        `json:"preset_id"`
	PresetSource         string                        `json:"preset_source"`
	PresetRevisionSHA256 string                        `json:"preset_revision_sha256"`
	CurrentPhaseID       string                        `json:"current_phase_id"`
	CurrentNode          string                        `json:"current_node,omitempty"`
	FreezeState          string                        `json:"freeze_state"`
	LastChatSaveID       string                        `json:"last_chat_save_id,omitempty"`
	DriverSaveID         string                        `json:"driver_save_id,omitempty"`
	Appetite             *pipeline.AppetiteInfo        `json:"appetite,omitempty"`
	ExternalWait         *pipeline.ExternalWaitInfo    `json:"external_wait,omitempty"`
	Baseline             *pipeline.BaselineInfo        `json:"baseline,omitempty"`
	TwoPlane             pipeline.TwoPlaneBaselineDTO  `json:"two_plane"`
	LatestCheckpoint     *pipeline.CheckpointRow       `json:"latest_checkpoint,omitempty"`
	Phases               []PipelinePhaseDetailDTO      `json:"phases"`
	Transitions          []pipeline.PipelineTransition `json:"transitions"`
	HumanNotesMarkdown   string                        `json:"human_notes_markdown"`
	RenderedCardMarkdown string                        `json:"rendered_card_markdown"`
}

type lightweightTaskRecord struct {
	Tag              string
	ID               int
	Status           string
	OwnerRole        string
	StartDate        string
	DueDate          string
	BlockedByMeeting string
	PipelineRef      string
}

type vaultProjectionIndex struct {
	tasksByTag       map[string][]lightweightTaskRecord
	tasksByKey       map[string]lightweightTaskRecord
	tasksByPipeRef   map[string][]lightweightTaskRecord
	tasksByPipeline  map[string][]lightweightTaskRecord
	meetingsByID     map[string]PipelineMeetingSummaryDTO
	meetingsByRef    map[string][]PipelineMeetingSummaryDTO
	workflows        []*pipeline.PipelineNote
	workflowsBySlug  map[string]*pipeline.PipelineNote
	primaryHeadSHA   string
	dualRoot         *pipeline.DualRoot
	twoPlane         pipeline.TwoPlaneBaselineDTO
	latestCheckpoint *pipeline.CheckpointRow
}

func pipelineSlugFromRef(ref string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, '#'); idx > 0 {
		return s[:idx]
	}
	if idx := strings.IndexByte(s, '/'); idx > 0 {
		return s[:idx]
	}
	return s
}

func scanVisiblePipelines(v *vault.Vault) ([]*pipeline.PipelineNote, map[string]*pipeline.PipelineNote) {
	bySlug := map[string]*pipeline.PipelineNote{}
	list := []*pipeline.PipelineNote{}
	pipelinesDir, err := vault.SafeJoin(v.Root(), "pipelines")
	if err != nil || !isRealDirNoSymlink(pipelinesDir) {
		return list, bySlug
	}
	entries, err := os.ReadDir(pipelinesDir)
	if err != nil {
		return list, bySlug
	}
	ignored := map[string]bool{"index.md": true, "log.md": true, "README.md": true}
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || de.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(name, ".md") || ignored[name] {
			continue
		}
		slug := strings.TrimSuffix(name, ".md")
		if pipeline.ValidateSlug(slug) != nil {
			continue
		}
		rel := "pipelines/" + name
		if v.IsExcluded(rel) {
			continue
		}
		abs, jerr := vault.SafeJoin(v.Root(), rel)
		if jerr != nil || !isRegularFileNoSymlink(abs) {
			continue
		}
		raw, ferr := os.ReadFile(abs)
		if ferr != nil {
			continue
		}
		note, perr := pipeline.ParsePipelineNote(raw, slug, rel)
		if perr != nil || note == nil {
			continue
		}
		list = append(list, note)
		bySlug[note.Slug] = note
	}
	return list, bySlug
}

func buildVaultProjectionIndex(v *vault.Vault, dataDir string) (*vaultProjectionIndex, error) {
	dualRoot, err := pipeline.ResolveDualRoot(v.Root(), dataDir)
	if err != nil {
		return nil, err
	}
	checkpoints, err := pipeline.ReadCheckpoints(v.Root())
	if err != nil {
		checkpoints = nil
	}
	twoPlane := pipeline.EvaluateTwoPlaneDrift(dualRoot, checkpoints)
	var latest *pipeline.CheckpointRow
	if len(checkpoints) > 0 {
		cp := checkpoints[len(checkpoints)-1]
		latest = &cp
	}
	headSHA, _, _, _ := pipeline.PrimaryHeadState(dualRoot)

	wfList, wfBySlug := scanVisiblePipelines(v)
	idx := &vaultProjectionIndex{
		tasksByTag:       map[string][]lightweightTaskRecord{},
		tasksByKey:       map[string]lightweightTaskRecord{},
		tasksByPipeRef:   map[string][]lightweightTaskRecord{},
		tasksByPipeline:  map[string][]lightweightTaskRecord{},
		meetingsByID:     map[string]PipelineMeetingSummaryDTO{},
		meetingsByRef:    map[string][]PipelineMeetingSummaryDTO{},
		workflows:        wfList,
		workflowsBySlug:  wfBySlug,
		primaryHeadSHA:   headSHA,
		dualRoot:         dualRoot,
		twoPlane:         twoPlane,
		latestCheckpoint: latest,
	}

	// Scan TaskAdmin metadata across all visible tags (read-only).
	for _, tag := range scanTaskTags(v) {
		tagDir, err := vault.SafeJoin(v.Root(), filepath.Join("tasks", tag))
		if err != nil || !isRealDirNoSymlink(tagDir) {
			continue
		}
		entries, err := os.ReadDir(tagDir)
		if err != nil {
			continue
		}
		for _, de := range entries {
			if !de.IsDir() || de.Type()&os.ModeSymlink != 0 {
				continue
			}
			m := taskDirNameRe.FindStringSubmatch(de.Name())
			if m == nil {
				continue
			}
			taskID, err := strconv.Atoi(m[1])
			if err != nil || taskID <= 0 || de.Name() != fmt.Sprintf("task_%03d", taskID) {
				continue
			}
			metaRel := fmt.Sprintf("tasks/%s/%s/_meta.yaml", tag, de.Name())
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
			status := doc.StringField("status")
			if status == "" {
				status = "pending"
			}
			rec := lightweightTaskRecord{
				Tag:              tag,
				ID:               taskID,
				Status:           status,
				OwnerRole:        strings.TrimSpace(doc.StringField("owner_role")),
				StartDate:        strings.TrimSpace(doc.StringField("start_date")),
				DueDate:          strings.TrimSpace(doc.StringField("due_date")),
				BlockedByMeeting: strings.TrimSpace(doc.StringField("blocked_by_meeting")),
				PipelineRef:      strings.TrimSpace(doc.StringField("pipeline_ref")),
			}
			idx.tasksByTag[tag] = append(idx.tasksByTag[tag], rec)
			idx.tasksByKey[fmt.Sprintf("%s/%s", tag, de.Name())] = rec
			if rec.PipelineRef != "" {
				idx.tasksByPipeRef[rec.PipelineRef] = append(idx.tasksByPipeRef[rec.PipelineRef], rec)
				if pSlug := pipelineSlugFromRef(rec.PipelineRef); pSlug != "" {
					idx.tasksByPipeline[pSlug] = append(idx.tasksByPipeline[pSlug], rec)
				}
			}
		}
	}

	// Scan meetings/*.md once (read-only).
	for _, m := range scanScheduleMeetings(v, "", "", time.UTC) {
		summary := PipelineMeetingSummaryDTO{
			MeetingID:   m.MeetingID,
			Path:        m.Path,
			Title:       m.DisplayTitle,
			MeetingType: m.MeetingType,
			Status:      m.Status,
			Verdict:     m.Verdict,
			StartAt:     m.StartAt,
			EndAt:       m.EndAt,
		}
		idx.meetingsByID[m.MeetingID] = summary
		if m.PipelineRef != "" {
			idx.meetingsByRef[m.PipelineRef] = append(idx.meetingsByRef[m.PipelineRef], summary)
		}
	}

	return idx, nil
}

func (idx *vaultProjectionIndex) taskSummaryForSlice(slug, phaseID string, sl pipeline.PipelineSlice) *PipelineTaskSummaryDTO {
	if taskRef := strings.TrimSpace(sl.TaskRef); taskRef != "" {
		rec, ok := idx.tasksByKey[taskRef]
		if !ok {
			if strings.TrimSpace(sl.TaskTag) == "" {
				return nil
			}
			return &PipelineTaskSummaryDTO{Tag: strings.TrimSpace(sl.TaskTag)}
		}
		sum := &PipelineTaskSummaryDTO{Tag: rec.Tag}
		accumulateTaskSummary(sum, rec)
		return sum
	}

	sliceRef := slug + "/" + phaseID + "/" + sl.ID
	tag := strings.TrimSpace(sl.TaskTag)
	seen := map[string]bool{}
	var matched []lightweightTaskRecord

	if tag != "" {
		for _, rec := range idx.tasksByTag[tag] {
			// Include tasks in slice's tag that have no conflicting pipeline_ref.
			if rec.PipelineRef != "" && rec.PipelineRef != sliceRef {
				continue
			}
			key := fmt.Sprintf("%s#%d", rec.Tag, rec.ID)
			if !seen[key] {
				seen[key] = true
				matched = append(matched, rec)
			}
		}
	}
	for _, rec := range idx.tasksByPipeRef[sliceRef] {
		key := fmt.Sprintf("%s#%d", rec.Tag, rec.ID)
		if !seen[key] {
			seen[key] = true
			matched = append(matched, rec)
		}
	}

	if tag == "" && len(matched) == 0 {
		return nil
	}
	resolvedTag := tag
	if resolvedTag == "" && len(matched) > 0 {
		firstTag := matched[0].Tag
		allSame := true
		for _, rec := range matched[1:] {
			if rec.Tag != firstTag {
				allSame = false
				break
			}
		}
		if allSame {
			resolvedTag = firstTag
		}
	}

	summary := &PipelineTaskSummaryDTO{Tag: resolvedTag}
	for _, rec := range matched {
		accumulateTaskSummary(summary, rec)
	}
	return summary
}

func (idx *vaultProjectionIndex) meetingForPhase(slug string, phase pipeline.PipelinePhase) *PipelineMeetingSummaryDTO {
	if phase.JoinGate != nil {
		if mid := phase.JoinGate.EffectiveMeetingID(); mid != "" {
			if m, ok := idx.meetingsByID[mid]; ok {
				cp := m
				return &cp
			}
		}
	}
	// Support both Workflow v3 `<slug>#<NodeID>` and legacy `<slug>/<phase_id>`.
	var candidates []PipelineMeetingSummaryDTO
	if c := idx.meetingsByRef[slug+"#"+phase.ID]; len(c) > 0 {
		candidates = append(candidates, c...)
	}
	if c := idx.meetingsByRef[slug+"/"+phase.ID]; len(c) > 0 {
		candidates = append(candidates, c...)
	}
	if len(candidates) == 0 {
		return nil
	}
	expectedType := ""
	if phase.JoinGate != nil && phase.JoinGate.Meeting != nil {
		expectedType = strings.TrimSpace(phase.JoinGate.Meeting.MeetingType)
	}
	if expectedType != "" {
		for i := len(candidates) - 1; i >= 0; i-- {
			if candidates[i].MeetingType == expectedType {
				cp := candidates[i]
				return &cp
			}
		}
	}
	cp := candidates[len(candidates)-1]
	return &cp
}

func (idx *vaultProjectionIndex) meetingForSlice(slug, phaseID string, slice pipeline.PipelineSlice) *PipelineMeetingSummaryDTO {
	for _, mid := range []string{strings.TrimSpace(slice.DailiesMeetingID), strings.TrimSpace(slice.GateMeetingID)} {
		if mid != "" {
			if m, ok := idx.meetingsByID[mid]; ok {
				cp := m
				return &cp
			}
		}
	}
	sliceRef := slug + "/" + phaseID + "/" + slice.ID
	if candidates := idx.meetingsByRef[sliceRef]; len(candidates) > 0 {
		cp := candidates[len(candidates)-1]
		return &cp
	}
	return nil
}

func (idx *vaultProjectionIndex) enrichedSliceStatus(sl pipeline.PipelineSlice) string {
	if ref := strings.TrimSpace(sl.TaskRef); ref != "" {
		if rec, ok := idx.tasksByKey[ref]; ok && rec.Status != "" {
			return rec.Status
		}
	}
	if sub := strings.TrimSpace(sl.SubSlug); sub != "" {
		if subWf, ok := idx.workflowsBySlug[sub]; ok && subWf.Status != "" {
			return subWf.Status
		}
	}
	return sl.Status
}

func isSliceDoneStatus(status string) bool {
	switch status {
	case "accepted", "completed", "merged", "done", "cancelled":
		return true
	default:
		return false
	}
}

func buildPipelineDetailDTO(v *vault.Vault, note *pipeline.PipelineNote, idx *vaultProjectionIndex) PipelineDetailDTO {
	phases := make([]PipelinePhaseDetailDTO, 0, len(note.Phases))
	for _, ph := range note.Phases {
		slices := make([]PipelineSliceDetailDTO, 0, len(ph.Slices))
		for _, sl := range ph.Slices {
			enriched := sl
			enriched.Status = idx.enrichedSliceStatus(sl)
			if ref := strings.TrimSpace(sl.TaskRef); ref != "" {
				if rec, ok := idx.tasksByKey[ref]; ok {
					if enriched.OwnerRole == "" {
						enriched.OwnerRole = rec.OwnerRole
					}
					if enriched.StartDate == "" {
						enriched.StartDate = rec.StartDate
					}
					if enriched.DueDate == "" {
						enriched.DueDate = rec.DueDate
					}
				}
			}

			slDTO := PipelineSliceDetailDTO{
				PipelineSlice:  enriched,
				TaskSummary:    idx.taskSummaryForSlice(note.Slug, ph.ID, enriched),
				MeetingSummary: idx.meetingForSlice(note.Slug, ph.ID, enriched),
			}
			if strings.TrimSpace(sl.SpecRef) != "" {
				specSum := pipeline.InspectSpec(v, sl.SpecRef)
				slDTO.SpecSummary = &specSum
			}
			if sl.Kind == "code" && strings.TrimSpace(sl.Branch) != "" {
				probe := pipeline.ProbeCodeBranch(idx.dualRoot, idx.primaryHeadSHA, sl.Branch, sl.BaseSHA, sl.VerifiedSHA, sl.MergedSHA)
				slDTO.GitProbe = &probe
			}
			slices = append(slices, slDTO)
		}
		appetiteDays := ph.AppetiteDays
		startedAt := ph.StartedAt
		dueAt := ph.DueAt
		if ph.Appetite != nil {
			if strings.TrimSpace(startedAt) == "" && strings.TrimSpace(ph.Appetite.StartedAt) != "" {
				startedAt = strings.TrimSpace(ph.Appetite.StartedAt)
			}
			if strings.TrimSpace(dueAt) == "" && strings.TrimSpace(ph.Appetite.DueAt) != "" {
				dueAt = strings.TrimSpace(ph.Appetite.DueAt)
			}
			if appetiteDays == nil && ph.Appetite.BudgetDays != nil {
				days := *ph.Appetite.BudgetDays
				appetiteDays = &days
			}
		}
		phases = append(phases, PipelinePhaseDetailDTO{
			ID:                ph.ID,
			Title:             ph.Title,
			Topology:          ph.Topology,
			Status:            ph.Status,
			Appetite:          ph.Appetite,
			AppetiteDays:      appetiteDays,
			FreezeLock:        ph.FreezeLock,
			ExplorationExempt: ph.ExplorationExempt,
			StartedAt:         startedAt,
			CompletedAt:       ph.CompletedAt,
			DueAt:             dueAt,
			IterativeLoop:     ph.IterativeLoop,
			JoinGate:          ph.JoinGate,
			MeetingSummary:    idx.meetingForPhase(note.Slug, ph),
			Slices:            slices,
			Checklist:         ph.Checklist,
		})
	}

	return PipelineDetailDTO{
		Slug:                 note.Slug,
		Path:                 note.Path,
		Version:              note.Version,
		VaultMode:            idx.dualRoot.VaultMode,
		Title:                note.Title,
		Kind:                 note.Kind,
		Parent:               note.Parent,
		Created:              note.Created,
		Updated:              note.Updated,
		Tags:                 note.Tags,
		Sources:              note.Sources,
		Confidence:           note.Confidence,
		SchemaVersion:        note.SchemaVersion,
		Status:               note.Status,
		PresetID:             note.PresetID,
		PresetSource:         note.PresetSource,
		PresetRevisionSHA256: note.PresetRevisionSHA256,
		CurrentPhaseID:       note.CurrentPhaseID,
		CurrentNode:          note.CurrentNode,
		FreezeState:          note.FreezeState,
		LastChatSaveID:       note.LastChatSaveID,
		DriverSaveID:         note.DriverSaveID,
		Appetite:             note.Appetite,
		ExternalWait:         note.ExternalWait,
		Baseline:             note.Baseline,
		TwoPlane:             idx.twoPlane,
		LatestCheckpoint:     idx.latestCheckpoint,
		Phases:               phases,
		Transitions:          note.Transitions,
		HumanNotesMarkdown:   note.HumanNotesMarkdown,
		RenderedCardMarkdown: note.RenderedCardMarkdown,
	}
}

func buildPipelineSummaryDTO(note *pipeline.PipelineNote, idx *vaultProjectionIndex) PipelineSummaryDTO {
	sum := PipelineSummaryDTO{
		Slug:           note.Slug,
		Path:           note.Path,
		Version:        note.Version,
		Title:          note.Title,
		Kind:           note.Kind,
		Parent:         note.Parent,
		Status:         note.Status,
		PresetID:       note.PresetID,
		PresetSource:   note.PresetSource,
		CurrentPhaseID: note.CurrentPhaseID,
		CurrentNode:    note.CurrentNode,
		DriverSaveID:   note.DriverSaveID,
		FreezeState:    note.FreezeState,
		Created:        note.Created,
		Updated:        note.Updated,
		Appetite:       note.Appetite,
		ExternalWait:   note.ExternalWait,
		PhaseCount:     len(note.Phases),
	}

	// Track unique tasks across slices and workflow pipeline_ref bindings so nothing is double-counted.
	seenTasks := map[string]bool{}
	recordTask := func(rec lightweightTaskRecord) {
		key := fmt.Sprintf("%s#%d", rec.Tag, rec.ID)
		if !seenTasks[key] {
			seenTasks[key] = true
			accumulateTaskSummary(&sum.TaskSummary, rec)
		}
	}

	activePhaseID := note.CurrentNode
	if activePhaseID == "" {
		activePhaseID = note.CurrentPhaseID
	}
	for _, ph := range note.Phases {
		if activePhaseID != "" && ph.ID == activePhaseID {
			sum.CurrentGateMeeting = idx.meetingForPhase(note.Slug, ph)
		}
		for _, sl := range ph.Slices {
			sum.SliceCount++
			if isSliceDoneStatus(idx.enrichedSliceStatus(sl)) {
				sum.SlicesDoneCount++
			}
			sum.ReworkTotal += sl.ReworkCount
			if sl.MaxRework > sum.MaxRework {
				sum.MaxRework = sl.MaxRework
			}
			if sl.Kind == "code" && strings.TrimSpace(sl.Branch) != "" {
				probe := pipeline.ProbeCodeBranch(idx.dualRoot, idx.primaryHeadSHA, sl.Branch, sl.BaseSHA, sl.VerifiedSHA, sl.MergedSHA)
				switch probe.State {
				case "unborn":
					sum.BranchStates.Unborn++
				case "active":
					sum.BranchStates.Active++
				case "merged":
					sum.BranchStates.Merged++
				case "diverged_or_stale":
					sum.BranchStates.DivergedOrStale++
				}
			}

			if ref := strings.TrimSpace(sl.TaskRef); ref != "" {
				if rec, ok := idx.tasksByKey[ref]; ok {
					recordTask(rec)
				}
				continue
			}

			sliceRef := note.Slug + "/" + ph.ID + "/" + sl.ID
			tag := strings.TrimSpace(sl.TaskTag)
			if tag != "" {
				for _, rec := range idx.tasksByTag[tag] {
					if rec.PipelineRef != "" && rec.PipelineRef != sliceRef {
						continue
					}
					recordTask(rec)
				}
			}
			for _, rec := range idx.tasksByPipeRef[sliceRef] {
				recordTask(rec)
			}
		}
	}
	for _, rec := range idx.tasksByPipeline[note.Slug] {
		recordTask(rec)
	}
	return sum
}

func accumulateTaskSummary(dst *PipelineTaskSummaryDTO, rec lightweightTaskRecord) {
	dst.Total++
	switch rec.Status {
	case "done":
		dst.Done++
	case "in-progress":
		dst.InProgress++
	}
	if rec.BlockedByMeeting != "" && rec.Status != "done" && rec.Status != "cancelled" {
		dst.BlockedByMeetingCount++
	}
}

func pipelineStatusPriority(status string) int {
	switch status {
	case "waiting_human":
		return 0
	case "active", "blocked", "external_wait":
		return 1
	default:
		return 2
	}
}

func parseComparableUpdatedTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// maxaListPipelines handles GET .../api/maxa/pipelines (read-only).
func (s *Server) maxaListPipelines(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}

	idx, err := buildVaultProjectionIndex(v, s.resolveMaxaDataDir())
	if err != nil {
		if errors.Is(err, pipeline.ErrVaultSymlinkForbidden) {
			writeJSON(w, http.StatusConflict, map[string]any{"code": "VAULT_SYMLINK_FORBIDDEN", "message": err.Error()})
			return
		}
		writeError(w, err)
		return
	}

	items := make([]PipelineSummaryDTO, 0, len(idx.workflows))
	for _, note := range idx.workflows {
		items = append(items, buildPipelineSummaryDTO(note, idx))
	}

	sort.Slice(items, func(i, j int) bool {
		pi := pipelineStatusPriority(items[i].Status)
		pj := pipelineStatusPriority(items[j].Status)
		if pi != pj {
			return pi < pj
		}
		if pi <= 1 && (items[i].Kind == "sub") != (items[j].Kind == "sub") {
			return items[i].Kind != "sub"
		}
		ti, oki := parseComparableUpdatedTime(items[i].Updated)
		tj, okj := parseComparableUpdatedTime(items[j].Updated)
		if oki && okj && !ti.Equal(tj) {
			return ti.After(tj)
		}
		if items[i].Updated != items[j].Updated {
			return items[i].Updated > items[j].Updated
		}
		return items[i].Slug < items[j].Slug
	})

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, PipelineListResponse{
		VaultMode:        idx.dualRoot.VaultMode,
		DriftState:       idx.twoPlane.DriftState,
		TwoPlane:         idx.twoPlane,
		LatestCheckpoint: idx.latestCheckpoint,
		Items:            items,
	})
}

// maxaGetPipeline handles GET .../api/maxa/pipelines/{slug} (read-only).
func (s *Server) maxaGetPipeline(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	slug := strings.TrimSpace(chi.URLParam(r, "slug"))
	if err := pipeline.ValidateSlug(slug); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rel := "pipelines/" + slug + ".md"
	if v.IsExcluded(rel) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	abs, err := vault.SafeJoin(v.Root(), rel)
	if err != nil {
		writeError(w, err)
		return
	}
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "pipeline not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		http.Error(w, "pipeline note must be a regular file", http.StatusConflict)
		return
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		writeError(w, err)
		return
	}
	note, err := pipeline.ParsePipelineNote(raw, slug, rel)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if note == nil {
		http.Error(w, "pipeline not found", http.StatusNotFound)
		return
	}

	idx, err := buildVaultProjectionIndex(v, s.resolveMaxaDataDir())
	if err != nil {
		if errors.Is(err, pipeline.ErrVaultSymlinkForbidden) {
			writeJSON(w, http.StatusConflict, map[string]any{"code": "VAULT_SYMLINK_FORBIDDEN", "message": err.Error()})
			return
		}
		writeError(w, err)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, buildPipelineDetailDTO(v, note, idx))
}

type patchPipelineRequest struct {
	BaseVersion *string `json:"baseVersion"`
	Action      string  `json:"action"`

	// set_slice_certainty
	PhaseID   *string `json:"phase_id"`
	SliceID   *string `json:"slice_id"`
	Certainty *string `json:"certainty"`

	// update_external_wait
	Resolve       *bool   `json:"resolve"`
	Provider      *string `json:"provider"`
	SubmissionRef *string `json:"submission_ref"`
	SubmittedAt   *string `json:"submitted_at"`
	ExpectedBy    *string `json:"expected_by"`
	Outcome       *string `json:"outcome"`
	Note          *string `json:"note"`

	// resolve_code_rewound
	Mode *string `json:"mode"`

	// update_human_notes
	HumanNotesMarkdown *string `json:"human_notes_markdown"`
}

func validatePatchPipelineRequest(req patchPipelineRequest) error {
	if req.BaseVersion == nil {
		return errors.New("baseVersion is required")
	}
	switch req.Action {
	case "set_slice_certainty":
		if req.PhaseID == nil || req.SliceID == nil || req.Certainty == nil {
			return errors.New("set_slice_certainty requires phase_id, slice_id, and certainty")
		}
		if req.Resolve != nil || req.Provider != nil || req.SubmissionRef != nil || req.SubmittedAt != nil ||
			req.ExpectedBy != nil || req.Outcome != nil || req.Note != nil || req.Mode != nil || req.HumanNotesMarkdown != nil {
			return errors.New("set_slice_certainty received unexpected fields")
		}
		return nil

	case "update_external_wait":
		if req.PhaseID != nil || req.SliceID != nil || req.Certainty != nil || req.Mode != nil || req.HumanNotesMarkdown != nil {
			return errors.New("update_external_wait received unexpected fields")
		}
		if req.Resolve != nil && *req.Resolve {
			if req.Outcome == nil || strings.TrimSpace(*req.Outcome) == "" {
				return errors.New("update_external_wait with resolve=true requires outcome")
			}
			return nil
		}
		if req.Provider == nil || strings.TrimSpace(*req.Provider) == "" || req.SubmittedAt == nil || strings.TrimSpace(*req.SubmittedAt) == "" {
			return errors.New("update_external_wait requires provider and submitted_at (or resolve=true with outcome)")
		}
		return nil

	case "resolve_code_rewound":
		if req.Mode == nil || (*req.Mode != "inspect_only" && *req.Mode != "restore_plane_a") {
			return errors.New("resolve_code_rewound requires mode=inspect_only or restore_plane_a")
		}
		if req.PhaseID != nil || req.SliceID != nil || req.Certainty != nil || req.Resolve != nil ||
			req.Provider != nil || req.SubmissionRef != nil || req.SubmittedAt != nil ||
			req.ExpectedBy != nil || req.Outcome != nil || req.Note != nil || req.HumanNotesMarkdown != nil {
			return errors.New("resolve_code_rewound received unexpected fields")
		}
		return nil

	case "update_human_notes":
		if req.HumanNotesMarkdown == nil {
			return errors.New("update_human_notes requires human_notes_markdown")
		}
		if req.PhaseID != nil || req.SliceID != nil || req.Certainty != nil || req.Resolve != nil ||
			req.Provider != nil || req.SubmissionRef != nil || req.SubmittedAt != nil ||
			req.ExpectedBy != nil || req.Outcome != nil || req.Note != nil || req.Mode != nil {
			return errors.New("update_human_notes received unexpected fields")
		}
		return nil

	default:
		return fmt.Errorf("unsupported action %q (expected set_slice_certainty|update_external_wait|resolve_code_rewound|update_human_notes)", req.Action)
	}
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// maxaPatchPipeline handles PATCH .../api/maxa/pipelines/{slug} under external flock
// with baseVersion SHA-256 optimistic concurrency control (409 on conflict).
func (s *Server) maxaPatchPipeline(w http.ResponseWriter, r *http.Request) {
	v := s.currentVault()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	slug := strings.TrimSpace(chi.URLParam(r, "slug"))
	if err := pipeline.ValidateSlug(slug); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rel := "pipelines/" + slug + ".md"
	if v.IsExcluded(rel) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	abs, err := vault.SafeJoin(v.Root(), rel)
	if err != nil {
		writeError(w, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	var req patchPipelineRequest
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
	if err := validatePatchPipelineRequest(req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	pipeLock, err := schedule.PipelineLockName(slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	lockNames := []string{pipeLock}
	if req.Action == "resolve_code_rewound" {
		// Acquired in strict ASCII byte order by WithVaultLocks ("pipelines.<slug>.lock" < "vault.lifecycle.lock").
		lockNames = append(lockNames, schedule.VaultLifecycleLockName)
	}

	dataDir := s.resolveMaxaDataDir()

	var (
		notFound        bool
		notRegular      bool
		conflict        bool
		conflictVersion string
		conflictRaw     []byte
		badReqErr       error
		unavailableErr  error
		savedNote       *pipeline.PipelineNote
	)

	lockErr := schedule.WithVaultLocks(dataDir, v.Root(), lockNames, schedule.DefaultVaultLockTimeout, func() error {
		info, lerr := os.Lstat(abs)
		if errors.Is(lerr, os.ErrNotExist) {
			notFound = true
			return nil
		}
		if lerr != nil {
			return lerr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			notRegular = true
			return nil
		}
		raw, rerr := os.ReadFile(abs)
		if rerr != nil {
			return rerr
		}
		existing, perr := pipeline.ParsePipelineNote(raw, slug, rel)
		if perr != nil {
			return perr
		}
		if existing == nil {
			notFound = true
			return nil
		}

		currentVersion := schedule.SHA256Hex(raw)
		if *req.BaseVersion != currentVersion {
			conflict = true
			conflictVersion = currentVersion
			conflictRaw = raw
			return nil
		}

		nowUTC := time.Now().UTC()
		var (
			nextBytes []byte
			nextNote  *pipeline.PipelineNote
			merr      error
		)

		switch req.Action {
		case "set_slice_certainty":
			nextBytes, nextNote, merr = pipeline.PatchSetSliceCertainty(
				raw, slug, rel, *req.PhaseID, *req.SliceID, *req.Certainty, nowUTC,
			)
		case "update_external_wait":
			upd := pipeline.ExternalWaitUpdate{
				Resolve:       req.Resolve != nil && *req.Resolve,
				Provider:      derefString(req.Provider),
				SubmissionRef: derefString(req.SubmissionRef),
				SubmittedAt:   derefString(req.SubmittedAt),
				ExpectedBy:    derefString(req.ExpectedBy),
				Outcome:       derefString(req.Outcome),
				Note:          derefString(req.Note),
			}
			nextBytes, nextNote, merr = pipeline.PatchUpdateExternalWait(raw, slug, rel, upd, nowUTC)
		case "update_human_notes":
			nextBytes, nextNote, merr = pipeline.PatchUpdateHumanNotes(raw, slug, rel, *req.HumanNotesMarkdown)
		case "resolve_code_rewound":
			dualRoot, derr := pipeline.ResolveDualRoot(v.Root(), dataDir)
			if derr != nil {
				return derr
			}
			cp, _, rErr := pipeline.ResolveCodeRewoundLocked(dualRoot, *req.Mode, slug, nowUTC)
			if rErr != nil {
				if errors.Is(rErr, pipeline.ErrRestorePlaneAUnavailable) {
					unavailableErr = rErr
					return nil
				}
				return rErr
			}
			nextBytes, nextNote, merr = pipeline.PatchRecordRewoundResolution(raw, slug, rel, *req.Mode, cp, nowUTC)
		}

		if merr != nil {
			if errors.Is(merr, pipeline.ErrInvalidPipelineMutation) || errors.Is(merr, pipeline.ErrSliceNotFound) {
				badReqErr = merr
				return nil
			}
			return merr
		}

		// Refuse an observed external edit right before atomic publication.
		recheck, cerr := os.ReadFile(abs)
		if cerr != nil || !bytes.Equal(recheck, raw) {
			conflict = true
			if cerr == nil {
				conflictVersion = schedule.SHA256Hex(recheck)
				conflictRaw = recheck
			}
			return nil
		}

		if err := atomicWriteMatchingVaultTemp(abs, nextBytes, info.Mode().Perm()); err != nil {
			return err
		}
		savedNote = nextNote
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
		if errors.Is(lockErr, pipeline.ErrVaultSymlinkForbidden) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"code":    "VAULT_SYMLINK_FORBIDDEN",
				"message": lockErr.Error(),
			})
			return
		}
		writeError(w, lockErr)
		return
	}
	if notFound {
		http.Error(w, "pipeline not found", http.StatusNotFound)
		return
	}
	if notRegular {
		http.Error(w, "pipeline note must be a regular file", http.StatusConflict)
		return
	}
	if unavailableErr != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":    "RESTORE_UNAVAILABLE",
			"message": unavailableErr.Error(),
		})
		return
	}
	if badReqErr != nil {
		if errors.Is(badReqErr, pipeline.ErrSliceNotFound) {
			http.Error(w, badReqErr.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, badReqErr.Error(), http.StatusBadRequest)
		return
	}

	idx, idxErr := buildVaultProjectionIndex(v, dataDir)
	if idxErr != nil {
		writeError(w, idxErr)
		return
	}

	if conflict {
		resp := map[string]any{
			"code":    "VERSION_CONFLICT",
			"version": conflictVersion,
		}
		if len(conflictRaw) > 0 {
			if latestNote, perr := pipeline.ParsePipelineNote(conflictRaw, slug, rel); perr == nil && latestNote != nil {
				resp["pipeline"] = buildPipelineDetailDTO(v, latestNote, idx)
			}
		}
		writeJSON(w, http.StatusConflict, resp)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, buildPipelineDetailDTO(v, savedNote, idx))
}
