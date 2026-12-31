package state

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/oklog/ulid/v2"
)

// sqlExecer abstracts *sql.DB and *sql.Tx so projection handlers can run either
// inside a single-event transaction or batched inside RebuildFrom's transaction.
type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// initSQL is the schema migration applied on store creation.
// This mirrors migrations/001_init.sql kept in the repository root for
// external tooling (e.g. CLI migration commands).
const initSQL = `
CREATE TABLE IF NOT EXISTS requirements (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    description TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS stories (
    id TEXT PRIMARY KEY,
    req_id TEXT NOT NULL,
    title TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    acceptance_criteria TEXT NOT NULL DEFAULT '',
    complexity INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'draft',
    agent_id TEXT NOT NULL DEFAULT '',
    branch TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS agents (
    id TEXT PRIMARY KEY,
    type TEXT NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    runtime TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'idle',
    current_story_id TEXT NOT NULL DEFAULT '',
    session_name TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS story_deps (
    story_id TEXT NOT NULL,
    depends_on_id TEXT NOT NULL,
    PRIMARY KEY (story_id, depends_on_id)
);

CREATE TABLE IF NOT EXISTS escalations (
    id TEXT PRIMARY KEY,
    story_id TEXT NOT NULL DEFAULT '',
    from_agent TEXT NOT NULL,
    reason TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    resolution TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    resolved_at TIMESTAMP
);

CREATE TABLE IF NOT EXISTS agent_scores (
    id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    story_id TEXT NOT NULL,
    quality INTEGER NOT NULL DEFAULT 0,
    reliability INTEGER NOT NULL DEFAULT 0,
    duration_s INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS story_databases (
    story_id          TEXT NOT NULL,
    db_id             TEXT NOT NULL,
    db_name           TEXT NOT NULL,
    provider          TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL,
    template          TEXT NOT NULL DEFAULT '',
    conn_string_hash  TEXT NOT NULL DEFAULT '',
    error             TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    deleted_at        TIMESTAMP,
    duration_seconds  REAL DEFAULT 0,
    bytes_used        INTEGER DEFAULT 0,
    PRIMARY KEY (story_id, db_id)
);
CREATE INDEX IF NOT EXISTS idx_story_databases_status ON story_databases(status);
CREATE INDEX IF NOT EXISTS idx_stories_req_id ON stories(req_id, created_at);
CREATE INDEX IF NOT EXISTS idx_stories_status ON stories(status, created_at);
CREATE INDEX IF NOT EXISTS idx_agents_status ON agents(status);
CREATE INDEX IF NOT EXISTS idx_agents_current_story_id ON agents(current_story_id);
CREATE INDEX IF NOT EXISTS idx_agents_session_name ON agents(session_name);
CREATE INDEX IF NOT EXISTS idx_escalations_created_at ON escalations(created_at);

-- projection_meta tracks how far the projection has been reconciled with the
-- event log. applied_event_count is bumped on every successful Project; on
-- open, loadStores compares it against the event-log length and rebuilds the
-- projection when it has fallen behind (the Append-ok / Project-failed desync
-- that engine.emitEventOrLog documents).
CREATE TABLE IF NOT EXISTS projection_meta (
    key   TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);
INSERT OR IGNORE INTO projection_meta (key, value) VALUES ('applied_event_count', 0);
`

// appliedCountKey is the projection_meta row holding the number of events the
// projection has successfully applied.
const appliedCountKey = "applied_event_count"

// SQLiteStore implements ProjectionStore using SQLite.
//
// H6: SQLite serializes writes at the file-lock level. Without an
// application-level mutex, concurrent goroutines all calling Project() can
// trigger SQLITE_BUSY storms. We attach a sync.RWMutex and additionally
// open the connection with WAL journaling and a generous busy timeout so
// reads aren't starved during heavy event projection.
type SQLiteStore struct {
	db *sql.DB
	// loggedUnknown remembers the event types this process has already
	// reported as unprojectable, so a downgrade logs one line per type rather
	// than one per event. Guarded by mu, like every other write here.
	loggedUnknown map[EventType]bool
	mu            sync.RWMutex
}

