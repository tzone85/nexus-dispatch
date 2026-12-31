package engine

import (
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"github.com/tzone85/nexus-dispatch/internal/config"
	"github.com/tzone85/nexus-dispatch/internal/metrics"
	"github.com/tzone85/nexus-dispatch/internal/state"
)

// ReportStatus classifies the overall delivery outcome for a client report.
type ReportStatus string

const (
	// ReportStatusDone indicates all stories merged with no escalations or retries.
	ReportStatusDone ReportStatus = "DONE"
	// ReportStatusDoneWithConcerns indicates delivery completed but with escalations or retries.
	ReportStatusDoneWithConcerns ReportStatus = "DONE_WITH_CONCERNS"
	// ReportStatusBlocked indicates one or more stories are blocked or paused.
	ReportStatusBlocked ReportStatus = "BLOCKED"
	// ReportStatusNeedsContext indicates the requirement is still in progress.
	ReportStatusNeedsContext ReportStatus = "NEEDS_CONTEXT"
)

// ReportData is the fully assembled delivery report for a single requirement.
// It is a value type — all fields are populated by ReportBuilder.Build and
// no method mutates an existing ReportData.
type ReportData struct {
	RequirementID string
	Title         string
	Description   string
	RepoPath      string
	ReqStatus     string
	Status        ReportStatus
	GeneratedAt   time.Time

	Stories []ReportStory
	Effort  Estimate

	// Timeline is an ordered list of significant events for narrative display.
	Timeline []TimelineEntry

	// AgentStats summarises work done by each agent role.
	AgentStats []AgentStat

	// LLMUsage breaks token and cost usage down by story and model.
	LLMUsage []StoryLLMUsage
}

// ReportStory holds per-story delivery data for the report.
type ReportStory struct {
	ID              string
	Title           string
	Status          string
	Complexity      int
	PRUrl           string
	PRNumber        int
	Wave            int
	EscalationCount int
	RetryCount      int
	Duration        time.Duration
	EscalationTier  int
}

// TimelineEntry is a single significant event in the delivery timeline.
type TimelineEntry struct {
	Timestamp   time.Time
	EventType   string
	StoryID     string
	Description string
}

// AgentStat summarises work performed by a given agent role.
type AgentStat struct {
	AgentID       string
	StoriesWorked int
	Escalations   int
}

// StoryLLMUsage summarises token usage and estimated cost for one story/model
// pair. StoryID is "(pipeline)" for requirement-level calls without a story.
type StoryLLMUsage struct {
	StoryID   string
	Model     string
	Calls     int
	TokensIn  int
	TokensOut int
	Cost      float64
	Currency  string
}

// ReportBuilder assembles ReportData from the event and projection stores.
type ReportBuilder struct {
	es  state.EventStore
	ps  *state.SQLiteStore
	cfg config.Config
}

// NewReportBuilder creates a ReportBuilder wired to the given stores and config.
// ps must be *state.SQLiteStore (not the interface) because ListRequirementsFiltered
// is not on the ProjectionStore interface.
func NewReportBuilder(es state.EventStore, ps *state.SQLiteStore, cfg config.Config) *ReportBuilder {
	return &ReportBuilder{es: es, ps: ps, cfg: cfg}
}

// Build assembles a complete ReportData for the given requirement ID.
// It returns an error if the requirement is not found or if a store query fails.
func (rb *ReportBuilder) Build(reqID string) (ReportData, error) {
	req, err := rb.ps.GetRequirement(reqID)
	if err != nil {
		return ReportData{}, fmt.Errorf("get requirement %s: %w", reqID, err)
	}

	stories, err := rb.ps.ListStories(state.StoryFilter{ReqID: reqID})
	if err != nil {
		return ReportData{}, fmt.Errorf("list stories for %s: %w", reqID, err)
	}

	allEvents, err := rb.es.List(state.EventFilter{})
	if err != nil {
		return ReportData{}, fmt.Errorf("list events: %w", err)
	}

	// Single-pass aggregation of per-story escalations and retries.
	storyIDSet := make(map[string]string, len(stories))
	for _, s := range stories {
		storyIDSet[s.ID] = s.Title
	}
	escalationsByStory := make(map[string]int, len(stories))
	retriesByStory := make(map[string]int, len(stories))
	for _, evt := range allEvents {
		if _, owned := storyIDSet[evt.StoryID]; !owned {
			continue
		}
		switch evt.Type {
		case state.EventStoryEscalated:
			escalationsByStory[evt.StoryID]++
		case state.EventStoryReviewFailed, state.EventStoryQAFailed:
			retriesByStory[evt.StoryID]++
		}
	}

	reportStories := rb.buildStoriesFromCounts(stories, escalationsByStory, retriesByStory)
	metricEntries := rb.readMetricEntries()
	effort := rb.buildEffortFromMetrics(reqID, stories, metricEntries)
	timeline := rb.buildTimelineFromEvents(reqID, storyIDSet, allEvents)
	agentStats := rb.buildAgentStatsFromCounts(stories, escalationsByStory)
	llmUsage := rb.buildLLMUsageFromMetrics(reqID, metricEntries)

	status := rb.classifyStatus(req, reportStories)

	return ReportData{
		RequirementID: req.ID,
		Title:         req.Title,
		Description:   req.Description,
		RepoPath:      req.RepoPath,
		ReqStatus:     req.Status,
		Status:        status,
		GeneratedAt:   time.Now().UTC(),
		Stories:       reportStories,
		Effort:        effort,
		Timeline:      timeline,
		AgentStats:    agentStats,
		LLMUsage:      llmUsage,
	}, nil
}

