package pipeline

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ZenNotes/znserver/internal/schedule"
	"gopkg.in/yaml.v3"
)

const (
	HumanNotesStartMarker = "<!-- pipeline:human-notes:start -->"
	HumanNotesEndMarker   = "<!-- pipeline:human-notes:end -->"
	maxTransitionsInNote  = 50
)

var (
	ErrInvalidPipelineNote     = errors.New("invalid pipeline note")
	ErrInvalidPipelineMutation = errors.New("invalid pipeline mutation")
	ErrSliceNotFound           = errors.New("pipeline phase or slice not found")
)

var (
	pipelineSlugRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	pipelineStatusTagRe   = regexp.MustCompile(`^status/(draft|active|blocked|external_wait|waiting_human|completed|aborted|archived)$`)
	validPipelineStatuses = map[string]bool{
		"draft":         true,
		"active":        true,
		"blocked":       true,
		"external_wait": true,
		"waiting_human": true,
		"completed":     true,
		"aborted":       true,
		"archived":      true,
	}

	v3PhaseHeadingRe   = regexp.MustCompile(`^###\s+\[(DONE|ACTIVE|PENDING|SKIPPED)\]\s+([A-Za-z0-9][A-Za-z0-9_-]{0,63})\s*:\s*(.+?)\s*$`)
	v3SectionHeadingRe = regexp.MustCompile(`^(#{1,3})\s+(.+?)\s*$`)
	v3FenceRe          = regexp.MustCompile("^\\s*(" + "```" + "|~~~)")
	v3ChecklistRe      = regexp.MustCompile(`^\s*-\s+\[([ xX])\]\s+(.+?)\s*$`)
	v3TaskTagRe        = regexp.MustCompile(`\[TASK:\s*([A-Za-z0-9_-]+)/(task_[0-9]{3,})\]`)
	v3MeetingTagRe     = regexp.MustCompile(`\[MEETING:\s*([a-z0-9][a-z0-9-]{0,63})\]`)
	v3MeetingLinkRe    = regexp.MustCompile(`\[\[meetings/([^\]|#]+?)(?:\.md)?(?:\|[^\]]*)?\]\]`)
	v3VerdictRe        = regexp.MustCompile(`\(verdict:\s*([A-Z0-9][A-Z0-9_-]{0,31})\)`)
	v3SubTagRe         = regexp.MustCompile(`\[SUB:\s*([a-z0-9][a-z0-9-]{0,63})\]`)
	v3MilestoneTagRe   = regexp.MustCompile(`\[MILESTONE:\s*([A-Za-z0-9][A-Za-z0-9_-]{0,63})\]`)
	v3MilestoneGateRe  = regexp.MustCompile(`\(gate:\s*(checklist|meeting:[a-z0-9][a-z0-9-]{0,63})\)`)
)

// WorkflowChecklistItem captures one parsed Markdown checklist item from a Workflow v3 body.
type WorkflowChecklistItem struct {
	Line            int    `json:"line"`
	Checked         bool   `json:"checked"`
	Text            string `json:"text"`
	Kind            string `json:"kind"` // task | meeting | sub | milestone | plain
	PhaseID         string `json:"phase_id,omitempty"`
	PhaseState      string `json:"phase_state,omitempty"`
	Tag             string `json:"tag,omitempty"`
	TaskDirName     string `json:"task_dir_name,omitempty"`
	TaskRef         string `json:"task_ref,omitempty"`
	MeetingType     string `json:"meeting_type,omitempty"`
	MeetingStem     string `json:"meeting_stem,omitempty"`
	ExpectedVerdict string `json:"expected_verdict,omitempty"`
	SubSlug         string `json:"sub_slug,omitempty"`
	MilestoneID     string `json:"milestone_id,omitempty"`
	Gate            string `json:"gate,omitempty"`
}

// yamlFlexString preserves unquoted YAML timestamps/dates (e.g. 2026-12-16) and
// numeric-looking scalars verbatim as strings when unmarshaling frontmatter.
type yamlFlexString string

func (f *yamlFlexString) UnmarshalYAML(value *yaml.Node) error {
	if value == nil {
		*f = ""
		return nil
	}
	if value.Kind == yaml.ScalarNode {
		if value.Tag == "!!null" {
			*f = ""
			return nil
		}
		*f = yamlFlexString(value.Value)
		return nil
	}
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	*f = yamlFlexString(s)
	return nil
}

// ValidateSlug checks a canonical pipeline slug.
func ValidateSlug(slug string) error {
	if !pipelineSlugRe.MatchString(slug) {
		return fmt.Errorf("%w: invalid pipeline slug %q", ErrInvalidPipelineNote, slug)
	}
	return nil
}

// AppetiteInfo captures Shape Up appetite budget & circuit breaker state.
type AppetiteInfo struct {
	BudgetDays            *int   `yaml:"budget_days,omitempty" json:"budget_days,omitempty"`
	StartedAt             string `yaml:"started_at,omitempty" json:"started_at,omitempty"`
	DueAt                 string `yaml:"due_at,omitempty" json:"due_at,omitempty"`
	CircuitBreakerTripped bool   `yaml:"circuit_breaker_tripped" json:"circuit_breaker_tripped"`
}

// ExternalWaitInfo captures store/platform review or external dependency wait metadata.
type ExternalWaitInfo struct {
	Provider      string `yaml:"provider" json:"provider"`
	SubmissionRef string `yaml:"submission_ref,omitempty" json:"submission_ref,omitempty"`
	SubmittedAt   string `yaml:"submitted_at" json:"submitted_at"`
	ExpectedBy    string `yaml:"expected_by,omitempty" json:"expected_by,omitempty"`
	ResolvedAt    string `yaml:"resolved_at,omitempty" json:"resolved_at,omitempty"`
	Outcome       string `yaml:"outcome,omitempty" json:"outcome,omitempty"`
	Note          string `yaml:"note,omitempty" json:"note,omitempty"`
}

// BaselineInfo captures the frontmatter-recorded two-plane checkpoint baseline.
type BaselineInfo struct {
	CreatedCodeSHA    string `yaml:"created_code_sha,omitempty" json:"created_code_sha,omitempty"`
	LastCheckpointSeq int    `yaml:"last_checkpoint_seq,omitempty" json:"last_checkpoint_seq,omitempty"`
	LastCodeSHA       string `yaml:"last_code_sha,omitempty" json:"last_code_sha,omitempty"`
	LastVaultSHA      string `yaml:"last_vault_sha,omitempty" json:"last_vault_sha,omitempty"`
}

// IterativeLoopInfo captures greybox/prototype iteration loop metadata.
type IterativeLoopInfo struct {
	Enabled          bool   `yaml:"enabled" json:"enabled"`
	CurrentIteration int    `yaml:"current_iteration,omitempty" json:"current_iteration,omitempty"`
	MaxIterations    int    `yaml:"max_iterations" json:"max_iterations"`
	ExitMeetingType  string `yaml:"exit_meeting_type,omitempty" json:"exit_meeting_type,omitempty"`
	ExitVerdict      string `yaml:"exit_verdict,omitempty" json:"exit_verdict,omitempty"`
}