// NewSQLiteStore opens a SQLite database and applies the schema migration.
func NewSQLiteStore(dsn string) (*SQLiteStore, error) {
	// Append connection params if not already specified by caller.
	connStr := dsn
	if !strings.Contains(connStr, "?") {
		connStr += "?_journal=WAL&_busy_timeout=5000&_fk=1"
	}
	db, err := sql.Open("sqlite3", connStr)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	if _, err := db.Exec(initSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply migration: %w", err)
	}

	// Migrate existing databases: add acceptance_criteria column if missing.
	_, _ = db.Exec(`ALTER TABLE stories ADD COLUMN acceptance_criteria TEXT NOT NULL DEFAULT ''`)

	// Migrate existing databases: add owned_files and wave_hint columns if missing.
	_, _ = db.Exec(`ALTER TABLE stories ADD COLUMN owned_files TEXT NOT NULL DEFAULT '[]'`)
	_, _ = db.Exec(`ALTER TABLE stories ADD COLUMN wave_hint TEXT NOT NULL DEFAULT 'parallel'`)

	// Migrate existing databases: add repo_path column to requirements if missing.
	_, _ = db.Exec(`ALTER TABLE requirements ADD COLUMN repo_path TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_requirements_repo_path ON requirements(repo_path)`)

	// Migrate existing databases: add wave and pr_number columns if missing.
	_, _ = db.Exec(`ALTER TABLE stories ADD COLUMN wave INTEGER NOT NULL DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE stories ADD COLUMN pr_number INTEGER NOT NULL DEFAULT 0`)

	// Migrate existing databases: add escalation columns if missing.
	escalationMigrations := []string{
		"ALTER TABLE stories ADD COLUMN escalation_tier INTEGER DEFAULT 0",
		"ALTER TABLE stories ADD COLUMN split_depth INTEGER DEFAULT 0",
		"ALTER TABLE escalations ADD COLUMN from_tier INTEGER DEFAULT 0",
		"ALTER TABLE escalations ADD COLUMN to_tier INTEGER DEFAULT 0",
	}
	for _, m := range escalationMigrations {
		_, _ = db.Exec(m) // errors ignored for idempotency
	}

	// Migrate: add classification columns to requirements
	_, _ = db.Exec(`ALTER TABLE requirements ADD COLUMN req_type TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE requirements ADD COLUMN is_existing BOOLEAN NOT NULL DEFAULT 0`)
	_, _ = db.Exec(`ALTER TABLE requirements ADD COLUMN investigation_report_json TEXT NOT NULL DEFAULT ''`)

	// Migrate: add merged_at column to stories
	_, _ = db.Exec(`ALTER TABLE stories ADD COLUMN merged_at TIMESTAMP`)

	return &SQLiteStore{db: db}, nil
}

// Close closes the underlying database connection.
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

// projectionTables lists every table materialized purely from the event log.
// RebuildFrom truncates these before replaying; they must all be reconstructable
// from Project alone. (projection_meta is excluded — it is the watermark itself
// and is reset explicitly.)
var projectionTables = []string{
	"story_databases",
	"agent_scores",
	"escalations",
	"story_deps",
	"agents",
	"stories",
	"requirements",
}

// AppliedEventCount returns how many events the projection has successfully
// applied (the reconciliation watermark). loadStores compares this against the
// event-log length to decide whether a rebuild is needed.
func (s *SQLiteStore) AppliedEventCount() (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	err := s.db.QueryRow(
		`SELECT value FROM projection_meta WHERE key = ?`, appliedCountKey,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("read applied_event_count: %w", err)
	}
	return n, nil
}

