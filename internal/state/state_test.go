package state

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTaskRoundTrip(t *testing.T) {
	s := open(t)
	tk, err := s.Get("SA-1")
	if err != nil || tk.State != New {
		t.Fatalf("new task: %+v %v", tk, err)
	}
	tk.State, tk.PRNumber, tk.ReadyAt = CodeReview, 7, time.Unix(1700000000, 0).UTC()
	if err := s.Put(tk); err != nil {
		t.Fatal(err)
	}
	tk.State = CodeApproval
	if err := s.Put(tk); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get("SA-1")
	if got.State != CodeApproval || got.PRNumber != 7 || !got.ReadyAt.Equal(tk.ReadyAt) {
		t.Fatalf("got %+v", got)
	}
	all, _ := s.List()
	if len(all) != 1 {
		t.Fatalf("list: %d", len(all))
	}
}

func TestDecisions(t *testing.T) {
	s := open(t)
	if d, err := s.TakeDecision("SA-1", PlanApproval); d != nil || err != nil {
		t.Fatalf("want none, got %+v %v", d, err)
	}
	s.Decide(Decision{TaskID: "SA-1", Gate: PlanApproval, Approve: false, Message: "first"})
	s.Decide(Decision{TaskID: "SA-1", Gate: PlanApproval, Approve: false, Message: "second"})
	if ok, _ := s.HasDecision("SA-1", PlanApproval); !ok {
		t.Fatalf("decision should be there")
	}
	d, err := s.TakeDecision("SA-1", PlanApproval)
	if err != nil || d == nil || d.Approve || d.Message != "second" {
		t.Fatalf("got %+v %v", d, err)
	}
	if d, _ := s.TakeDecision("SA-1", PlanApproval); d != nil {
		t.Fatalf("decision should be consumed")
	}
}

func TestJiraChecks(t *testing.T) {
	s := open(t)
	t0 := time.Unix(1700000000, 5)
	put := func(at time.Time, title, errText string) {
		t.Helper()
		c := &JiraCheck{Key: "CT-1", At: at, Issue: &JiraIssue{Key: "CT-1", Title: title}, Err: errText, Temporary: errText != ""}
		if err := s.PutJiraCheck("A", c); err != nil {
			t.Fatal(err)
		}
	}
	want := func(at time.Time, title, errText string) {
		t.Helper()
		c, err := s.JiraCheck("A")
		if err != nil || !c.At.Equal(at) || c.Key != "CT-1" || c.Issue.Title != title || c.Err != errText || c.Temporary != (errText != "") {
			t.Fatalf("got %+v %+v %v, want %s %q %q", c, c.Issue, err, at, title, errText)
		}
	}

	if err := s.ResetJiraCheck("A", t0); err != nil {
		t.Fatal(err)
	}
	if c, err := s.JiraCheck("A"); err != nil || c.Key != "" || !c.At.IsZero() {
		t.Fatalf("want an empty check, got %+v %v", c, err)
	}

	put(t0, "one", "down")
	want(t0, "one", "down")
	put(t0.Add(-time.Second), "older", "")
	want(t0, "one", "down")

	reset := t0.Add(time.Minute)
	if err := s.ResetJiraCheck("A", reset); err != nil {
		t.Fatal(err)
	}
	want(time.Time{}, "one", "")
	put(reset.Add(-time.Nanosecond), "started before the reset", "down")
	want(time.Time{}, "one", "")
	put(reset, "two", "")
	want(reset, "two", "")
	put(reset.Add(time.Second), "three", "down")
	want(reset.Add(time.Second), "three", "down")
}