// JoinGateMeetingInfo captures the meeting gate contract in a phase's join_gate.
type JoinGateMeetingInfo struct {
	MeetingType     string   `yaml:"meeting_type,omitempty" json:"meeting_type,omitempty"`
	MeetingID       string   `yaml:"meeting_id,omitempty" json:"meeting_id,omitempty"`
	AllowedVerdicts []string `yaml:"allowed_verdicts,omitempty" json:"allowed_verdicts,omitempty"`
	ReworkVerdicts  []string `yaml:"rework_verdicts,omitempty" json:"rework_verdicts,omitempty"`
	AbortVerdicts   []string `yaml:"abort_verdicts,omitempty" json:"abort_verdicts,omitempty"`
}

// JoinGateInfo captures a phase's JoinGate configuration and observed status.
type JoinGateInfo struct {
	MeetingID string               `yaml:"meeting_id,omitempty" json:"meeting_id,omitempty"`
	Meeting   *JoinGateMeetingInfo `yaml:"meeting,omitempty" json:"meeting,omitempty"`
	Verdict   string               `yaml:"verdict,omitempty" json:"verdict,omitempty"`
	Status    string               `yaml:"status,omitempty" json:"status,omitempty"`
}

// EffectiveMeetingID returns the bound meeting_id from either join_gate.meeting_id or join_gate.meeting.meeting_id.
func (g *JoinGateInfo) EffectiveMeetingID() string {
	if g == nil {
		return ""
	}
	if strings.TrimSpace(g.MeetingID) != "" {
		return strings.TrimSpace(g.MeetingID)
	}
	if g.Meeting != nil {
		return strings.TrimSpace(g.Meeting.MeetingID)
	}
	return ""
}

// BudgetApprovalInfo captures human ask budget approval for asset_pack slices.
type BudgetApprovalInfo struct {
	Required   bool   `yaml:"required" json:"required"`
	Status     string `yaml:"status" json:"status"` // not_required | pending | approved
	ApprovedAt string `yaml:"approved_at,omitempty" json:"approved_at,omitempty"`
}