// AckDirectWrite advances the watermark by n to account for events that were
// appended to the log and reconciled into the projection by a direct write
// rather than by Project (the archive command being the sole such path). Without
// this the projection would look permanently behind the log and rebuild on
// every open, discarding the direct write.
func (s *SQLiteStore) AckDirectWrite(n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE projection_meta SET value = value + ? WHERE key = ?`, n, appliedCountKey,
	)
	return err
}

// RebuildFrom truncates the projection tables and replays every event from the
// event store back through Project inside a single atomic SQLite transaction,
// restoring the materialized state to a faithful function of the durable event
// log. Running the full truncate + replay + watermark update in one transaction
// both eliminates per-event fsync overhead (100x+ faster) and guarantees that
// cancellation or a mid-replay error rolls back cleanly instead of leaving
// half-rebuilt tables behind.
func (s *SQLiteStore) RebuildFrom(ctx context.Context, es EventStore) error {
	events, err := es.List(EventFilter{})
	if err != nil {
		return fmt.Errorf("rebuild: list events: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("rebuild: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, table := range projectionTables {
		if _, err := tx.Exec("DELETE FROM " + table); err != nil {
			return fmt.Errorf("rebuild: truncate %s: %w", table, err)
		}
	}

	for _, evt := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.projectWithExec(tx, evt); err != nil {
			if !errors.Is(err, errUnprojected) {
				return fmt.Errorf("rebuild: project %s (%s): %w", evt.Type, evt.ID, err)
			}
			s.logUnknownLocked(evt)
		}
	}

	if _, err := tx.Exec(
		`UPDATE projection_meta SET value = ? WHERE key = ?`, len(events), appliedCountKey,
	); err != nil {
		return fmt.Errorf("rebuild: set watermark: %w", err)
	}

	return tx.Commit()
}

// Project applies a domain event to the projection tables, updating the
// materialized state accordingly. The projection write(s) and reconciliation
// watermark increment execute inside a single transaction so a partial write
// or mid-step failure cannot desync the watermark from the tables.
func (s *SQLiteStore) Project(evt Event) error {
	// H6: serialize all writes through a single mutex. SQLite's own locking
	// produces SQLITE_BUSY under contention; this avoids those errors and
	// the noisy retry loops they trigger.
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("project begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.projectWithExec(tx, evt); err != nil {
		if !errors.Is(err, errUnprojected) {
			return err
		}
		s.logUnknownLocked(evt)
	}
	// Advance the watermark only after the projection write succeeded. A
	// failed Project rolls back the transaction and leaves the watermark
	// behind the event-log length, which RebuildFrom keys off on next open.
	if _, err := tx.Exec(
		`UPDATE projection_meta SET value = value + 1 WHERE key = ?`,
		appliedCountKey,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// logUnknownLocked records an unknown event type once per process so a
// downgrade against a newer log emits one diagnostic line per type instead of
// flooding stderr on every event or rebuild. Caller must hold s.mu.
func (s *SQLiteStore) logUnknownLocked(evt Event) {
	if !s.loggedUnknown[evt.Type] {
		if s.loggedUnknown == nil {
			s.loggedUnknown = map[EventType]bool{}
		}
		s.loggedUnknown[evt.Type] = true
		log.Printf("[projection] ignoring unknown event type %q (%q): event log is newer than this binary?", string(evt.Type), evt.ID)
	}
}

// projectLocked routes a single event to its projection handler against s.db.
// The caller must hold s.mu. Kept as a thin wrapper over projectWithExec for
// direct unit tests.
func (s *SQLiteStore) projectLocked(evt Event) error {
	return s.projectWithExec(s.db, evt)
}

// projectWithExec routes a single event to its projection handler using ex.
// The caller must hold s.mu.
func (s *SQLiteStore) projectWithExec(ex sqlExecer, evt Event) error {
	payload := s.decodePayload(evt)

	switch evt.Type {
	case EventReqSubmitted:
		return s.projectReqSubmitted(ex, evt, payload)
	case EventReqAnalyzed:
		return s.updateReqStatus(ex, payload, "analyzed")
	case EventReqPlanned:
		return s.updateReqStatus(ex, payload, "planned")
	case EventReqPaused:
		return s.updateReqStatus(ex, payload, "paused")
	case EventReqResumed:
		return s.updateReqStatus(ex, payload, "planned")
	case EventReqCompleted:
		return s.updateReqStatus(ex, payload, "completed")

	case EventReqBlocked:
		return s.updateReqStatus(ex, payload, "blocked")

	case EventReqClassified:
		reqID, _ := payload["req_id"].(string)
		reqType, _ := payload["req_type"].(string)
		isExisting, _ := payload["is_existing"].(bool)
		isExistingInt := 0
		if isExisting {
			isExistingInt = 1
		}
		_, err := ex.Exec(`UPDATE requirements SET req_type = ?, is_existing = ? WHERE id = ?`, reqType, isExistingInt, reqID)
		return err

	case EventInvestigationCompleted:
		reqID, _ := payload["req_id"].(string)
		reportJSON, _ := payload["report"].(string)
		_, err := ex.Exec(`UPDATE requirements SET investigation_report_json = ? WHERE id = ?`, reportJSON, reqID)
		return err

	case EventReqPendingReview:
		return s.updateReqStatus(ex, payload, "pending_review")
	case EventReqRejected:
		return s.updateReqStatus(ex, payload, "rejected")

	case EventStoryCreated:
		return s.projectStoryCreated(ex, evt, payload)
	case EventAgentSpawned:
		return s.projectAgentSpawned(ex, evt, payload)
	case EventAgentTerminated:
		return s.projectAgentStatus(ex, evt, payload, "terminated")
	case EventAgentStuck:
		return s.projectAgentStatus(ex, evt, payload, "stuck")
	case EventAgentResumed:
		return s.projectAgentStatus(ex, evt, payload, "active")
	case EventStoryEstimated:
		return s.updateStoryStatus(ex, evt.StoryID, "estimated")
	case EventStoryAssigned:
		return s.projectStoryAssigned(ex, evt.StoryID, payload)
	case EventStoryStarted:
		return s.projectStoryStarted(ex, evt.StoryID, payload)
	case EventStoryProgress:
		return nil // progress events are informational only
	case EventStoryCompleted:
		return s.updateStoryStatus(ex, evt.StoryID, "review")
	case EventStoryReviewRequested:
		return s.updateStoryStatus(ex, evt.StoryID, "review")
	case EventStoryReviewPassed:
		return s.updateStoryStatus(ex, evt.StoryID, "qa")
	case EventStoryReviewFailed:
		return s.updateStoryStatus(ex, evt.StoryID, "draft")
	case EventStoryQAStarted:
		return s.updateStoryStatus(ex, evt.StoryID, "qa")
	case EventStoryQAPassed:
		return s.updateStoryStatus(ex, evt.StoryID, "pr_submitted")
	case EventStoryQAFailed:
		return s.updateStoryStatus(ex, evt.StoryID, "draft")
	case EventStorySecurityPassed, EventStorySecurityFailed:
		// Informational: the security gate's pass/fail is recorded in the event
		// log; pausing on failure is handled by the pipeline (REQ_PAUSED).
		return nil
	case EventSecurityScanCompleted, EventSecurityRuleLearned:
		// Informational: standalone scan results + knowledge-base growth are
		// recorded in the event log; no projection state to mutate.
		return nil
	case EventStoryPRCreated:
		return s.projectStoryPRCreated(ex, evt.StoryID, payload)
	case EventStoryMerged:
		return s.projectStoryMerged(ex, evt)

	case EventStoryMergeReady:
		return s.updateStoryStatus(ex, evt.StoryID, "merge_ready")
	case EventStoryRecovery:
		newStatus, _ := payload["new_status"].(string)
		if newStatus != "" {
			return s.updateStoryStatus(ex, evt.StoryID, newStatus)
		}
		return nil

	case EventStoryEscalated:
		return s.projectStoryEscalated(ex, evt, payload)
	case EventStoryRewritten:
		return s.projectStoryRewritten(ex, evt.StoryID, payload)
	case EventStorySplit:
		return s.updateStoryStatus(ex, evt.StoryID, "split")

	case EventStoryReset:
		return s.updateStoryStatus(ex, evt.StoryID, "draft")

	case EventStoryDBCreated:
		return s.projectStoryDBCreated(ex, evt, payload)
	case EventStoryDBFailed:
		return s.projectStoryDBFailed(ex, evt, payload)
	case EventStoryDBDeleted:
		return s.projectStoryDBDeleted(ex, evt, payload)

	case EventStoryConflictBinary, EventStoryConflictBinaryRemoved, EventStoryConflictEscalated:
		// Conflict resolution events are informational; they are read from the
		// event log for diagnostics but require no projection change.
		return nil

	case EventStoryIntegrationFailed:
		// Integration build failures are persisted in the event log for diagnostics.
		// No projection change needed — the story status is already "merged".
		return nil

	case EventReqPlanningStarted:
		// Planning heartbeat — informational only, no projection change.
		return nil

	case EventBranchDeleted, EventGCCompleted, EventWorktreePruned:
		// Reaper events: informational, no projection change. Listed here so
		// a reader of this switch sees that nxd gc projects them on purpose
		// (to advance the watermark) rather than by falling through default.
		return nil

	case EventReqBudgetWarning, EventReqBudgetExceeded, EventRecoveryCompleted, EventReqEstimated,
		EventAgentCheckpoint, EventSupervisorCheck, EventSupervisorReprioritize, EventSupervisorDriftDetected,
		EventControllerAnalysis, EventControllerAction, EventControllerStuckDetected, EventUserDirective,
		EventDirectiveAcked, EventHumanReviewNeeded, EventStageCompleted,
		EventStorySplitFailed, EventPipelineStalled:
		// Recorded in the log for diagnostics, metrics and the dashboard
		// timeline; nothing in the projection tables represents them. Listed
		// so TestProjectLocked_EveryKnownTypeHasACase keeps this switch
		// exhaustive: a new event type must choose a projection or be added
		// here on purpose.
		return nil

	default:
		// An event type this switch does not know. Project ignores it for
		// forward compatibility (an older binary reading a newer log); the
		// exhaustiveness test makes sure no type defined in events.go relies
		// on that.
		return errUnprojected
	}
}

// errUnprojected is projectLocked's answer for an event type it has no case
// for. Project treats it as a no-op; the exhaustiveness test treats it as a
// failure.
var errUnprojected = errors.New("event type has no projection case")

// GetRequirement returns a single requirement by ID.
func (s *SQLiteStore) GetRequirement(id string) (Requirement, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var req Requirement
	err := s.db.QueryRow(
		`SELECT id, title, description, status, repo_path, created_at FROM requirements WHERE id = ?`,
		id,
	).Scan(&req.ID, &req.Title, &req.Description, &req.Status, &req.RepoPath, &req.CreatedAt)
	if err != nil {
		return Requirement{}, fmt.Errorf("get requirement %s: %w", id, err)
	}
	return req, nil
}

// GetStory returns a single story by ID.
func (s *SQLiteStore) GetStory(id string) (Story, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var story Story
	var ownedFilesJSON string
	var mergedAt sql.NullTime
	err := s.db.QueryRow(
		`SELECT id, req_id, title, description, acceptance_criteria, complexity, status, agent_id, branch, pr_url, pr_number, owned_files, wave_hint, wave, escalation_tier, split_depth, created_at, merged_at
		 FROM stories WHERE id = ?`,
		id,
	).Scan(
		&story.ID, &story.ReqID, &story.Title, &story.Description,
		&story.AcceptanceCriteria, &story.Complexity, &story.Status, &story.AgentID, &story.Branch,
		&story.PRUrl, &story.PRNumber, &ownedFilesJSON, &story.WaveHint, &story.Wave,
		&story.EscalationTier, &story.SplitDepth, &story.CreatedAt, &mergedAt,
	)
	if err != nil {
		return Story{}, fmt.Errorf("get story %s: %w", id, err)
	}
	if mergedAt.Valid {
		story.MergedAt = mergedAt.Time
	}
	if ownedFilesJSON != "" {
		_ = json.Unmarshal([]byte(ownedFilesJSON), &story.OwnedFiles)
	}
	if story.OwnedFiles == nil {
		story.OwnedFiles = []string{}
	}
	return story, nil
}

// ListStories returns stories matching the given filter.
func (s *SQLiteStore) ListStories(filter StoryFilter) ([]Story, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	query := `SELECT id, req_id, title, description, acceptance_criteria, complexity, status, agent_id, branch, pr_url, pr_number, owned_files, wave_hint, wave, escalation_tier, split_depth, created_at, merged_at FROM stories`
	var conditions []string
	var args []any

	if filter.Status != "" {
		conditions = append(conditions, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.ReqID != "" {
		conditions = append(conditions, "req_id = ?")
		args = append(args, filter.ReqID)
	}

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY created_at ASC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list stories: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var stories []Story
	for rows.Next() {
		var story Story
		var ownedFilesJSON string
		var mergedAt sql.NullTime
		if err := rows.Scan(
			&story.ID, &story.ReqID, &story.Title, &story.Description,
			&story.AcceptanceCriteria, &story.Complexity, &story.Status, &story.AgentID, &story.Branch,
			&story.PRUrl, &story.PRNumber, &ownedFilesJSON, &story.WaveHint, &story.Wave,
			&story.EscalationTier, &story.SplitDepth, &story.CreatedAt, &mergedAt,
		); err != nil {
			return nil, fmt.Errorf("scan story: %w", err)
		}
		if mergedAt.Valid {
			story.MergedAt = mergedAt.Time
		}
		if ownedFilesJSON != "" {
			_ = json.Unmarshal([]byte(ownedFilesJSON), &story.OwnedFiles)
		}
		if story.OwnedFiles == nil {
			story.OwnedFiles = []string{}
		}
		stories = append(stories, story)
	}
	return stories, rows.Err()
}

// ListRequirements returns all requirements ordered by creation time.
func (s *SQLiteStore) ListRequirements() ([]Requirement, error) {
	return s.ListRequirementsFiltered(ReqFilter{})
}

// ListRequirementsFiltered returns requirements matching the given filter,
// ordered by creation time.
func (s *SQLiteStore) ListRequirementsFiltered(filter ReqFilter) ([]Requirement, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	query := `SELECT id, title, description, status, repo_path, created_at FROM requirements`
	var conditions []string
	var args []any

	if filter.RepoPath != "" {
		conditions = append(conditions, "repo_path = ?")
		args = append(args, filter.RepoPath)
	}
	if filter.ExcludeArchived {
		conditions = append(conditions, "status != 'archived'")
	}

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY created_at ASC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list requirements: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var reqs []Requirement
	for rows.Next() {
		var req Requirement
		if err := rows.Scan(&req.ID, &req.Title, &req.Description, &req.Status, &req.RepoPath, &req.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan requirement: %w", err)
		}
		reqs = append(reqs, req)
	}
	return reqs, rows.Err()
}

// AgentFilter specifies criteria for filtering agents.
type AgentFilter struct {
	Status string
}

// ListAgents returns agents matching the given filter, ordered by creation time.
func (s *SQLiteStore) ListAgents(filter AgentFilter) ([]Agent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	query := `SELECT id, type, model, runtime, status, current_story_id, session_name, created_at FROM agents`
	var args []any

	if filter.Status != "" {
		query += " WHERE status = ?"
		args = append(args, filter.Status)
	}
	query += " ORDER BY created_at ASC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}
	defer rows.Close()

	var agents []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(
			&a.ID, &a.Type, &a.Model, &a.Runtime,
			&a.Status, &a.CurrentStoryID, &a.SessionName, &a.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan agent: %w", err)
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

// Escalation represents a recorded escalation between agent roles.
type Escalation struct {
	ID         string
	StoryID    string
	FromAgent  string
	Reason     string
	Status     string
	Resolution string
	FromTier   int
	ToTier     int
	CreatedAt  string
}

// ListEscalations returns all escalations ordered by creation time descending.
func (s *SQLiteStore) ListEscalations() ([]Escalation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(
		`SELECT id, story_id, from_agent, reason, status, resolution, from_tier, to_tier, created_at
		 FROM escalations ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list escalations: %w", err)
	}
	defer rows.Close()

	var escalations []Escalation
	for rows.Next() {
		var e Escalation
		if err := rows.Scan(
			&e.ID, &e.StoryID, &e.FromAgent, &e.Reason,
			&e.Status, &e.Resolution, &e.FromTier, &e.ToTier, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan escalation: %w", err)
		}
		escalations = append(escalations, e)
	}
	return escalations, rows.Err()
}