// buildStoriesFromCounts converts state.Story slice into []ReportStory using
// pre-aggregated escalation and retry counts.
func (rb *ReportBuilder) buildStoriesFromCounts(stories []state.Story, escalations, retries map[string]int) []ReportStory {
	result := make([]ReportStory, 0, len(stories))
	for _, s := range stories {
		result = append(result, ReportStory{
			ID:              s.ID,
			Title:           s.Title,
			Status:          s.Status,
			Complexity:      s.Complexity,
			PRUrl:           s.PRUrl,
			PRNumber:        s.PRNumber,
			Wave:            s.Wave,
			EscalationCount: escalations[s.ID],
			RetryCount:      retries[s.ID],
			Duration:        rb.storyDuration(s),
			EscalationTier:  s.EscalationTier,
		})
	}
	return result
}

// storyDuration computes elapsed time from story creation to merge.
// Returns 0 if the story is not yet merged or timestamps are unavailable.
func (rb *ReportBuilder) storyDuration(s state.Story) time.Duration {
	if s.MergedAt.IsZero() || s.CreatedAt.IsZero() {
		return 0
	}
	d := s.MergedAt.Sub(s.CreatedAt)
	if d < 0 {
		return 0
	}
	return d
}

// buildEffortFromMetrics maps the stories to StoryEstimate values and calls
// CalculateCostWithTokens using actual token usage from the pre-loaded metrics.
func (rb *ReportBuilder) buildEffortFromMetrics(reqID string, stories []state.Story, entries []metrics.MetricEntry) Estimate {
	estimates := make([]StoryEstimate, 0, len(stories))
	for _, s := range stories {
		estimates = append(estimates, StoryEstimate{
			Title:      s.Title,
			Complexity: s.Complexity,
			Role:       s.AgentID,
		})
	}

	inputTokens, outputTokens := sumTokenUsageEntries(entries, reqID)
	return CalculateCostWithTokens(estimates, rb.cfg.Billing, 0, inputTokens, outputTokens)
}

func (rb *ReportBuilder) sumTokenUsage(reqID string) (inputTokens, outputTokens int) {
	return sumTokenUsageEntries(rb.readMetricEntries(), reqID)
}

func sumTokenUsageEntries(entries []metrics.MetricEntry, reqID string) (inputTokens, outputTokens int) {
	for _, e := range entries {
		if e.ReqID != "" && e.ReqID != reqID {
			continue
		}
		inputTokens += e.TokensIn
		outputTokens += e.TokensOut
	}
	return inputTokens, outputTokens
}

func (rb *ReportBuilder) readMetricEntries() []metrics.MetricEntry {
	stateDir := rb.cfg.Workspace.StateDir
	if stateDir == "" {
		return nil
	}
	// Expand ~ manually since report may run without CLI helpers.
	metricsPath := filepath.Join(stateDir, "metrics.jsonl")
	recorder := metrics.NewRecorder(metricsPath)
	entries, err := recorder.ReadAll()
	if err != nil || len(entries) == 0 {
		return nil
	}
	return entries
}

func (rb *ReportBuilder) buildLLMUsageFromMetrics(reqID string, entries []metrics.MetricEntry) []StoryLLMUsage {
	if len(entries) == 0 {
		return nil
	}

	type usageKey struct {
		storyID string
		model   string
	}
	byKey := make(map[usageKey]*StoryLLMUsage)
	for _, e := range entries {
		if e.ReqID != "" && e.ReqID != reqID {
			continue
		}
		storyID := e.StoryID
		if storyID == "" {
			storyID = "(pipeline)"
		}
		k := usageKey{storyID: storyID, model: e.Model}
		usage := byKey[k]
		if usage == nil {
			usage = &StoryLLMUsage{StoryID: storyID, Model: e.Model, Currency: rb.cfg.Billing.Currency}
			byKey[k] = usage
		}
		usage.Calls++
		usage.TokensIn += e.TokensIn
		usage.TokensOut += e.TokensOut
	}

	result := make([]StoryLLMUsage, 0, len(byKey))
	for _, usage := range byKey {
		usage.Cost = rb.llmCostForModel(usage.Model, usage.TokensIn, usage.TokensOut)
		result = append(result, *usage)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].StoryID == result[j].StoryID {
			return result[i].Model < result[j].Model
		}
		return result[i].StoryID < result[j].StoryID
	})
	return result
}