// PipelineSlice captures a heterogeneous slice (code | asset_pack | integration).
type PipelineSlice struct {
	ID               string              `yaml:"id" json:"id"`
	Title            string              `yaml:"title,omitempty" json:"title,omitempty"`
	Kind             string              `yaml:"kind" json:"kind"` // code | asset_pack | integration
	Status           string              `yaml:"status" json:"status"`
	OwnerRole        string              `yaml:"owner_role,omitempty" json:"owner_role,omitempty"`
	Certainty        string              `yaml:"certainty,omitempty" json:"certainty,omitempty"` // uphill | downhill
	Workspace        string              `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Branch           string              `yaml:"branch,omitempty" json:"branch,omitempty"`
	BaseSHA          string              `yaml:"base_sha,omitempty" json:"base_sha,omitempty"`
	VerifiedSHA      string              `yaml:"verified_sha,omitempty" json:"verified_sha,omitempty"`
	MergedSHA        string              `yaml:"merged_sha,omitempty" json:"merged_sha,omitempty"`
	TaskTag          string              `yaml:"task_tag,omitempty" json:"task_tag,omitempty"`
	SpecRef          string              `yaml:"spec_ref,omitempty" json:"spec_ref,omitempty"`
	StartDate        string              `yaml:"start_date,omitempty" json:"start_date,omitempty"`
	DueDate          string              `yaml:"due_date,omitempty" json:"due_date,omitempty"`
	StartedAt        string              `yaml:"started_at,omitempty" json:"started_at,omitempty"`
	CompletedAt      string              `yaml:"completed_at,omitempty" json:"completed_at,omitempty"`
	ReworkCount      int                 `yaml:"rework_count" json:"rework_count"`
	MaxRework        int                 `yaml:"max_rework" json:"max_rework"`
	BudgetApproval   *BudgetApprovalInfo `yaml:"budget_approval,omitempty" json:"budget_approval,omitempty"`
	Deliverables     []string            `yaml:"deliverables,omitempty" json:"deliverables,omitempty"`
	DailiesMeetingID string              `yaml:"dailies_meeting_id,omitempty" json:"dailies_meeting_id,omitempty"`
	GateMeetingID    string              `yaml:"gate_meeting_id,omitempty" json:"gate_meeting_id,omitempty"`
	UpstreamSlices   []string            `yaml:"upstream_slices,omitempty" json:"upstream_slices,omitempty"`
	TaskRef          string              `yaml:"-" json:"task_ref,omitempty"`
	SubSlug          string              `yaml:"-" json:"sub_slug,omitempty"`
}

// PipelinePhase captures an ordered phase (trunk | fan_out) inside a pipeline.
type PipelinePhase struct {
	ID                string                  `yaml:"id" json:"id"`
	Title             string                  `yaml:"title" json:"title"`
	Topology          string                  `yaml:"topology" json:"topology"` // trunk | fan_out
	Status            string                  `yaml:"status" json:"status"`
	Appetite          *AppetiteInfo           `yaml:"appetite,omitempty" json:"appetite,omitempty"`
	AppetiteDays      *int                    `yaml:"appetite_days,omitempty" json:"appetite_days,omitempty"`
	FreezeLock        string                  `yaml:"freeze_lock,omitempty" json:"freeze_lock,omitempty"`
	ExplorationExempt bool                    `yaml:"exploration_exempt,omitempty" json:"exploration_exempt,omitempty"`
	StartedAt         string                  `yaml:"started_at,omitempty" json:"started_at,omitempty"`
	CompletedAt       string                  `yaml:"completed_at,omitempty" json:"completed_at,omitempty"`
	DueAt             string                  `yaml:"due_at,omitempty" json:"due_at,omitempty"`
	IterativeLoop     *IterativeLoopInfo      `yaml:"iterative_loop,omitempty" json:"iterative_loop,omitempty"`
	JoinGate          *JoinGateInfo           `yaml:"join_gate,omitempty" json:"join_gate,omitempty"`
	Slices            []PipelineSlice         `yaml:"slices" json:"slices"`
	Checklist         []WorkflowChecklistItem `yaml:"-" json:"checklist,omitempty"`
}

// PipelineTransition captures one audit transition entry in frontmatter transitions[].
type PipelineTransition struct {
	TS            string `yaml:"ts" json:"ts"`
	Action        string `yaml:"action" json:"action"`
	Actor         string `yaml:"actor,omitempty" json:"actor,omitempty"`
	PhaseID       string `yaml:"phase_id,omitempty" json:"phase_id,omitempty"`
	SliceID       string `yaml:"slice_id,omitempty" json:"slice_id,omitempty"`
	From          string `yaml:"from,omitempty" json:"from,omitempty"`
	To            string `yaml:"to,omitempty" json:"to,omitempty"`
	Note          string `yaml:"note,omitempty" json:"note,omitempty"`
	MeetingID     string `yaml:"meeting_id,omitempty" json:"meeting_id,omitempty"`
	Verdict       string `yaml:"verdict,omitempty" json:"verdict,omitempty"`
	CheckpointSeq *int   `yaml:"checkpoint_seq,omitempty" json:"checkpoint_seq,omitempty"`
}

// PipelineNote is the parsed representation of `.maxa/pipelines/<slug>.md`.
type PipelineNote struct {
	Slug                 string                  `yaml:"slug"`
	Path                 string                  `yaml:"-"`
	Version              string                  `yaml:"-"`
	Title                string                  `yaml:"title"`
	Created              string                  `yaml:"created"`
	Updated              string                  `yaml:"updated"`
	Type                 string                  `yaml:"type"`
	Kind                 string                  `yaml:"kind,omitempty"`
	Parent               string                  `yaml:"parent,omitempty"`
	Tags                 []string                `yaml:"tags"`
	Sources              []string                `yaml:"sources"`
	Confidence           string                  `yaml:"confidence"`
	SchemaVersion        int                     `yaml:"schema_version"`
	Status               string                  `yaml:"status"`
	PresetID             string                  `yaml:"preset_id"`
	PresetSource         string                  `yaml:"preset_source"`
	PresetRevisionSHA256 string                  `yaml:"preset_revision_sha256"`
	CurrentPhaseID       string                  `yaml:"current_phase_id"`
	CurrentNode          string                  `yaml:"current_node,omitempty"`
	FreezeState          string                  `yaml:"freeze_state"`
	LastChatSaveID       string                  `yaml:"last_chat_save_id,omitempty"`
	DriverSaveID         string                  `yaml:"driver_save_id,omitempty"`
	Appetite             *AppetiteInfo           `yaml:"appetite,omitempty"`
	ExternalWait         *ExternalWaitInfo       `yaml:"external_wait,omitempty"`
	Baseline             *BaselineInfo           `yaml:"baseline,omitempty"`
	Phases               []PipelinePhase         `yaml:"phases"`
	Transitions          []PipelineTransition    `yaml:"transitions"`
	ChecklistItems       []WorkflowChecklistItem `yaml:"-"`
	HumanNotesMarkdown   string                  `yaml:"-"`
	RenderedCardMarkdown string                  `yaml:"-"`
}

// IsV3 reports whether the pipeline note uses the Workflow v3 Markdown-native format.
func (n *PipelineNote) IsV3() bool {
	if n == nil {
		return false
	}
	return n.Kind == "main" || n.Kind == "sub" || n.SchemaVersion >= 3 || n.CurrentNode != ""
}

type rawPipelineFrontmatter struct {
	Slug                 yamlFlexString       `yaml:"slug"`
	Title                yamlFlexString       `yaml:"title"`
	Created              yamlFlexString       `yaml:"created"`
	Updated              yamlFlexString       `yaml:"updated"`
	Type                 yamlFlexString       `yaml:"type"`
	Kind                 yamlFlexString       `yaml:"kind"`
	Parent               yamlFlexString       `yaml:"parent"`
	Tags                 []yamlFlexString     `yaml:"tags"`
	Sources              []yamlFlexString     `yaml:"sources"`
	Confidence           yamlFlexString       `yaml:"confidence"`
	SchemaVersion        int                  `yaml:"schema_version"`
	Status               yamlFlexString       `yaml:"status"`
	PresetID             yamlFlexString       `yaml:"preset_id"`
	PresetSource         yamlFlexString       `yaml:"preset_source"`
	PresetRevisionSHA256 yamlFlexString       `yaml:"preset_revision_sha256"`
	CurrentPhaseID       yamlFlexString       `yaml:"current_phase_id"`
	CurrentNode          yamlFlexString       `yaml:"current_node"`
	FreezeState          yamlFlexString       `yaml:"freeze_state"`
	LastChatSaveID       yamlFlexString       `yaml:"last_chat_save_id"`
	DriverSaveID         yamlFlexString       `yaml:"driver_save_id"`
	Appetite             *AppetiteInfo        `yaml:"appetite"`
	ExternalWait         *ExternalWaitInfo    `yaml:"external_wait"`
	Baseline             *BaselineInfo        `yaml:"baseline"`
	Phases               []PipelinePhase      `yaml:"phases"`
	Transitions          []PipelineTransition `yaml:"transitions"`
}

func flexToStrings(items []yamlFlexString) []string {
	if items == nil {
		return []string{}
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = string(it)
	}
	return out
}

type parsedBodyPhase struct {
	state  string
	nodeID string
	title  string
	line   int
	items  []WorkflowChecklistItem
}

type parsedWorkflowBody struct {
	phases            []parsedBodyPhase
	checklistItems    []WorkflowChecklistItem
	humanNotes        string
	humanHeadingFound bool
	humanSectionStart int // byte offset in body right after the heading line's newline (or EOF)
	humanSectionEnd   int // byte offset in body of next heading (or len(body))
	humanHeadingStart int // byte offset in body of the `##`/`### 人工备注` line start
}