// StoryDep represents a dependency edge between stories.
type StoryDep struct {
	StoryID     string
	DependsOnID string
}

// ListStoryDeps returns all dependency edges for stories belonging to the given requirement.
func (s *SQLiteStore) ListStoryDeps(reqID string) ([]StoryDep, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(
		`SELECT sd.story_id, sd.depends_on_id
		 FROM story_deps sd
		 JOIN stories s ON sd.story_id = s.id
		 WHERE s.req_id = ?`, reqID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var deps []StoryDep
	for rows.Next() {
		var d StoryDep
		if err := rows.Scan(&d.StoryID, &d.DependsOnID); err != nil {
			return nil, err
		}
		deps = append(deps, d)
	}
	return deps, rows.Err()
}

// ListStoryDatabases returns rows from the story_databases projection
// matching the given filter, ordered by created_at descending so dashboards
// surface the most recent lifecycle events first.
func (s *SQLiteStore) ListStoryDatabases(filter StoryDBFilter) ([]StoryDatabase, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `SELECT story_id, db_id, db_name, provider, status, template,
	                 error, created_at, deleted_at, duration_seconds, bytes_used
	          FROM story_databases`
	var conditions []string
	var args []any
	if filter.StoryID != "" {
		conditions = append(conditions, "story_id = ?")
		args = append(args, filter.StoryID)
	}
	if filter.Status != "" {
		conditions = append(conditions, "status = ?")
		args = append(args, filter.Status)
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY created_at DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list story_databases: %w", err)
	}
	defer rows.Close()

	var out []StoryDatabase
	for rows.Next() {
		var r StoryDatabase
		var deletedAt sql.NullTime
		if err := rows.Scan(
			&r.StoryID, &r.DBID, &r.DBName, &r.Provider, &r.Status, &r.Template,
			&r.Error, &r.CreatedAt, &deletedAt, &r.DurationSeconds, &r.BytesUsed,
		); err != nil {
			return nil, fmt.Errorf("scan story_database: %w", err)
		}
		if deletedAt.Valid {
			r.DeletedAt = deletedAt.Time
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- private helpers ---

func (s *SQLiteStore) decodePayload(evt Event) map[string]any {
	if evt.Payload == nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(evt.Payload, &m); err != nil {
		return map[string]any{}
	}
	return m
}

func eventTimestampOrNow(ts time.Time) time.Time {
	if !ts.IsZero() {
		return ts.UTC()
	}
	return time.Now().UTC()
}

func (s *SQLiteStore) projectReqSubmitted(ex sqlExecer, evt Event, payload map[string]any) error {
	ts := eventTimestampOrNow(evt.Timestamp)
	_, err := ex.Exec(
		`INSERT INTO requirements (id, title, description, status, repo_path, created_at, updated_at) VALUES (?, ?, ?, 'pending', ?, ?, ?)`,
		payloadStr(payload, "id"),
		payloadStr(payload, "title"),
		payloadStr(payload, "description"),
		payloadStr(payload, "repo_path"),
		ts,
		ts,
	)
	return err
}

func (s *SQLiteStore) updateReqStatus(ex sqlExecer, payload map[string]any, status string) error {
	id := payloadStr(payload, "id")
	_, err := ex.Exec(
		`UPDATE requirements SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		status, id,
	)
	return err
}

func (s *SQLiteStore) projectStoryCreated(ex sqlExecer, evt Event, payload map[string]any) error {
	complexity := payloadInt(payload, "complexity")
	storyID := payloadStr(payload, "id")

	ownedFilesJSON := "[]"
	if of, ok := payload["owned_files"]; ok {
		if b, err := json.Marshal(of); err == nil {
			ownedFilesJSON = string(b)
		}
	}

	waveHint := payloadStr(payload, "wave_hint")
	if waveHint == "" {
		waveHint = "parallel"
	}

	splitDepth := payloadInt(payload, "split_depth")
	ts := eventTimestampOrNow(evt.Timestamp)

	_, err := ex.Exec(
		`INSERT INTO stories (id, req_id, title, description, acceptance_criteria, complexity, status, owned_files, wave_hint, split_depth, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, 'draft', ?, ?, ?, ?, ?)`,
		storyID,
		payloadStr(payload, "req_id"),
		payloadStr(payload, "title"),
		payloadStr(payload, "description"),
		payloadStr(payload, "acceptance_criteria"),
		complexity,
		ownedFilesJSON,
		waveHint,
		splitDepth,
		ts,
		ts,
	)
	if err != nil {
		return err
	}

	// Populate story_deps table
	if deps, ok := payload["depends_on"]; ok {
		if depSlice, ok := deps.([]any); ok {
			for _, dep := range depSlice {
				if depStr, ok := dep.(string); ok && depStr != "" {
					_, err := ex.Exec(
						`INSERT OR IGNORE INTO story_deps (story_id, depends_on_id) VALUES (?, ?)`,
						storyID, depStr,
					)
					if err != nil {
						return fmt.Errorf("insert story dep %s -> %s: %w", storyID, depStr, err)
					}
				}
			}
		}
	}
	return nil
}

func (s *SQLiteStore) projectStoryAssigned(ex sqlExecer, storyID string, payload map[string]any) error {
	agentID := payloadStr(payload, "agent_id")
	wave := payloadInt(payload, "wave")
	_, err := ex.Exec(
		`UPDATE stories SET status = 'assigned', agent_id = ?, wave = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		agentID, wave, storyID,
	)
	return err
}

func (s *SQLiteStore) projectStoryPRCreated(ex sqlExecer, storyID string, payload map[string]any) error {
	prNumber := payloadInt(payload, "pr_number")
	prURL := payloadStr(payload, "pr_url")
	_, err := ex.Exec(
		`UPDATE stories SET status = 'pr_submitted', pr_url = ?, pr_number = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		prURL, prNumber, storyID,
	)
	return err
}

func (s *SQLiteStore) projectStoryMerged(ex sqlExecer, evt Event) error {
	_, err := ex.Exec(
		`UPDATE stories SET status = 'merged', merged_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		evt.Timestamp, evt.StoryID,
	)
	return err
}

func (s *SQLiteStore) updateStoryStatus(ex sqlExecer, storyID, status string) error {
	_, err := ex.Exec(
		`UPDATE stories SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		status, storyID,
	)
	return err
}

// projectStoryStarted marks a story in_progress and persists the branch
// carried in the STORY_STARTED payload. STORY_STARTED is the earliest event
// that carries the assigned branch (STORY_ASSIGNED does not), and the branch
// column feeds every CLI command that loads a story from the projection
// (nxd merge/review/gc/archive/status). An empty payload branch (older
// events on replay) never clobbers an already-set one; a non-empty branch
// from a re-dispatch overwrites it.
func (s *SQLiteStore) projectStoryStarted(ex sqlExecer, storyID string, payload map[string]any) error {
	branch := payloadStr(payload, "branch")
	_, err := ex.Exec(
		`UPDATE stories SET status = 'in_progress', branch = COALESCE(NULLIF(?, ''), branch), updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		branch, storyID,
	)
	if err != nil {
		return fmt.Errorf("project story started %s: %w", storyID, err)
	}
	return nil
}

// BackfillAcceptanceCriteria updates stories that have an empty
// acceptance_criteria by extracting it from STORY_CREATED events.
// This handles databases created before the column was added.
func (s *SQLiteStore) BackfillAcceptanceCriteria(events []Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	for _, evt := range events {
		if evt.Type != EventStoryCreated || evt.Payload == nil {
			continue
		}
		payload := s.decodePayload(evt)
		ac := payloadStr(payload, "acceptance_criteria")
		storyID := payloadStr(payload, "id")
		if ac != "" && storyID != "" {
			_, _ = tx.Exec(
				`UPDATE stories SET acceptance_criteria = ? WHERE id = ? AND acceptance_criteria = ''`,
				ac, storyID,
			)
		}
	}
	_ = tx.Commit()
}

// projectAgentSpawned records a dispatched agent in the agents table from an
// AGENT_SPAWNED event. Without this the table stays empty in production and
// every consumer of ListAgents (`nxd agents`, the dashboard agents panel, and
// crash recovery's session→story map) sees nothing. Idempotent so projection
// replay is safe.
func (s *SQLiteStore) projectAgentSpawned(ex sqlExecer, evt Event, payload map[string]any) error {
	role := payloadStr(payload, "role")
	sessionName := payloadStr(payload, "session_name")
	_, err := ex.Exec(
		`INSERT INTO agents (id, type, status, current_story_id, session_name)
		 VALUES (?, ?, 'idle', ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		     type = excluded.type,
		     current_story_id = excluded.current_story_id,
		     session_name = excluded.session_name,
		     updated_at = CURRENT_TIMESTAMP`,
		evt.AgentID, role, evt.StoryID, sessionName,
	)
	if err != nil {
		return fmt.Errorf("project agent spawned: %w", err)
	}
	return nil
}

// projectAgentStatus reflects an agent lifecycle transition (AGENT_TERMINATED /
// AGENT_STUCK / AGENT_RESUMED) onto the agents table's status column. Without
// this the column is frozen at 'idle' from projectAgentSpawned forever, so
// `nxd agents --status {active,stuck,terminated}` returns nothing and the
// dashboard shows killed agents as live.
//
// The emitting sites disagree on which field identifies the agent, so we key
// off whatever is present, most specific first:
//   - StoryID set   → the controller cancelled the agent working a story
//     (AgentID carries the actor "controller", not the target).
//   - AgentID set    → the dashboard killed a specific agent by id.
//   - otherwise      → the watchdog's AGENT_STUCK carries only the tmux
//     session name in its payload.
func (s *SQLiteStore) projectAgentStatus(ex sqlExecer, evt Event, payload map[string]any, status string) error {
	// A terminated agent also clears current_story_id so crash recovery's
	// session→story map (buildSessionStoryMap) drops the dead session instead
	// of trying to reconcile an already-killed tmux session.
	setClause := `status = ?, updated_at = CURRENT_TIMESTAMP`
	if status == "terminated" {
		setClause = `status = ?, current_story_id = '', updated_at = CURRENT_TIMESTAMP`
	}
	var query, key string
	switch {
	case evt.StoryID != "":
		query = `UPDATE agents SET ` + setClause + ` WHERE current_story_id = ?`
		key = evt.StoryID
	case evt.AgentID != "":
		query = `UPDATE agents SET ` + setClause + ` WHERE id = ?`
		key = evt.AgentID
	default:
		key = payloadStr(payload, "session_name")
		if key == "" {
			return nil // no identifier to key on — nothing to project
		}
		query = `UPDATE agents SET ` + setClause + ` WHERE session_name = ?`
	}
	if _, err := ex.Exec(query, status, key); err != nil {
		return fmt.Errorf("project agent status %q: %w", status, err)
	}
	return nil
}

// InsertAgent inserts an agent record directly into the agents table.
// Convenience for tests and direct seeding; live runs populate the table via
// the AGENT_SPAWNED projection (projectAgentSpawned).
func (s *SQLiteStore) InsertAgent(id, agentType, model, runtime, sessionName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT OR IGNORE INTO agents (id, type, model, runtime, status, session_name) VALUES (?, ?, ?, ?, 'idle', ?)`,
		id, agentType, model, runtime, sessionName,
	)
	return err
}

// ArchiveRequirement sets a requirement's status to "archived".
func (s *SQLiteStore) ArchiveRequirement(reqID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE requirements SET status = 'archived', updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		reqID,
	)
	return err
}

// ArchiveStoriesByReq sets all stories for a given requirement to "archived".
func (s *SQLiteStore) ArchiveStoriesByReq(reqID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE stories SET status = 'archived', updated_at = CURRENT_TIMESTAMP WHERE req_id = ?`,
		reqID,
	)
	return err
}

func (s *SQLiteStore) projectStoryEscalated(ex sqlExecer, evt Event, payload map[string]any) error {
	fromTier := payloadInt(payload, "from_tier")
	toTier := payloadInt(payload, "to_tier")
	reason := payloadStr(payload, "reason")

	if _, err := ex.Exec(
		`UPDATE stories SET escalation_tier = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		toTier, evt.StoryID,
	); err != nil {
		return fmt.Errorf("update story escalation_tier: %w", err)
	}

	// Derive the escalation ID deterministically from the event ID so
	// RebuildFrom produces the exact same primary keys as incremental Project.
	escID := evt.ID
	if escID == "" {
		escID = ulid.MustNew(ulid.Timestamp(evt.Timestamp), rand.Reader).String()
	} else {
		escID = "esc-" + escID
	}
	_, err := ex.Exec(
		`INSERT INTO escalations (id, story_id, from_agent, reason, status, from_tier, to_tier, created_at)
		 VALUES (?, ?, ?, ?, 'pending', ?, ?, ?)`,
		escID, evt.StoryID, evt.AgentID, reason, fromTier, toTier, evt.Timestamp,
	)
	return err
}

func (s *SQLiteStore) projectStoryRewritten(ex sqlExecer, storyID string, payload map[string]any) error {
	changes := payloadMap(payload, "changes")

	// Propagate field-update errors rather than silently dropping them — a
	// failed UPDATE here means the rewrite only partially applied, and the
	// caller must know so it doesn't treat the story as successfully rewritten.
	if title, ok := changes["title"].(string); ok && title != "" {
		if _, err := ex.Exec(`UPDATE stories SET title = ? WHERE id = ?`, title, storyID); err != nil {
			return fmt.Errorf("rewrite title: %w", err)
		}
	}
	if desc, ok := changes["description"].(string); ok && desc != "" {
		if _, err := ex.Exec(`UPDATE stories SET description = ? WHERE id = ?`, desc, storyID); err != nil {
			return fmt.Errorf("rewrite description: %w", err)
		}
	}
	if ac, ok := changes["acceptance_criteria"].(string); ok && ac != "" {
		if _, err := ex.Exec(`UPDATE stories SET acceptance_criteria = ? WHERE id = ?`, ac, storyID); err != nil {
			return fmt.Errorf("rewrite acceptance_criteria: %w", err)
		}
	}
	if complexity, ok := changes["complexity"]; ok {
		cval, valid := 0, false
		switch c := complexity.(type) {
		case float64:
			cval, valid = int(c), true
		case int:
			cval, valid = c, true
		}
		if valid {
			if _, err := ex.Exec(`UPDATE stories SET complexity = ? WHERE id = ?`, cval, storyID); err != nil {
				return fmt.Errorf("rewrite complexity: %w", err)
			}
		}
	}

	_, err := ex.Exec(
		`UPDATE stories SET escalation_tier = 0, status = 'draft', updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		storyID,
	)
	return err
}

// --- payload extraction helpers ---

func payloadStr(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func payloadInt(m map[string]any, key string) int {
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}

func payloadFloat(m map[string]any, key string) float64 {
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	default:
		return 0
	}
}

func payloadMap(m map[string]any, key string) map[string]any {
	v, ok := m[key]
	if !ok {
		return map[string]any{}
	}
	sub, ok := v.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return sub
}

func (s *SQLiteStore) projectStoryDBCreated(ex sqlExecer, evt Event, payload map[string]any) error {
	_, err := ex.Exec(
		`INSERT OR REPLACE INTO story_databases
		 (story_id, db_id, db_name, provider, status, template, conn_string_hash, created_at)
		 VALUES (?, ?, ?, ?, 'created', ?, ?, ?)`,
		evt.StoryID,
		payloadStr(payload, "db_id"),
		payloadStr(payload, "db_name"),
		payloadStr(payload, "provider"),
		payloadStr(payload, "template"),
		payloadStr(payload, "conn_string_hash"),
		evt.Timestamp,
	)
	return err
}

func (s *SQLiteStore) projectStoryDBFailed(ex sqlExecer, evt Event, payload map[string]any) error {
	_, err := ex.Exec(
		`INSERT OR REPLACE INTO story_databases
		 (story_id, db_id, db_name, provider, status, error, created_at)
		 VALUES (?, ?, ?, ?, 'failed', ?, ?)`,
		evt.StoryID,
		payloadStr(payload, "db_id"),
		payloadStr(payload, "db_name"),
		payloadStr(payload, "provider"),
		payloadStr(payload, "error"),
		evt.Timestamp,
	)
	return err
}

func (s *SQLiteStore) projectStoryDBDeleted(ex sqlExecer, evt Event, payload map[string]any) error {
	status := payloadStr(payload, "status")
	if status == "" {
		status = "deleted"
	}
	dur := payloadFloat(payload, "duration_seconds")
	bytes := payloadInt(payload, "bytes_used")
	_, err := ex.Exec(
		`UPDATE story_databases
		 SET status = ?, deleted_at = ?, duration_seconds = ?, bytes_used = ?
		 WHERE story_id = ? AND db_id = ?`,
		status, evt.Timestamp, dur, bytes,
		evt.StoryID, payloadStr(payload, "db_id"),
	)
	return err
}
