package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Review statuses.
const (
	ReviewAsked   = "asked" // waits for a running smc, or for Claude usage
	ReviewRunning = "running"
	ReviewDone    = "done"
	ReviewFailed  = "failed" // Reason says why
)

// Finding statuses.
const (
	FindingOpen      = "open"
	FindingTask      = "task" // made into the task TaskID
	FindingDismissed = "dismissed"
)

// Review is one review of the whole project.
type Review struct {
	Number                int
	Asked, Started, Ended time.Time // zero = not yet
	Status                string
	Reason                string // why it failed
	Summary               string
	Model                 string
	CostUSD               float64
	SeenAt                time.Time // when I first opened its page after it ended; zero = not yet
}

// Finding is one problem a review found. The JSON names are those of the
// step's answer; smc sets the other fields.
type Finding struct {
	ID       int64         `json:"-"`
	Review   int           `json:"-"`
	Key      string        `json:"-"` // the same finding in another review has the same key
	Title    string        `json:"title"`
	Repo     string        `json:"repo"`
	Severity string        `json:"severity"` // high, medium or low
	Files    []FindingFile `json:"files"`
	Tasks    []string      `json:"tasks"`
	Problem  string        `json:"problem"`
	Fix      string        `json:"fix"`
	Status   string        `json:"-"`
	TaskID   string        `json:"-"`
	Note     string        `json:"-"` // why I dismissed it; may be empty
}

// FindingFile is a place in the finding's repo.
type FindingFile struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"` // 0 = the whole file
}

func (f FindingFile) String() string {
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.Path, f.Line)
	}
	return f.Path
}

// ReviewPrefix starts the ids that ReviewID makes.
const ReviewPrefix = "_review/"

// ReviewID stands in for a task id where a review's runs, logs and waits are kept.
func ReviewID(n int) string { return fmt.Sprintf("%s%d", ReviewPrefix, n) }

// reviewCost sums the runs of the review in the row being updated.
const reviewCost = `(SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE task_id = '` + ReviewPrefix + `' || reviews.number)`

// AskReview asks for a review and returns its number. It refuses while another
// one is asked for or running: one statement, so two askers can't both win.
func (s *Store) AskReview(at time.Time) (int, error) {
	res, err := s.db.Exec(`INSERT INTO reviews (number, asked_at, status)
		SELECT (SELECT COALESCE(MAX(number), 0) + 1 FROM reviews), ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM reviews WHERE status IN (?, ?))`,
		stamp(at), ReviewAsked, ReviewAsked, ReviewRunning)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return 0, err
	} else if n == 0 {
		return 0, s.reviewInTheWay()
	}
	n, err := res.LastInsertId()
	return int(n), s.changed(err)
}

// reviewInTheWay is the error that says why AskReview refused.
func (s *Store) reviewInTheWay() error {
	var n int
	var status string
	err := s.db.QueryRow(`SELECT number, status FROM reviews WHERE status IN (?, ?) LIMIT 1`,
		ReviewAsked, ReviewRunning).Scan(&n, &status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return errors.New("another review ended just now; ask again")
	case err != nil:
		return err
	case status == ReviewAsked:
		return fmt.Errorf("review %d is already asked for; a running smc picks it up", n)
	}
	return fmt.Errorf("review %d is already running; if smc was stopped during it, start smc again first (`smc serve`, or `smc run` if the project isn't paused)", n)
}

// AskedReview returns the number of the review that waits to run, or 0.
func (s *Store) AskedReview() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT number FROM reviews WHERE status = ? ORDER BY number LIMIT 1`, ReviewAsked).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// StartReview marks an asked-for review as running.
func (s *Store) StartReview(n int, model string, at time.Time) error {
	if err := mustUpdate(s.db.Exec(`UPDATE reviews SET status = ?, model = ?, started_at = ? WHERE number = ? AND status = ?`,
		ReviewRunning, model, stamp(at), n, ReviewAsked)); err != nil {
		return fmt.Errorf("start review %d: %w", n, err)
	}
	return s.changed(nil)
}

// FinishReview ends a running review and saves its findings, all or nothing.
func (s *Store) FinishReview(n int, status, reason, summary string, findings []Finding, at time.Time) error {
	return s.changed(s.inTx(func(tx *sql.Tx) error {
		if err := mustUpdate(tx.Exec(`UPDATE reviews SET status = ?, reason = ?, summary = ?, ended_at = ?, cost_usd = `+reviewCost+`
			WHERE number = ? AND status = ?`, status, reason, summary, stamp(at), n, ReviewRunning)); err != nil {
			return fmt.Errorf("finish review %d: %w", n, err)
		}
		for _, f := range findings {
			files, err := json.Marshal(f.Files)
			if err != nil {
				return err
			}
			tasks, err := json.Marshal(f.Tasks)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO findings (review, key, title, repo, severity, files, tasks, problem, fix)
				VALUES (?,?,?,?,?,?,?,?,?)`,
				n, f.Key, f.Title, f.Repo, f.Severity, string(files), string(tasks), f.Problem, f.Fix); err != nil {
				return err
			}
		}
		return nil
	}))
}