func parseWorkflowBody(body string) parsedWorkflowBody {
	res := parsedWorkflowBody{
		humanSectionStart: -1,
		humanSectionEnd:   -1,
		humanHeadingStart: -1,
	}

	inFence := false
	fenceMarker := ""
	currentPhaseIdx := -1
	inHumanNotes := false
	var humanNotesLines []string

	pos := 0
	lineno := 0
	for pos < len(body) {
		lineno++
		lineStart := pos
		nlRel := strings.IndexByte(body[pos:], '\n')
		var rawLine string
		var nextPos int
		if nlRel < 0 {
			rawLine = body[pos:]
			nextPos = len(body)
		} else {
			rawLine = body[pos : pos+nlRel]
			nextPos = pos + nlRel + 1
		}
		line := strings.TrimSuffix(rawLine, "\r")

		if m := v3FenceRe.FindStringSubmatch(line); m != nil {
			marker := m[1]
			if !inFence {
				inFence = true
				fenceMarker = marker
			} else if marker == fenceMarker {
				inFence = false
				fenceMarker = ""
			}
			if inHumanNotes {
				humanNotesLines = append(humanNotesLines, line)
			}
			pos = nextPos
			continue
		}

		if !inFence {
			if m := v3PhaseHeadingRe.FindStringSubmatch(line); m != nil {
				if inHumanNotes {
					res.humanSectionEnd = lineStart
					inHumanNotes = false
				}
				res.phases = append(res.phases, parsedBodyPhase{
					state:  m[1],
					nodeID: m[2],
					title:  strings.TrimSpace(m[3]),
					line:   lineno,
				})
				currentPhaseIdx = len(res.phases) - 1
				pos = nextPos
				continue
			}

			if m := v3SectionHeadingRe.FindStringSubmatch(line); m != nil {
				currentPhaseIdx = -1
				headingText := strings.TrimSpace(m[2])
				if inHumanNotes {
					res.humanSectionEnd = lineStart
					inHumanNotes = false
				}
				if headingText == "人工备注" {
					inHumanNotes = true
					if !res.humanHeadingFound {
						res.humanHeadingFound = true
						res.humanHeadingStart = lineStart
						res.humanSectionStart = nextPos
					}
				}
				pos = nextPos
				continue
			}
		}

		if inHumanNotes {
			humanNotesLines = append(humanNotesLines, line)
		}

		if !inFence {
			if m := v3ChecklistRe.FindStringSubmatch(line); m != nil {
				checked := strings.EqualFold(m[1], "x")
				content := strings.TrimSpace(m[2])
				item := WorkflowChecklistItem{
					Line:    lineno,
					Checked: checked,
					Text:    content,
					Kind:    "plain",
				}
				if currentPhaseIdx >= 0 {
					item.PhaseID = res.phases[currentPhaseIdx].nodeID
					item.PhaseState = res.phases[currentPhaseIdx].state
				}
				if tm := v3TaskTagRe.FindStringSubmatch(content); tm != nil {
					item.Kind = "task"
					item.Tag = tm[1]
					item.TaskDirName = tm[2]
					item.TaskRef = tm[1] + "/" + tm[2]
				} else if mm := v3MeetingTagRe.FindStringSubmatch(content); mm != nil {
					item.Kind = "meeting"
					item.MeetingType = mm[1]
					if lm := v3MeetingLinkRe.FindStringSubmatch(content); lm != nil {
						item.MeetingStem = strings.TrimSpace(lm[1])
					}
					if vm := v3VerdictRe.FindStringSubmatch(content); vm != nil {
						item.ExpectedVerdict = strings.TrimSpace(vm[1])
					}
				} else if sm := v3SubTagRe.FindStringSubmatch(content); sm != nil {
					item.Kind = "sub"
					item.SubSlug = sm[1]
				} else if msm := v3MilestoneTagRe.FindStringSubmatch(content); msm != nil {
					item.Kind = "milestone"
					item.MilestoneID = msm[1]
					if gm := v3MilestoneGateRe.FindStringSubmatch(content); gm != nil {
						item.Gate = gm[1]
					}
				}
				res.checklistItems = append(res.checklistItems, item)
				if currentPhaseIdx >= 0 {
					res.phases[currentPhaseIdx].items = append(res.phases[currentPhaseIdx].items, item)
				}
			}
		}

		pos = nextPos
	}

	if inHumanNotes {
		res.humanSectionEnd = len(body)
	}

	rawHuman := strings.Join(humanNotesLines, "\n")
	cleanedHuman := htmlCommentRe.ReplaceAllString(rawHuman, "")
	var noteLines []string
	for _, ln := range strings.Split(cleanedHuman, "\n") {
		if trimmed := strings.TrimSpace(ln); trimmed != "" {
			noteLines = append(noteLines, trimmed)
		}
	}
	res.humanNotes = strings.Join(noteLines, "\n")
	return res
}

func cleanChecklistItemTitle(text, fallback string, tagRe *regexp.Regexp) string {
	cleaned := strings.TrimSpace(tagRe.ReplaceAllString(text, ""))
	if cleaned == "" {
		return fallback
	}
	return cleaned
}

func buildV3PhasesFromBody(parsed parsedWorkflowBody) []PipelinePhase {
	phases := make([]PipelinePhase, 0, len(parsed.phases))
	for _, bp := range parsed.phases {
		workCount := 0
		slices := make([]PipelineSlice, 0)
		var meetings []WorkflowChecklistItem
		var reqGateType string

		for _, item := range bp.items {
			switch item.Kind {
			case "task":
				workCount++
				status := "pending"
				if item.Checked {
					status = "done"
				}
				slices = append(slices, PipelineSlice{
					ID:           item.TaskRef,
					Title:        cleanChecklistItemTitle(item.Text, item.TaskRef, v3TaskTagRe),
					Kind:         "code",
					Status:       status,
					TaskTag:      item.Tag,
					TaskRef:      item.TaskRef,
					Deliverables: []string{},
				})
			case "sub":
				workCount++
				status := "pending"
				if item.Checked {
					status = "completed"
				}
				slices = append(slices, PipelineSlice{
					ID:           "sub:" + item.SubSlug,
					Title:        cleanChecklistItemTitle(item.Text, item.SubSlug, v3SubTagRe),
					Kind:         "integration",
					Status:       status,
					SubSlug:      item.SubSlug,
					Deliverables: []string{},
				})
			case "meeting":
				meetings = append(meetings, item)
			case "milestone":
				if strings.HasPrefix(item.Gate, "meeting:") {
					reqGateType = strings.TrimPrefix(item.Gate, "meeting:")
				}
			}
		}

		topology := "trunk"
		if workCount > 1 {
			topology = "fan_out"
		}

		var joinGate *JoinGateInfo
		var primaryMeeting *WorkflowChecklistItem
		if reqGateType != "" {
			for i := len(meetings) - 1; i >= 0; i-- {
				if meetings[i].MeetingType == reqGateType {
					m := meetings[i]
					primaryMeeting = &m
					break
				}
			}
		}
		if primaryMeeting == nil && len(meetings) > 0 {
			m := meetings[len(meetings)-1]
			primaryMeeting = &m
		}
		if primaryMeeting != nil || reqGateType != "" {
			mType := reqGateType
			var meetingID string
			var allowedVerdicts []string
			gateStatus := "pending"
			var verdict string
			if bp.state == "SKIPPED" {
				gateStatus = "skipped"
			}
			if primaryMeeting != nil {
				if mType == "" {
					mType = primaryMeeting.MeetingType
				}
				if primaryMeeting.MeetingStem != "" && schedule.ValidateMeetingID(primaryMeeting.MeetingStem) == nil {
					meetingID = primaryMeeting.MeetingStem
				}
				if primaryMeeting.ExpectedVerdict != "" {
					allowedVerdicts = []string{primaryMeeting.ExpectedVerdict}
				}
				if primaryMeeting.Checked {
					gateStatus = "completed"
					verdict = primaryMeeting.ExpectedVerdict
				}
			}
			joinGate = &JoinGateInfo{
				MeetingID: meetingID,
				Meeting: &JoinGateMeetingInfo{
					MeetingType:     mType,
					MeetingID:       meetingID,
					AllowedVerdicts: allowedVerdicts,
				},
				Verdict: verdict,
				Status:  gateStatus,
			}
		}

		checklistCopy := make([]WorkflowChecklistItem, len(bp.items))
		copy(checklistCopy, bp.items)

		phases = append(phases, PipelinePhase{
			ID:        bp.nodeID,
			Title:     bp.title,
			Topology:  topology,
			Status:    strings.ToLower(bp.state),
			JoinGate:  joinGate,
			Slices:    slices,
			Checklist: checklistCopy,
		})
	}
	return phases
}

