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
	Human        = "human" // a human task whose turn it is; waits for me to mark it done
	Done         = "done"
	NeedsMe      = "needs_me" // stuck; Reason says why
	Cancelled    = "cancelled"
)

// Milestones that move the linked Jira issue, in order.
const (
	StageCoding = 1 // coding started
	StageReview = 2 // the AI approved the PR
	StageMerged = 3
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

	ConflictTries int `json:"conflict_tries,omitempty"` // AI conflict resolutions since my last approval or retry

	MergeSummary string `json:"merge_summary,omitempty"` // commit summary of a merge that a pause held back

	// Main was merged into the branch cleanly; the push and the checks must run before the PR merges.
	CatchUpChecks bool `json:"catch_up_checks,omitempty"`

	PRNumber int       `json:"pr_number,omitempty"`
	PRURL    string    `json:"pr_url,omitempty"`
	ReadyAt  time.Time `json:"ready_at,omitzero"` // PR marked ready; my comments after this are feedback

	Stage    int `json:"stage,omitempty"`     // furthest milestone reached; never goes back
	OldStage int `json:"old_stage,omitempty"` // milestones up to this one were passed before smc saved them
}

// Reach records a milestone.
func (t *Task) Reach(stage int) {
	if t.Stage == 0 {
		t.OldStage = stage - 1
	}
	t.Stage = max(t.Stage, stage)
}

// Triggers reports whether the task's milestone may move its Jira issue. Those
// passed before smc saved them may not.
func (t *Task) Triggers(stage int) bool { return t.Stage >= stage && stage > t.OldStage }

// Got reports whether the task got as far as the milestone, also if that was
// before smc saved them.
func (t *Task) Got(stage int) bool {
	st := t.State
	if st == NeedsMe {
		st = t.StuckFrom
	}
	n := t.Stage
	switch st {
	case Coding, Checks, CodeReview:
		n = max(n, StageCoding)
	case CodeApproval, Merging:
		n = max(n, StageReview)
	case Done:
		n = max(n, StageMerged)
	}
	return n >= stage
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

// JiraMove is how far a task's move of its Jira issue at one milestone got.
type JiraMove struct {
	From string // the issue's status before the latest try; empty = not tried
	Done bool   // moved, refused or not needed: never try again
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
	Gate    string // PlanApproval, CodeApproval or Human
	Approve bool
	Message string
}

// PausedByYou is the Why of a wait for me to resume the project.
const PausedByYou = "paused by you"

// Pause says that the project starts nothing new.
type Pause struct {
	Since time.Time
	New   bool // never started; else I paused it
}

// Wait is a time a step could not go on (no free slot, usage limit, pause).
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

// DataVersion is the format of state.db, kept in its user_version. Bump it
// when an older smc would misread the data or lose some of it by saving: a
// renamed state or field, a changed column, or a new field that must survive.
// If the old data needs converting, do it in Open before the new version is
// stamped. 0 is a database from before versioning; its format is 1.
// 2 added the Jira issue copy and milestones to tasks.
// 3 added the pause, which an older smc would ignore.
// 4 added Task.CatchUpChecks: an older smc would drop it and merge unchecked.
// 5 added the Human state, which an older smc doesn't know.
// The reviews and findings tables needed no bump, nor did reviews.seen_at and
// findings.note: an older smc leaves them alone.
const DataVersion = 5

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
CREATE TABLE IF NOT EXISTS jira_moves (task_id TEXT, stage INTEGER, from_status TEXT NOT NULL DEFAULT '',
	done INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (task_id, stage));
CREATE TABLE IF NOT EXISTS waits (id INTEGER PRIMARY KEY, task_id TEXT, why TEXT, started_at TEXT, ended_at TEXT);
CREATE TABLE IF NOT EXISTS processes (id INTEGER PRIMARY KEY, started_at TEXT, seen_at TEXT);
CREATE TABLE IF NOT EXISTS pause (id INTEGER PRIMARY KEY CHECK (id = 1), kind TEXT NOT NULL, since TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS reviews (number INTEGER PRIMARY KEY, asked_at TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT '', ended_at TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
	cost_usd REAL NOT NULL DEFAULT 0, seen_at TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS findings (id INTEGER PRIMARY KEY, review INTEGER NOT NULL, key TEXT NOT NULL,
	title TEXT NOT NULL, repo TEXT NOT NULL, severity TEXT NOT NULL, files TEXT NOT NULL, tasks TEXT NOT NULL,
	problem TEXT NOT NULL, fix TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'open', task_id TEXT NOT NULL DEFAULT '',
	note TEXT NOT NULL DEFAULT '');
`

// Kinds in the pause table's only row.
const (
	pauseRunning = "running"
	pauseNew     = "new" // not started yet
	pauseMe      = "me"
)

// Open opens (and creates) the store. Safe to use from two processes at once
// (the runner and an approve command). It refuses a database written by a
// newer smc, without changing it.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if err := prepare(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func prepare(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > DataVersion {
		return fmt.Errorf("a newer smc wrote this data (version %d, this smc supports up to %d); install a newer smc", v, DataVersion)
	}
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	// The first smc with reviews made these tables without the columns.
	for _, c := range [][2]string{{"reviews", "seen_at"}, {"findings", "note"}} {
		if err := addColumn(db, c[0], c[1]); err != nil {
			return err
		}
	}
	// Only a project with no history starts paused. Decided once, here: a
	// command such as `smc cancel` can save a task before the first run.
	if _, err := db.Exec(`INSERT OR IGNORE INTO pause (id, kind, since)
		SELECT 1, CASE WHEN EXISTS (SELECT 1 FROM tasks) THEN ? ELSE ? END, ?`, pauseRunning, pauseNew, now()); err != nil {
		return err
	}
	if v < DataVersion {
		_, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, DataVersion))
		return err
	}
	return nil
}

// addColumn adds a text column to a table that doesn't have it yet.
func addColumn(db *sql.DB, table, column string) error {
	has := func() (bool, error) {
		var n int
		err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
		return n > 0, err
	}
	if ok, err := has(); ok || err != nil {
		return err
	}
	_, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`)
	if err != nil {
		if ok, _ := has(); ok { // another process was faster
			return nil
		}
	}
	return err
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

// JiraMoves returns every saved move, by task id and stage. They are stored
// apart from Task, which a running step overwrites as a whole.
func (s *Store) JiraMoves() (map[string]map[int]JiraMove, error) {
	rows, err := s.db.Query(`SELECT task_id, stage, from_status, done FROM jira_moves`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[int]JiraMove{}
	for rows.Next() {
		var id string
		var stage int
		var m JiraMove
		if err := rows.Scan(&id, &stage, &m.From, &m.Done); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[int]JiraMove{}
		}
		out[id][stage] = m
	}
	return out, rows.Err()
}

// TryJiraMove records that the tasks' issue is about to be moved out of the
// status from. It leaves finished moves alone.
func (s *Store) TryJiraMove(ids []string, stage int, from string) error {
	return s.inTx(func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.Exec(`INSERT INTO jira_moves (task_id, stage, from_status) VALUES (?,?,?)
				ON CONFLICT(task_id, stage) DO UPDATE SET from_status = excluded.from_status WHERE done = 0`,
				id, stage, from); err != nil {
				return err
			}
		}
		return nil
	})
}