// mustUpdate makes it an error that no row changed.
func mustUpdate(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errors.New("its status changed meanwhile")
	}
	return nil
}

// InterruptReviews fails the reviews that were running when smc stopped.
func (s *Store) InterruptReviews(at time.Time) error {
	res, err := s.db.Exec(`UPDATE reviews SET status = ?, reason = 'interrupted', ended_at = ?, cost_usd = `+reviewCost+` WHERE status = ?`,
		ReviewFailed, stamp(at), ReviewRunning)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return s.changed(nil)
}

// SeeReview records that I opened the page of a finished review.
func (s *Store) SeeReview(n int, at time.Time) error {
	res, err := s.db.Exec(`UPDATE reviews SET seen_at = ? WHERE number = ? AND seen_at = '' AND status IN (?, ?)`,
		stamp(at), n, ReviewDone, ReviewFailed)
	if err != nil {
		return err
	}
	// No signal without a change: the open page would refresh itself forever.
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return s.changed(nil)
}

const reviewColumns = `number, asked_at, started_at, ended_at, status, reason, summary, model, cost_usd, seen_at`

// Reviews returns every review, oldest first.
func (s *Store) Reviews() ([]Review, error) {
	return s.reviews(`SELECT ` + reviewColumns + ` FROM reviews ORDER BY number`)
}

// Review returns one review, or nil if there is none with this number.
func (s *Store) Review(n int) (*Review, error) {
	rs, err := s.reviews(`SELECT `+reviewColumns+` FROM reviews WHERE number = ?`, n)
	if err != nil || len(rs) == 0 {
		return nil, err
	}
	return &rs[0], nil
}

func (s *Store) reviews(query string, args ...any) ([]Review, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Review
	for rows.Next() {
		var r Review
		var asked, started, ended, seen string
		if err := rows.Scan(&r.Number, &asked, &started, &ended, &r.Status, &r.Reason, &r.Summary, &r.Model, &r.CostUSD, &seen); err != nil {
			return nil, err
		}
		r.Asked, _ = time.Parse(time.RFC3339Nano, asked)
		r.Started, _ = time.Parse(time.RFC3339Nano, started) // stays zero while empty
		r.Ended, _ = time.Parse(time.RFC3339Nano, ended)
		r.SeenAt, _ = time.Parse(time.RFC3339Nano, seen)
		out = append(out, r)
	}
	return out, rows.Err()
}

const findingColumns = `id, review, key, title, repo, severity, files, tasks, problem, fix, status, task_id, note`

// Findings returns a review's findings, most severe first.
func (s *Store) Findings(review int) ([]Finding, error) {
	return s.findings(`SELECT `+findingColumns+` FROM findings WHERE review = ? ORDER BY id`, review)
}

// Finding returns one finding, or nil if there is none with this id.
func (s *Store) Finding(id int64) (*Finding, error) {
	fs, err := s.findings(`SELECT `+findingColumns+` FROM findings WHERE id = ?`, id)
	if err != nil || len(fs) == 0 {
		return nil, err
	}
	return &fs[0], nil
}

// SetFindingTask records that an open finding was made into a task.
func (s *Store) SetFindingTask(id int64, taskID string) error {
	return s.moveFinding(id, FindingOpen, FindingTask, taskID, "")
}

// DismissFinding sets an open finding aside, with an optional note.
func (s *Store) DismissFinding(id int64, note string) error {
	return s.moveFinding(id, FindingOpen, FindingDismissed, "", note)
}

// ReopenFinding takes a dismissal back.
func (s *Store) ReopenFinding(id int64) error {
	return s.moveFinding(id, FindingDismissed, FindingOpen, "", "")
}

func (s *Store) moveFinding(id int64, from, to, taskID, note string) error {
	if err := mustUpdate(s.db.Exec(`UPDATE findings SET status = ?, task_id = ?, note = ? WHERE id = ? AND status = ?`,
		to, taskID, note, id, from)); err != nil {
		return fmt.Errorf("change a finding that is %s: %w", from, err)
	}
	return s.changed(nil)
}

// KnownFindings returns the findings of all reviews, oldest first. One found
// again counts once, as it was found last.
func (s *Store) KnownFindings() ([]Finding, error) {
	return s.findings(`SELECT ` + findingColumns + ` FROM findings
		WHERE id IN (SELECT MAX(id) FROM findings GROUP BY key) ORDER BY id`)
}

func (s *Store) findings(query string, args ...any) ([]Finding, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		var f Finding
		var files, tasks string
		if err := rows.Scan(&f.ID, &f.Review, &f.Key, &f.Title, &f.Repo, &f.Severity, &files, &tasks,
			&f.Problem, &f.Fix, &f.Status, &f.TaskID, &f.Note); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(files), &f.Files); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(tasks), &f.Tasks); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