// ParsePipelineNote parses `.maxa/pipelines/<slug>.md` (supporting both Workflow v3
// Markdown-native instances and legacy v2 YAML-frontmatter instances). Returns (nil, nil)
// when the file is not a `type: pipeline` note.
func ParsePipelineNote(raw []byte, slug, vaultRelPath string) (*PipelineNote, error) {
	fmStart, fmEnd, bodyStart, ok := splitFrontmatterWithBodyStart(raw)
	if !ok {
		return nil, nil
	}
	var fm rawPipelineFrontmatter
	if err := yaml.Unmarshal(raw[fmStart:fmEnd], &fm); err != nil {
		return nil, fmt.Errorf("%w: YAML parse error: %v", ErrInvalidPipelineNote, err)
	}
	if strings.TrimSpace(string(fm.Type)) != "pipeline" {
		return nil, nil
	}

	note := PipelineNote{
		Slug:                 strings.TrimSpace(string(fm.Slug)),
		Title:                strings.TrimSpace(string(fm.Title)),
		Created:              strings.TrimSpace(string(fm.Created)),
		Updated:              strings.TrimSpace(string(fm.Updated)),
		Type:                 strings.TrimSpace(string(fm.Type)),
		Kind:                 strings.TrimSpace(string(fm.Kind)),
		Parent:               strings.TrimSpace(string(fm.Parent)),
		Tags:                 flexToStrings(fm.Tags),
		Sources:              flexToStrings(fm.Sources),
		Confidence:           strings.TrimSpace(string(fm.Confidence)),
		SchemaVersion:        fm.SchemaVersion,
		Status:               strings.TrimSpace(string(fm.Status)),
		PresetID:             strings.TrimSpace(string(fm.PresetID)),
		PresetSource:         strings.TrimSpace(string(fm.PresetSource)),
		PresetRevisionSHA256: strings.TrimSpace(string(fm.PresetRevisionSHA256)),
		CurrentPhaseID:       strings.TrimSpace(string(fm.CurrentPhaseID)),
		CurrentNode:          strings.TrimSpace(string(fm.CurrentNode)),
		FreezeState:          strings.TrimSpace(string(fm.FreezeState)),
		LastChatSaveID:       strings.TrimSpace(string(fm.LastChatSaveID)),
		DriverSaveID:         strings.TrimSpace(string(fm.DriverSaveID)),
		Appetite:             fm.Appetite,
		ExternalWait:         fm.ExternalWait,
		Baseline:             fm.Baseline,
		Phases:               fm.Phases,
		Transitions:          fm.Transitions,
	}

	if note.Slug == "" {
		note.Slug = slug
	}
	if note.Title == "" {
		note.Title = note.Slug
	}
	if note.FreezeState == "" {
		note.FreezeState = "none"
	}
	if note.CurrentPhaseID == "" && note.CurrentNode != "" {
		note.CurrentPhaseID = note.CurrentNode
	}
	if note.LastChatSaveID == "" && note.DriverSaveID != "" {
		note.LastChatSaveID = note.DriverSaveID
	}

	body := string(raw[bodyStart:])
	parsedBody := parseWorkflowBody(body)
	if len(parsedBody.checklistItems) > 0 {
		note.ChecklistItems = parsedBody.checklistItems
	}

	if len(note.Phases) == 0 && (len(parsedBody.phases) > 0 || note.Kind == "main" || note.Kind == "sub") {
		note.Phases = buildV3PhasesFromBody(parsedBody)
		if note.SchemaVersion == 0 {
			note.SchemaVersion = 3
		}
	} else if note.SchemaVersion == 0 && note.IsV3() {
		note.SchemaVersion = 3
	}

	if note.Phases == nil {
		note.Phases = []PipelinePhase{}
	}
	for i := range note.Phases {
		if ap := note.Phases[i].Appetite; ap != nil {
			if strings.TrimSpace(note.Phases[i].StartedAt) == "" && strings.TrimSpace(ap.StartedAt) != "" {
				note.Phases[i].StartedAt = strings.TrimSpace(ap.StartedAt)
			}
			if strings.TrimSpace(note.Phases[i].DueAt) == "" && strings.TrimSpace(ap.DueAt) != "" {
				note.Phases[i].DueAt = strings.TrimSpace(ap.DueAt)
			}
			if note.Phases[i].AppetiteDays == nil && ap.BudgetDays != nil {
				days := *ap.BudgetDays
				note.Phases[i].AppetiteDays = &days
			}
		}
		if note.Phases[i].Slices == nil {
			note.Phases[i].Slices = []PipelineSlice{}
		}
		for j := range note.Phases[i].Slices {
			if note.Phases[i].Slices[j].Deliverables == nil {
				note.Phases[i].Slices[j].Deliverables = []string{}
			}
			if note.Phases[i].Slices[j].UpstreamSlices == nil {
				note.Phases[i].Slices[j].UpstreamSlices = []string{}
			}
		}
	}
	if note.Transitions == nil {
		note.Transitions = []PipelineTransition{}
	}

	note.Path = vaultRelPath
	note.Version = schedule.SHA256Hex(raw)
	note.RenderedCardMarkdown, note.HumanNotesMarkdown = splitContinuationCardAndHumanNotes(body, parsedBody)
	return &note, nil
}

func splitContinuationCardAndHumanNotes(body string, parsedBody parsedWorkflowBody) (card string, humanNotes string) {
	startIdx := strings.Index(body, HumanNotesStartMarker)
	endIdx := strings.Index(body, HumanNotesEndMarker)
	if startIdx >= 0 && endIdx >= startIdx+len(HumanNotesStartMarker) {
		inner := body[startIdx+len(HumanNotesStartMarker) : endIdx]
		inner = strings.TrimPrefix(inner, "\r\n")
		inner = strings.TrimPrefix(inner, "\n")
		inner = strings.TrimSuffix(inner, "\r\n")
		inner = strings.TrimSuffix(inner, "\n")

		before := body[:startIdx]
		// Strip the trailing `## 人工备注` / `### 人工备注` heading from the Continuation Card slice if present.
		trimmedBefore := strings.TrimRight(before, " \t\r\n")
		for _, heading := range []string{"\n### 人工备注", "\n## 人工备注"} {
			if idx := strings.LastIndex(trimmedBefore, heading); idx >= 0 && strings.TrimSpace(trimmedBefore[idx+len(heading):]) == "" {
				before = trimmedBefore[:idx]
				goto doneBefore
			}
		}
		if t := strings.TrimSpace(trimmedBefore); t == "### 人工备注" || t == "## 人工备注" {
			before = ""
		}
	doneBefore:
		return strings.TrimSpace(before), inner
	}

	if parsedBody.humanHeadingFound && parsedBody.humanHeadingStart >= 0 {
		before := body[:parsedBody.humanHeadingStart]
		if parsedBody.humanSectionEnd >= 0 && parsedBody.humanSectionEnd < len(body) {
			before += body[parsedBody.humanSectionEnd:]
		}
		return strings.TrimSpace(before), parsedBody.humanNotes
	}
	return strings.TrimSpace(body), ""
}

