// Package state keeps each project's task state in <project>/.smc/state.db.
package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// Task states.
const (
	New          = "new"
	Planning     = "planning"      // write or fix the plan
	PlanReview   = "plan_review"   // AI reviews the plan
	PlanApproval = "plan_approval" // waits for me
	PlanApproved = "plan_approved" // waits for its blockers to merge
	Coding       = "coding"        // write or fix the code
	Checks       = "checks"        // tests and lint
	CodeReview   = "code_review"   // AI reviews the PR
	CodeApproval = "code_approval" // waits for me
	Merging      = "merging"
	Done         = "done"
	NeedsMe      = "needs_me" // stuck; Reason says why
	Cancelled    = "cancelled"
)

// Task is the runtime state of one task. Stored as JSON, so fields can be
// added without migrations.
type Task struct {
	ID    string `json:"id"`
	State string `json:"state"`

	Reason    string `json:"reason,omitempty"`     // why it needs me
	StuckFrom string `json:"stuck_from,omitempty"` // state to go back to on retry

	NeedsMeAt time.Time `json:"needs_me_at,omitzero"` // last reached a gate or got stuck

	Branch   string `json:"branch,omitempty"`
	Worktree string `json:"worktree,omitempty"`

	PlanSession string `json:"plan_session,omitempty"`
	PlanVersion int    `json:"plan_version,omitempty"`
	PlanRounds  int    `json:"plan_rounds,omitempty"` // AI plan review declines in a row

	// What the current plan was made from; a change makes it stale.
	TaskHash     string         `json:"task_hash,omitempty"`
	BlockerPlans map[string]int `json:"blocker_plans,omitempty"` // blocker id → its plan version
	Jira         *JiraIssue     `json:"jira,omitempty"`          // the copy every step uses; only planning sets it

	CodeSession string `json:"code_session,omitempty"`
	CodeRounds  int    `json:"code_rounds,omitempty"` // check failures + AI code review declines in a row

	Feedback          string `json:"feedback,omitempty"`            // input for the next fix
	FeedbackFromHuman bool   `json:"feedback_from_human,omitempty"` // it overrides the step's default rules

	// Everything I asked for when declining; later steps and reviews must honor it.
	HumanPlanNotes []string `json:"human_plan_notes,omitempty"`
	HumanCodeNotes []string `json:"human_code_notes,omitempty"`

	ConflictTries int `json:"conflict_tries,omitempty"` // AI conflict resolutions since my last approval

	PRNumber int       `json:"pr_number,omitempty"`
	PRURL    string    `json:"pr_url,omitempty"`
	ReadyAt  time.Time `json:"ready_at,omitzero"` // PR marked ready; my comments after this are feedback
}

// PlanIsApproved is true once I (or auto) approved the plan, including when
// the task got stuck later.
func (t *Task) PlanIsApproved() bool {
	st := t.State
	if st == NeedsMe {
		st = t.StuckFrom
	}
	switch st {
	case PlanApproved, Coding, Checks, CodeReview, CodeApproval, Merging, Done:
		return true
	}
	return false
}

// JiraIssue is a saved copy of a Jira issue.
type JiraIssue struct {
	Key         string    `json:"key"` // as in the task file, even if Jira moved the issue
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	Status      string    `json:"status,omitempty"`
	URL         string    `json:"url,omitempty"`
	ReadAt      time.Time `json:"read_at"`
}

// JiraCheck is the latest look at a task's Jira issue. It is stored apart
// from Task, which a running step overwrites as a whole.
type JiraCheck struct {
	Key       string     `json:"key"`
	At        time.Time  `json:"-"`               // when the read started; zero = check again now
	Issue     *JiraIssue `json:"issue,omitempty"` // last good read of Key
	Err       string     `json:"err,omitempty"`   // why the latest read failed
	Temporary bool       `json:"temporary,omitempty"`
}

// Run is one AI step run, for logs and reports.
type Run struct {
	TaskID       string
	Step         string
	SessionID    string
	Subtype      string
	IsError      bool
	CostUSD      float64
	Turns        int
	InputTokens  int
	OutputTokens int
	DurationMS   int64
	LogPath      string
	StartedAt    time.Time
}

// Event is something that happened to a task.
type Event struct {
	At     time.Time
	Kind   string
	Detail string
}

// Decision is my answer at a gate.
type Decision struct {
	TaskID  string
	Gate    string // PlanApproval or CodeApproval
	Approve bool
	Message string
}

// Wait is a time a step could not go on (no free slot, usage limit).
type Wait struct {
	Why        string
	Start, End time.Time // zero End = still waiting, or smc died while waiting
}

// Process is one run of smc on the project.
type Process struct {
	ID          int64
	Start, Seen time.Time // Seen is kept fresh while it runs
}