// FinishJiraMove marks the move as done for good, with an event on each task
// unless event is empty.
func (s *Store) FinishJiraMove(ids []string, stage int, event string) error {
	return s.changed(s.inTx(func(tx *sql.Tx) error {
		for _, id := range ids {
			res, err := tx.Exec(`INSERT INTO jira_moves (task_id, stage, done) VALUES (?,?,1)
				ON CONFLICT(task_id, stage) DO UPDATE SET done = 1 WHERE done = 0`, id, stage)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n == 0 || event == "" {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO events (task_id, at, kind, detail) VALUES (?,?,'jira',?)`, id, now(), event); err != nil {
				return err
			}
		}
		return nil
	}))
}

func (s *Store) inTx(f func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after the commit
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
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

// Paused returns the project's pause, or nil while it may start new work.
func (s *Store) Paused() (*Pause, error) {
	var kind, since string
	if err := s.db.QueryRow(`SELECT kind, since FROM pause WHERE id = 1`).Scan(&kind, &since); err != nil {
		return nil, fmt.Errorf("read the pause: %w", err)
	}
	if kind == pauseRunning {
		return nil, nil
	}
	p := &Pause{New: kind == pauseNew}
	p.Since, _ = time.Parse(time.RFC3339Nano, since)
	return p, nil
}

// Pause stops new work until Resume. Pausing again keeps the first time.
func (s *Store) Pause(at time.Time) error {
	_, err := s.db.Exec(`UPDATE pause SET kind = ?, since = ? WHERE kind != ?`, pauseMe, stamp(at), pauseMe)
	return s.changed(err)
}

// Resume lets work start, also for the first time, and ends the waits that
// HoldPaused started.
func (s *Store) Resume(at time.Time) error {
	return s.changed(s.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE pause SET kind = ?, since = ? WHERE kind != ?`, pauseRunning, stamp(at), pauseRunning); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE waits SET ended_at = ? WHERE why = ? AND ended_at IS NULL`, stamp(at), PausedByYou)
		return err
	}))
}

// HoldPaused records that the task waits for me to resume the project, unless
// it already does. One statement, so a Resume just before it can't leave a
// wait open forever.
func (s *Store) HoldPaused(taskID string, at time.Time) error {
	res, err := s.db.Exec(`INSERT INTO waits (task_id, why, started_at) SELECT ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM pause WHERE kind != ?)
		AND NOT EXISTS (SELECT 1 FROM waits WHERE task_id = ? AND why = ? AND ended_at IS NULL)`,
		taskID, PausedByYou, stamp(at), pauseRunning, taskID, PausedByYou)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return s.changed(nil)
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