func TestRunsAndEvents(t *testing.T) {
	s := open(t)
	start := time.Now().Truncate(time.Second)
	if err := s.AddRun(Run{TaskID: "SA-1", Step: "plan", CostUSD: 0.01, Turns: 3, StartedAt: start}); err != nil {
		t.Fatal(err)
	}
	runs, err := s.Runs("SA-1")
	if err != nil || len(runs) != 1 || runs[0].Turns != 3 || !runs[0].StartedAt.Equal(start) {
		t.Fatalf("got %+v %v", runs, err)
	}
	s.Event("SA-1", "state", "plan_review")
	s.Event("SA-1", "state", "plan_approval")
	ev, err := s.Events("SA-1", 10)
	if err != nil || len(ev) != 2 || ev[0].Detail != "plan_approval" || ev[0].At.IsZero() {
		t.Fatalf("events: %+v %v", ev, err)
	}
	s.Event("SA-2", "state", "planning")
	ev, err = s.AllEvents("SA-1")
	if err != nil || len(ev) != 2 || ev[0].Detail != "plan_review" || ev[1].Detail != "plan_approval" {
		t.Fatalf("all events: %+v %v", ev, err)
	}
}

func TestWaits(t *testing.T) {
	s := open(t)
	start := time.Date(2026, 12, 16, 12, 0, 0, 5000, time.UTC)
	a, err := s.StartWait("SA-1", "for a free slot", start)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.StartWait("SA-1", "short", start.Add(time.Minute))
	s.StartWait("SA-2", "other task", start)
	s.StartWait("SA-1", "Claude usage limit", start.Add(time.Hour))
	if err := s.EndWait(a, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.DropWait(b); err != nil {
		t.Fatal(err)
	}
	ws, err := s.Waits("SA-1")
	if err != nil || len(ws) != 2 {
		t.Fatalf("got %+v %v", ws, err)
	}
	if ws[0] != (Wait{"for a free slot", start, start.Add(time.Minute)}) {
		t.Fatalf("closed wait: %+v", ws[0])
	}
	if ws[1] != (Wait{Why: "Claude usage limit", Start: start.Add(time.Hour)}) {
		t.Fatalf("open wait: %+v", ws[1])
	}
}

func TestProcesses(t *testing.T) {
	s := open(t)
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	a, err := s.StartProcess(start)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.StartProcess(start.Add(time.Hour))
	if err := s.SeenProcess(a, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	ps, err := s.Processes()
	if err != nil || len(ps) != 2 {
		t.Fatalf("got %+v %v", ps, err)
	}
	if ps[0] != (Process{a, start, start.Add(time.Minute)}) || ps[1] != (Process{b, start.Add(time.Hour), start.Add(time.Hour)}) {
		t.Fatalf("got %+v", ps)
	}
}

// A state.db from before waits and processes were saved keeps working.
func TestOpenOldStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE tasks (id TEXT PRIMARY KEY, data TEXT NOT NULL, updated_at TEXT NOT NULL);
		CREATE TABLE runs (
			id INTEGER PRIMARY KEY, task_id TEXT, step TEXT, session_id TEXT, subtype TEXT, is_error INTEGER,
			cost_usd REAL, turns INTEGER, input_tokens INTEGER, output_tokens INTEGER, duration_ms INTEGER,
			log_path TEXT, started_at TEXT);
		CREATE TABLE events (id INTEGER PRIMARY KEY, task_id TEXT, at TEXT, kind TEXT, detail TEXT);
		CREATE TABLE decisions (task_id TEXT, gate TEXT, approve INTEGER, message TEXT, at TEXT,
			PRIMARY KEY (task_id, gate));
		INSERT INTO events (task_id, at, kind, detail) VALUES ('SA-1', '2026-12-16T12:00:00.5Z', 'state', 'planning');`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ev, err := s.AllEvents("SA-1")
	if err != nil || len(ev) != 1 || ev[0].Detail != "planning" || ev[0].At.IsZero() {
		t.Fatalf("old events: %+v %v", ev, err)
	}
	if ws, err := s.Waits("SA-1"); err != nil || len(ws) != 0 {
		t.Fatalf("waits: %+v %v", ws, err)
	}
	if _, err := s.StartWait("SA-1", "for a free slot", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartProcess(time.Now()); err != nil {
		t.Fatal(err)
	}
}