type Store struct {
	// OnChange, if set, is called after a change a page could show. Set it
	// before use. The process heartbeat doesn't count.
	OnChange func()

	db *sql.DB
}

// changed calls OnChange unless the write failed, and returns err.
func (s *Store) changed(err error) error {
	if err == nil && s.OnChange != nil {
		s.OnChange()
	}
	return err
}

const schema = `
CREATE TABLE IF NOT EXISTS tasks (id TEXT PRIMARY KEY, data TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS runs (
	id INTEGER PRIMARY KEY, task_id TEXT, step TEXT, session_id TEXT, subtype TEXT, is_error INTEGER,
	cost_usd REAL, turns INTEGER, input_tokens INTEGER, output_tokens INTEGER, duration_ms INTEGER,
	log_path TEXT, started_at TEXT);
CREATE TABLE IF NOT EXISTS events (id INTEGER PRIMARY KEY, task_id TEXT, at TEXT, kind TEXT, detail TEXT);
CREATE TABLE IF NOT EXISTS decisions (task_id TEXT, gate TEXT, approve INTEGER, message TEXT, at TEXT,
	PRIMARY KEY (task_id, gate));
CREATE TABLE IF NOT EXISTS jira_checks (task_id TEXT PRIMARY KEY, at INTEGER NOT NULL,
	reset_at INTEGER NOT NULL DEFAULT 0, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS waits (id INTEGER PRIMARY KEY, task_id TEXT, why TEXT, started_at TEXT, ended_at TEXT);
CREATE TABLE IF NOT EXISTS processes (id INTEGER PRIMARY KEY, started_at TEXT, seen_at TEXT);
`

// Open opens (and creates) the store. Safe to use from two processes at once
// (the runner and an approve command).
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Get returns the task state, or a fresh New task if it was never seen.
func (s *Store) Get(id string) (*Task, error) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM tasks WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return &Task{ID: id, State: New}, nil
	}
	if err != nil {
		return nil, err
	}
	t := &Task{}
	return t, json.Unmarshal([]byte(data), t)
}

// Put saves the task state.
func (s *Store) Put(t *Task) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO tasks (id, data, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		t.ID, string(b), now())
	return s.changed(err)
}