func (rb *ReportBuilder) llmCostForModel(model string, inputTokens, outputTokens int) float64 {
	if rb.cfg.Billing.LLMCosts.Mode != "per_token" {
		return 0
	}
	if rate, ok := rb.cfg.Billing.LLMCosts.Rates[model]; ok {
		return float64(inputTokens)/1000.0*rate.InputPer1K + float64(outputTokens)/1000.0*rate.OutputPer1K
	}
	return CalculateLLMCost(rb.cfg.Billing, inputTokens, outputTokens)
}

// buildTimelineFromEvents builds an ordered list of significant delivery events
// in a single pass over the pre-fetched event stream.
func (rb *ReportBuilder) buildTimelineFromEvents(reqID string, storyIDSet map[string]string, events []state.Event) []TimelineEntry {
	var entries []TimelineEntry

	for _, evt := range events {
		switch evt.Type {
		case state.EventReqSubmitted, state.EventReqPlanned, state.EventReqCompleted, state.EventReqPaused:
			payload := state.DecodePayload(evt.Payload)
			if id, _ := payload["id"].(string); id == reqID {
				entries = append(entries, TimelineEntry{
					Timestamp:   evt.Timestamp,
					EventType:   string(evt.Type),
					Description: rb.describeReqEvent(evt.Type),
				})
			}
		case state.EventStoryMerged, state.EventStoryEscalated, state.EventStoryPRCreated, state.EventStoryReviewFailed, state.EventStoryQAFailed:
			if storyTitle, owned := storyIDSet[evt.StoryID]; owned {
				entries = append(entries, TimelineEntry{
					Timestamp:   evt.Timestamp,
					EventType:   string(evt.Type),
					StoryID:     evt.StoryID,
					Description: rb.describeStoryEvent(evt.Type, storyTitle),
				})
			}
		}
	}

	sortTimelineEntries(entries)
	return entries
}

// buildAgentStatsFromCounts aggregates per-agent work across all stories using
// pre-aggregated escalation counts.
func (rb *ReportBuilder) buildAgentStatsFromCounts(stories []state.Story, escalations map[string]int) []AgentStat {
	statsMap := make(map[string]*AgentStat)

	for _, s := range stories {
		if s.AgentID == "" {
			continue
		}
		stat, ok := statsMap[s.AgentID]
		if !ok {
			stat = &AgentStat{AgentID: s.AgentID}
			statsMap[s.AgentID] = stat
		}
		stat.StoriesWorked++
		stat.Escalations += escalations[s.ID]
	}

	result := make([]AgentStat, 0, len(statsMap))
	for _, stat := range statsMap {
		result = append(result, *stat)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].AgentID < result[j].AgentID })
	return result
}

// classifyStatus determines the overall delivery status for the report.
// Logic:
//   - BLOCKED if any story is paused or blocked
//   - DONE if req is completed and no escalations/retries across any story
//   - DONE_WITH_CONCERNS if req is completed but stories had escalations or retries
//   - NEEDS_CONTEXT otherwise (in-progress or unknown)
func (rb *ReportBuilder) classifyStatus(req state.Requirement, stories []ReportStory) ReportStatus {
	for _, s := range stories {
		if s.Status == "paused" || s.Status == "blocked" {
			return ReportStatusBlocked
		}
	}

	if req.Status == "completed" {
		for _, s := range stories {
			if s.EscalationCount > 0 || s.RetryCount > 0 {
				return ReportStatusDoneWithConcerns
			}
		}
		return ReportStatusDone
	}

	return ReportStatusNeedsContext
}

// describeReqEvent returns a human-readable description for a requirement event.
func (rb *ReportBuilder) describeReqEvent(evtType state.EventType) string {
	switch evtType {
	case state.EventReqSubmitted:
		return "Requirement submitted"
	case state.EventReqPlanned:
		return "Stories planned"
	case state.EventReqCompleted:
		return "Requirement completed"
	case state.EventReqPaused:
		return "Requirement paused"
	default:
		return string(evtType)
	}
}

// describeStoryEvent returns a human-readable description for a story event.
func (rb *ReportBuilder) describeStoryEvent(evtType state.EventType, storyTitle string) string {
	switch evtType {
	case state.EventStoryMerged:
		return fmt.Sprintf("Story merged: %s", storyTitle)
	case state.EventStoryEscalated:
		return fmt.Sprintf("Story escalated: %s", storyTitle)
	case state.EventStoryPRCreated:
		return fmt.Sprintf("PR created: %s", storyTitle)
	case state.EventStoryReviewFailed:
		return fmt.Sprintf("Review failed: %s", storyTitle)
	case state.EventStoryQAFailed:
		return fmt.Sprintf("QA failed: %s", storyTitle)
	default:
		return fmt.Sprintf("%s: %s", evtType, storyTitle)
	}
}

// sortTimelineEntries sorts entries in-place by timestamp ascending.
func sortTimelineEntries(entries []TimelineEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].Timestamp.Before(entries[j].Timestamp)
	})
}