// --- Safe byte-preserving mutators ---

func detectNewline(raw []byte) string {
	if bytes.Contains(raw, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

// leadingHTMLCommentBlock extracts any leading whitespace + HTML comments at the
// top of a v3 `### 人工备注` section so instruction comments survive edits.
func leadingHTMLCommentBlock(sectionBody string) string {
	rest := strings.TrimLeft(sectionBody, "\r\n \t")
	var preserved []string
	for strings.HasPrefix(rest, "<!--") {
		end := strings.Index(rest, "-->")
		if end < 0 {
			break
		}
		preserved = append(preserved, rest[:end+3])
		rest = strings.TrimLeft(rest[end+3:], "\r\n \t")
	}
	return strings.Join(preserved, "\n")
}

// PatchUpdateHumanNotes updates ONLY the protected human notes section (either v2
// <!-- pipeline:human-notes:start --> ... <!-- pipeline:human-notes:end --> markers or
// v3 `### 人工备注` heading) while preserving frontmatter and other Markdown sections
// byte-for-byte.
func PatchUpdateHumanNotes(raw []byte, slug, vaultRelPath, humanNotes string) ([]byte, *PipelineNote, error) {
	existing, err := ParsePipelineNote(raw, slug, vaultRelPath)
	if err != nil {
		return nil, nil, err
	}
	if existing == nil {
		return nil, nil, fmt.Errorf("%w: note is not type: pipeline", ErrInvalidPipelineNote)
	}
	_, _, bodyStart, ok := splitFrontmatterWithBodyStart(raw)
	if !ok {
		return nil, nil, fmt.Errorf("%w: missing YAML frontmatter fences", ErrInvalidPipelineNote)
	}
	nl := detectNewline(raw)
	body := raw[bodyStart:]
	startMarker := []byte(HumanNotesStartMarker)
	endMarker := []byte(HumanNotesEndMarker)

	sIdx := bytes.Index(body, startMarker)
	eIdx := bytes.Index(body, endMarker)

	normalizedNotes := strings.ReplaceAll(humanNotes, "\r\n", "\n")
	if nl == "\r\n" {
		normalizedNotes = strings.ReplaceAll(normalizedNotes, "\n", "\r\n")
	}
	normalizedNotes = strings.TrimSuffix(normalizedNotes, nl)

	var out bytes.Buffer
	if sIdx >= 0 && eIdx >= sIdx+len(startMarker) {
		afterStart := sIdx + len(startMarker)
		out.Write(raw[:bodyStart+afterStart])
		out.WriteString(nl)
		if normalizedNotes != "" {
			out.WriteString(normalizedNotes)
			out.WriteString(nl)
		}
		out.Write(body[eIdx:])
	} else if parsedBody := parseWorkflowBody(string(body)); parsedBody.humanHeadingFound && parsedBody.humanSectionStart >= 0 && parsedBody.humanSectionEnd >= parsedBody.humanSectionStart {
		// Workflow v3 `### 人工备注` section without markers: preserve heading and any
		// leading instruction HTML comment while replacing the note body cleanly.
		out.Write(raw[:bodyStart+parsedBody.humanSectionStart])
		if parsedBody.humanSectionStart > 0 && body[parsedBody.humanSectionStart-1] != '\n' {
			out.WriteString(nl)
		}
		commentBlock := leadingHTMLCommentBlock(string(body[parsedBody.humanSectionStart:parsedBody.humanSectionEnd]))
		if nl == "\r\n" {
			commentBlock = strings.ReplaceAll(commentBlock, "\n", "\r\n")
		}
		out.WriteString(nl)
		if commentBlock != "" {
			out.WriteString(commentBlock)
			out.WriteString(nl)
		}
		if normalizedNotes != "" {
			out.WriteString(normalizedNotes)
			out.WriteString(nl)
		}
		if parsedBody.humanSectionEnd < len(body) {
			out.WriteString(nl)
			out.Write(body[parsedBody.humanSectionEnd:])
		}
	} else {
		// Delimiters and heading both absent: append protected section without touching existing bytes.
		out.Write(raw)
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			out.WriteString(nl)
		}
		out.WriteString(nl)
		if existing.IsV3() {
			out.WriteString("### 人工备注")
			out.WriteString(nl)
			out.WriteString(nl)
			if normalizedNotes != "" {
				out.WriteString(normalizedNotes)
				out.WriteString(nl)
			}
		} else {
			out.WriteString("## 人工备注")
			out.WriteString(nl)
			out.WriteString(nl)
			out.WriteString(HumanNotesStartMarker)
			out.WriteString(nl)
			if normalizedNotes != "" {
				out.WriteString(normalizedNotes)
				out.WriteString(nl)
			}
			out.WriteString(HumanNotesEndMarker)
			out.WriteString(nl)
		}
	}

	nextBytes := out.Bytes()
	parsed, err := ParsePipelineNote(nextBytes, slug, vaultRelPath)
	if err != nil || parsed == nil {
		return nil, nil, fmt.Errorf("%w: updated note failed parse verification: %v", ErrInvalidPipelineNote, err)
	}
	return nextBytes, parsed, nil
}

// mutateFrontmatterYAML decodes frontmatter into a yaml.Node AST, runs fn on the
// root MappingNode, re-encodes only frontmatter, and splices raw[fmEnd:] (closing
// `---` and complete Markdown body including `## 人工备注`) byte-for-byte.
func mutateFrontmatterYAML(raw []byte, slug, vaultRelPath string, fn func(root *yaml.Node, existing *PipelineNote) error) ([]byte, *PipelineNote, error) {
	existing, err := ParsePipelineNote(raw, slug, vaultRelPath)
	if err != nil {
		return nil, nil, err
	}
	if existing == nil {
		return nil, nil, fmt.Errorf("%w: note is not type: pipeline", ErrInvalidPipelineNote)
	}
	fmStart, fmEnd, _, ok := splitFrontmatterWithBodyStart(raw)
	if !ok {
		return nil, nil, fmt.Errorf("%w: missing YAML frontmatter fences", ErrInvalidPipelineNote)
	}
	nl := detectNewline(raw)

	var doc yaml.Node
	if err := yaml.Unmarshal(raw[fmStart:fmEnd], &doc); err != nil {
		return nil, nil, fmt.Errorf("%w: YAML AST parse error: %v", ErrInvalidPipelineNote, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("%w: frontmatter must be a YAML mapping", ErrInvalidPipelineNote)
	}
	rootMap := doc.Content[0]

	if err := fn(rootMap, existing); err != nil {
		return nil, nil, err
	}

	var fmBuf bytes.Buffer
	enc := yaml.NewEncoder(&fmBuf)
	enc.SetIndent(2)
	if err := enc.Encode(rootMap); err != nil {
		return nil, nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, nil, err
	}
	fmOut := fmBuf.Bytes()
	if nl == "\r\n" {
		fmOut = bytes.ReplaceAll(fmOut, []byte("\n"), []byte("\r\n"))
	}

	var next bytes.Buffer
	next.Write(raw[:fmStart])
	next.Write(fmOut)
	// Preserve closing `---` and entire Markdown body (including ## 人工备注) byte-for-byte!
	next.Write(raw[fmEnd:])
	outBytes := next.Bytes()

	parsed, err := ParsePipelineNote(outBytes, slug, vaultRelPath)
	if err != nil || parsed == nil {
		return nil, nil, fmt.Errorf("%w: mutated pipeline frontmatter failed verification: %v", ErrInvalidPipelineNote, err)
	}
	return outBytes, parsed, nil
}

func yamlMapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func yamlMapSet(m *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = val
			return
		}
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, val)
}