// List returns all known task states.
func (s *Store) List() ([]*Task, error) {
	rows, err := s.db.Query(`SELECT data FROM tasks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		t := &Task{}
		if err := json.Unmarshal([]byte(data), t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) AddRun(r Run) error {
	_, err := s.db.Exec(`INSERT INTO runs (task_id, step, session_id, subtype, is_error, cost_usd, turns,
		input_tokens, output_tokens, duration_ms, log_path, started_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.TaskID, r.Step, r.SessionID, r.Subtype, r.IsError, r.CostUSD, r.Turns,
		r.InputTokens, r.OutputTokens, r.DurationMS, r.LogPath, r.StartedAt.UTC().Format(time.RFC3339))
	return s.changed(err)
}

// Runs returns a task's runs, oldest first.
func (s *Store) Runs(taskID string) ([]Run, error) {
	rows, err := s.db.Query(`SELECT task_id, step, session_id, subtype, is_error, cost_usd, turns,
		input_tokens, output_tokens, duration_ms, log_path, started_at FROM runs WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var started string
		if err := rows.Scan(&r.TaskID, &r.Step, &r.SessionID, &r.Subtype, &r.IsError, &r.CostUSD, &r.Turns,
			&r.InputTokens, &r.OutputTokens, &r.DurationMS, &r.LogPath, &started); err != nil {
			return nil, err
		}
		r.StartedAt, _ = time.Parse(time.RFC3339, started)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Event records something that happened to a task.
func (s *Store) Event(taskID, kind, detail string) error {
	_, err := s.db.Exec(`INSERT INTO events (task_id, at, kind, detail) VALUES (?,?,?,?)`, taskID, now(), kind, detail)
	return s.changed(err)
}

// Decide records my decision at a gate, replacing an earlier one.
func (s *Store) Decide(d Decision) error {
	_, err := s.db.Exec(`INSERT INTO decisions (task_id, gate, approve, message, at) VALUES (?,?,?,?,?)
		ON CONFLICT(task_id, gate) DO UPDATE SET approve = excluded.approve, message = excluded.message, at = excluded.at`,
		d.TaskID, d.Gate, d.Approve, d.Message, now())
	return s.changed(err)
}

// HasDecision reports whether a decision waits at the gate, without taking it.
func (s *Store) HasDecision(taskID, gate string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM decisions WHERE task_id = ? AND gate = ?`, taskID, gate).Scan(&n)
	return n > 0, err
}

// Events returns the task's latest events, newest first.
func (s *Store) Events(taskID string, limit int) ([]Event, error) {
	return s.events(`SELECT at, kind, detail FROM events WHERE task_id = ? ORDER BY id DESC LIMIT ?`, taskID, limit)
}

// AllEvents returns every event of the task, oldest first.
func (s *Store) AllEvents(taskID string) ([]Event, error) {
	return s.events(`SELECT at, kind, detail FROM events WHERE task_id = ? ORDER BY id`, taskID)
}

func (s *Store) events(query string, args ...any) ([]Event, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at string
		if err := rows.Scan(&at, &e.Kind, &e.Detail); err != nil {
			return nil, err
		}
		e.At, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// TakeDecision returns and deletes my decision at a gate, if there is one.
func (s *Store) TakeDecision(taskID, gate string) (*Decision, error) {
	d := &Decision{TaskID: taskID, Gate: gate}
	err := s.db.QueryRow(`DELETE FROM decisions WHERE task_id = ? AND gate = ? RETURNING approve, message`,
		taskID, gate).Scan(&d.Approve, &d.Message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, s.changed(err)
}

// JiraCheck returns the latest look at the task's Jira issue, or an empty one.
func (s *Store) JiraCheck(taskID string) (*JiraCheck, error) {
	c := &JiraCheck{}
	var at int64
	var data string
	err := s.db.QueryRow(`SELECT at, data FROM jira_checks WHERE task_id = ?`, taskID).Scan(&at, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if at != 0 {
		c.At = time.Unix(0, at)
	}
	return c, json.Unmarshal([]byte(data), c)
}

// PutJiraCheck saves a look at the issue, unless a newer one is stored or the
// read started before the last reset.
func (s *Store) PutJiraCheck(taskID string, c *JiraCheck) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO jira_checks (task_id, at, data) VALUES (?,?,?)
		ON CONFLICT(task_id) DO UPDATE SET at = excluded.at, data = excluded.data
		WHERE excluded.at >= jira_checks.at AND excluded.at >= jira_checks.reset_at`,
		taskID, c.At.UnixNano(), string(b))
	return err
}

// ResetJiraCheck forgets the error and makes the next check due now. A read
// that started before now can't bring the old error back.
func (s *Store) ResetJiraCheck(taskID string, now time.Time) error {
	_, err := s.db.Exec(`UPDATE jira_checks SET at = 0, reset_at = ?, data = json_remove(data, '$.err', '$.temporary')
		WHERE task_id = ?`, now.UnixNano(), taskID)
	return err
}

// StartWait records that a task started waiting and returns the wait's id.
func (s *Store) StartWait(taskID, why string, at time.Time) (int64, error) {
	id, err := s.insert(`INSERT INTO waits (task_id, why, started_at) VALUES (?,?,?)`, taskID, why, stamp(at))
	return id, s.changed(err)
}

// EndWait records that the wait is over.
func (s *Store) EndWait(id int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE waits SET ended_at = ? WHERE id = ?`, stamp(at), id)
	return s.changed(err)
}

// DropWait forgets a wait too short to matter.
func (s *Store) DropWait(id int64) error {
	_, err := s.db.Exec(`DELETE FROM waits WHERE id = ?`, id)
	return s.changed(err)
}

// Waits returns a task's waits, oldest first.
func (s *Store) Waits(taskID string) ([]Wait, error) {
	rows, err := s.db.Query(`SELECT why, started_at, COALESCE(ended_at, '') FROM waits WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Wait
	for rows.Next() {
		var w Wait
		var start, end string
		if err := rows.Scan(&w.Why, &start, &end); err != nil {
			return nil, err
		}
		w.Start, _ = time.Parse(time.RFC3339Nano, start)
		w.End, _ = time.Parse(time.RFC3339Nano, end) // stays zero while open
		out = append(out, w)
	}
	return out, rows.Err()
}

// StartProcess records that smc started running the project and returns the
// process's id.
func (s *Store) StartProcess(at time.Time) (int64, error) {
	return s.insert(`INSERT INTO processes (started_at, seen_at) VALUES (?,?)`, stamp(at), stamp(at))
}

// SeenProcess records that the process was still running at the given time.
func (s *Store) SeenProcess(id int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE processes SET seen_at = ? WHERE id = ?`, stamp(at), id)
	return err
}

// Processes returns every run of smc on the project, oldest first.
func (s *Store) Processes() ([]Process, error) {
	rows, err := s.db.Query(`SELECT id, started_at, seen_at FROM processes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Process
	for rows.Next() {
		var p Process
		var start, seen string
		if err := rows.Scan(&p.ID, &start, &seen); err != nil {
			return nil, err
		}
		p.Start, _ = time.Parse(time.RFC3339Nano, start)
		p.Seen, _ = time.Parse(time.RFC3339Nano, seen)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) insert(query string, args ...any) (int64, error) {
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func now() string { return stamp(time.Now()) }

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
