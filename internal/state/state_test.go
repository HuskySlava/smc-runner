package state

import (
	"fmt"
	"path/filepath"
	"strings"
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
}

func userVersion(t *testing.T, s *Store) int {
	t.Helper()
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOpenRefusesNewerData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v := userVersion(t, s); v != DataVersion {
		t.Fatalf("new database has version %d", v)
	}
	if _, err := s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, DataVersion+1)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for range 2 { // the refusal must not restamp it
		if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer smc") {
			t.Fatalf("want a newer-data error, got %v", err)
		}
	}
}

func TestOpenStampsUnversionedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Put(&Task{ID: "SA-1", State: Coding, PRNumber: 7})
	if _, err := s.db.Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Get("SA-1")
	if err != nil || got.State != Coding || got.PRNumber != 7 || userVersion(t, s) != DataVersion {
		t.Fatalf("got %+v, version %d, %v", got, userVersion(t, s), err)
	}
}