func yamlMapDelete(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

func yamlScalarString(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

func yamlDoubleQuotedString(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: v}
}

func yamlScalarInt(v int) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprintf("%d", v)}
}

var v3DateOnlyRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func updateFrontmatterUpdated(root *yaml.Node, existing *PipelineNote, nowUTC time.Time) {
	if existing != nil && (existing.IsV3() || v3DateOnlyRe.MatchString(strings.TrimSpace(existing.Updated))) {
		val := nowUTC.UTC().Format("2006-01-02")
		if created := strings.TrimSpace(existing.Created); created != "" {
			if len(created) >= 10 && v3DateOnlyRe.MatchString(created[:10]) {
				if val < created[:10] {
					val = created[:10]
				}
			} else if val < created {
				val = created
			}
		}
		yamlMapSet(root, "updated", yamlScalarString(val))
		return
	}
	val := nowUTC.UTC().Format(time.RFC3339)
	if existing != nil {
		if created := strings.TrimSpace(existing.Created); created != "" {
			if parsedCreated, err := time.Parse(time.RFC3339, created); err == nil {
				if nowUTC.UTC().Before(parsedCreated) {
					val = parsedCreated.UTC().Format(time.RFC3339)
				}
			} else if v3DateOnlyRe.MatchString(created) && val[:10] < created {
				val = created + "T00:00:00Z"
			} else if val < created {
				val = created
			}
		}
	}
	yamlMapSet(root, "updated", yamlDoubleQuotedString(val))
}

func updateFrontmatterStatusTag(root *yaml.Node, nextStatus string) {
	tagsNode := yamlMapGet(root, "tags")
	if tagsNode == nil || tagsNode.Kind != yaml.SequenceNode {
		return
	}
	replaced := false
	for _, item := range tagsNode.Content {
		if item.Kind == yaml.ScalarNode && pipelineStatusTagRe.MatchString(strings.TrimSpace(item.Value)) {
			item.Value = "status/" + nextStatus
			replaced = true
		}
	}
	if !replaced {
		tagsNode.Content = append(tagsNode.Content, yamlScalarString("status/"+nextStatus))
	}
}

func appendBoundedTransition(root *yaml.Node, tr PipelineTransition) error {
	trNode := yamlMapGet(root, "transitions")
	if trNode == nil || trNode.Kind != yaml.SequenceNode {
		trNode = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		yamlMapSet(root, "transitions", trNode)
	}
	var itemNode yaml.Node
	if err := itemNode.Encode(tr); err != nil {
		return err
	}
	trNode.Content = append(trNode.Content, &itemNode)
	if len(trNode.Content) > maxTransitionsInNote {
		trNode.Content = trNode.Content[len(trNode.Content)-maxTransitionsInNote:]
	}
	return nil
}

// PatchSetSliceCertainty updates phases[phase_id].slices[slice_id].certainty ("uphill"|"downhill").
func PatchSetSliceCertainty(raw []byte, slug, vaultRelPath, phaseID, sliceID, certainty string, nowUTC time.Time) ([]byte, *PipelineNote, error) {
	phaseID = strings.TrimSpace(phaseID)
	sliceID = strings.TrimSpace(sliceID)
	certainty = strings.TrimSpace(certainty)
	if phaseID == "" || sliceID == "" {
		return nil, nil, fmt.Errorf("%w: phase_id and slice_id are required", ErrInvalidPipelineMutation)
	}
	if certainty != "uphill" && certainty != "downhill" {
		return nil, nil, fmt.Errorf("%w: certainty must be uphill or downhill, got %q", ErrInvalidPipelineMutation, certainty)
	}

	return mutateFrontmatterYAML(raw, slug, vaultRelPath, func(root *yaml.Node, existing *PipelineNote) error {
		if existing != nil && existing.IsV3() {
			return fmt.Errorf("%w: set_slice_certainty is not supported on Workflow v3 notes", ErrInvalidPipelineMutation)
		}
		phasesNode := yamlMapGet(root, "phases")
		if phasesNode == nil || phasesNode.Kind != yaml.SequenceNode {
			return fmt.Errorf("%w: phase %q not found", ErrSliceNotFound, phaseID)
		}
		var targetSlice *yaml.Node
		prevCertainty := ""
		for _, pNode := range phasesNode.Content {
			if pNode.Kind != yaml.MappingNode {
				continue
			}
			idNode := yamlMapGet(pNode, "id")
			if idNode == nil || strings.TrimSpace(idNode.Value) != phaseID {
				continue
			}
			slicesNode := yamlMapGet(pNode, "slices")
			if slicesNode == nil || slicesNode.Kind != yaml.SequenceNode {
				break
			}
			for _, sNode := range slicesNode.Content {
				if sNode.Kind != yaml.MappingNode {
					continue
				}
				sidNode := yamlMapGet(sNode, "id")
				if sidNode != nil && strings.TrimSpace(sidNode.Value) == sliceID {
					targetSlice = sNode
					if cNode := yamlMapGet(sNode, "certainty"); cNode != nil {
						prevCertainty = strings.TrimSpace(cNode.Value)
					}
					break
				}
			}
			break
		}
		if targetSlice == nil {
			return fmt.Errorf("%w: phase %q / slice %q not found", ErrSliceNotFound, phaseID, sliceID)
		}

		yamlMapSet(targetSlice, "certainty", yamlScalarString(certainty))
		updateFrontmatterUpdated(root, existing, nowUTC)
		return appendBoundedTransition(root, PipelineTransition{
			TS:      nowUTC.UTC().Format(time.RFC3339),
			Action:  "set_slice_certainty",
			Actor:   "human",
			PhaseID: phaseID,
			SliceID: sliceID,
			From:    prevCertainty,
			To:      certainty,
		})
	})
}

// ExternalWaitUpdate describes either entering/updating external_wait or resolving it.
type ExternalWaitUpdate struct {
	Resolve       bool
	Provider      string
	SubmissionRef string
	SubmittedAt   string
	ExpectedBy    string
	Outcome       string
	Note          string
}

// PatchUpdateExternalWait updates or resolves external_wait in frontmatter while preserving body bytes.
func PatchUpdateExternalWait(raw []byte, slug, vaultRelPath string, upd ExternalWaitUpdate, nowUTC time.Time) ([]byte, *PipelineNote, error) {
	if upd.Resolve {
		outcome := strings.TrimSpace(upd.Outcome)
		if outcome == "" {
			return nil, nil, fmt.Errorf("%w: outcome is required when resolve=true", ErrInvalidPipelineMutation)
		}
		return mutateFrontmatterYAML(raw, slug, vaultRelPath, func(root *yaml.Node, existing *PipelineNote) error {
			if existing != nil && existing.IsV3() {
				return fmt.Errorf("%w: update_external_wait is not supported on Workflow v3 notes", ErrInvalidPipelineMutation)
			}
			ewNode := yamlMapGet(root, "external_wait")
			if ewNode == nil || ewNode.Kind != yaml.MappingNode {
				return fmt.Errorf("%w: no active external_wait record to resolve", ErrInvalidPipelineMutation)
			}
			yamlMapSet(ewNode, "resolved_at", yamlDoubleQuotedString(nowUTC.UTC().Format(time.RFC3339)))
			yamlMapSet(ewNode, "outcome", yamlScalarString(outcome))
			if note := strings.TrimSpace(upd.Note); note != "" {
				yamlMapSet(ewNode, "note", yamlScalarString(note))
			}

			prevStatus := strings.TrimSpace(existing.Status)
			nextStatus := prevStatus
			if prevStatus == "external_wait" {
				nextStatus = "active"
				yamlMapSet(root, "status", yamlScalarString(nextStatus))
				updateFrontmatterStatusTag(root, nextStatus)
			}
			updateFrontmatterUpdated(root, existing, nowUTC)
			return appendBoundedTransition(root, PipelineTransition{
				TS:      nowUTC.UTC().Format(time.RFC3339),
				Action:  "resolve_external_wait",
				Actor:   "human",
				From:    prevStatus,
				To:      nextStatus,
				Verdict: outcome,
				Note:    strings.TrimSpace(upd.Note),
			})
		})
	}

	provider := strings.TrimSpace(upd.Provider)
	submittedAt := strings.TrimSpace(upd.SubmittedAt)
	expectedBy := strings.TrimSpace(upd.ExpectedBy)
	if provider == "" {
		return nil, nil, fmt.Errorf("%w: provider is required", ErrInvalidPipelineMutation)
	}
	subT, err := schedule.ParseRFC3339Strict(submittedAt, "submitted_at")
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidPipelineMutation, err)
	}
	if expectedBy != "" {
		expT, err := schedule.ParseRFC3339Strict(expectedBy, "expected_by")
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", ErrInvalidPipelineMutation, err)
		}
		if !expT.After(subT) {
			return nil, nil, fmt.Errorf("%w: expected_by must be after submitted_at", ErrInvalidPipelineMutation)
		}
	}

	return mutateFrontmatterYAML(raw, slug, vaultRelPath, func(root *yaml.Node, existing *PipelineNote) error {
		if existing != nil && existing.IsV3() {
			return fmt.Errorf("%w: update_external_wait is not supported on Workflow v3 notes", ErrInvalidPipelineMutation)
		}
		ewNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		yamlMapSet(ewNode, "provider", yamlScalarString(provider))
		if ref := strings.TrimSpace(upd.SubmissionRef); ref != "" {
			yamlMapSet(ewNode, "submission_ref", yamlScalarString(ref))
		}
		yamlMapSet(ewNode, "submitted_at", yamlDoubleQuotedString(submittedAt))
		if expectedBy != "" {
			yamlMapSet(ewNode, "expected_by", yamlDoubleQuotedString(expectedBy))
		}
		if note := strings.TrimSpace(upd.Note); note != "" {
			yamlMapSet(ewNode, "note", yamlScalarString(note))
		}
		yamlMapSet(root, "external_wait", ewNode)

		prevStatus := strings.TrimSpace(existing.Status)
		if prevStatus != "completed" && prevStatus != "aborted" && prevStatus != "archived" {
			yamlMapSet(root, "status", yamlScalarString("external_wait"))
			updateFrontmatterStatusTag(root, "external_wait")
		}
		updateFrontmatterUpdated(root, existing, nowUTC)
		return appendBoundedTransition(root, PipelineTransition{
			TS:     nowUTC.UTC().Format(time.RFC3339),
			Action: "enter_external_wait",
			Actor:  "human",
			From:   prevStatus,
			To:     "external_wait",
			Note:   provider,
		})
	})
}

// PatchRecordRewoundResolution records a resolve_code_rewound action in frontmatter
// (updating baseline and transitions on v2 notes; refreshing only updated on v3 notes
// since checkpoints.tsv and rewound-ack.json hold state) while preserving body bytes.
func PatchRecordRewoundResolution(raw []byte, slug, vaultRelPath, mode string, cp *CheckpointRow, nowUTC time.Time) ([]byte, *PipelineNote, error) {
	return mutateFrontmatterYAML(raw, slug, vaultRelPath, func(root *yaml.Node, existing *PipelineNote) error {
		updateFrontmatterUpdated(root, existing, nowUTC)
		if existing != nil && existing.IsV3() {
			return nil
		}
		var cpSeq *int
		if cp != nil {
			baseNode := yamlMapGet(root, "baseline")
			if baseNode == nil || baseNode.Kind != yaml.MappingNode {
				baseNode = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				yamlMapSet(root, "baseline", baseNode)
			}
			yamlMapSet(baseNode, "last_checkpoint_seq", yamlScalarInt(cp.Seq))
			yamlMapSet(baseNode, "last_code_sha", yamlScalarString(cp.CodeSHA))
			yamlMapSet(baseNode, "last_vault_sha", yamlScalarString(cp.VaultSHA))
			seqCopy := cp.Seq
			cpSeq = &seqCopy
		}
		return appendBoundedTransition(root, PipelineTransition{
			TS:            nowUTC.UTC().Format(time.RFC3339),
			Action:        "resolve_code_rewound",
			Actor:         "human",
			Note:          mode,
			CheckpointSeq: cpSeq,
		})
	})
}
