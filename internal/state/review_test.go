package state

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func ask(t *testing.T, s *Store) int {
	t.Helper()
	n, err := s.AskReview(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func start(t *testing.T, s *Store, n int) {
	t.Helper()
	if err := s.StartReview(n, "fable", time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestReviewLifecycle(t *testing.T) {
	s := open(t)
	if n, err := s.AskedReview(); n != 0 || err != nil {
		t.Fatalf("asked %d %v", n, err)
	}
	if r, err := s.Review(1); r != nil || err != nil {
		t.Fatalf("got %+v %v", r, err)
	}
	if n := ask(t, s); n != 1 {
		t.Fatalf("number %d", n)
	}
	if _, err := s.AskReview(time.Now()); err == nil || !strings.Contains(err.Error(), "review 1 is already asked for") {
		t.Fatalf("got %v", err)
	}
	if err := s.FinishReview(1, ReviewDone, "", "x", nil, time.Now()); err == nil {
		t.Fatal("it never started")
	}
	start(t, s, 1)
	if n, _ := s.AskedReview(); n != 0 {
		t.Fatal("still asked for while running")
	}
	if err := s.StartReview(1, "fable", time.Now()); err == nil {
		t.Fatal("started twice")
	}
	if _, err := s.AskReview(time.Now()); err == nil || !strings.Contains(err.Error(), "review 1 is already running") || !strings.Contains(err.Error(), "start smc again") {
		t.Fatalf("got %v", err)
	}

	for _, r := range []Run{{TaskID: ReviewID(1), CostUSD: 1}, {TaskID: ReviewID(1), CostUSD: 0.5}, {TaskID: ReviewID(11), CostUSD: 9}, {TaskID: "A", CostUSD: 9}} {
		if err := s.AddRun(r); err != nil {
			t.Fatal(err)
		}
	}
	in := []Finding{
		{Key: "k1", Title: "One", Repo: "app", Severity: "high", Files: []FindingFile{{"a.go", 3}, {"b.go", 0}}, Tasks: []string{"A", "B"}, Problem: "p", Fix: "f"},
		{Key: "k2", Title: "Two", Repo: "app", Severity: "low", Files: []FindingFile{{"a.go", 0}}},
	}
	if err := s.FinishReview(1, ReviewDone, "", "All good.", in, time.Now()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Review(1)
	if err != nil || r.Status != ReviewDone || r.Summary != "All good." || r.Model != "fable" || r.CostUSD != 1.5 || r.Asked.IsZero() || r.Started.IsZero() || r.Ended.IsZero() {
		t.Fatalf("got %+v %v", r, err)
	}
	got, err := s.Findings(1)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v %v", got, err)
	}
	for i, f := range in {
		f.ID, f.Review, f.Status = got[i].ID, 1, FindingOpen
		if !reflect.DeepEqual(got[i], f) {
			t.Errorf("got %+v, want %+v", got[i], f)
		}
	}
	if n := ask(t, s); n != 2 {
		t.Fatalf("the next number is %d", n)
	}
}

func TestInterruptReviews(t *testing.T) {
	s := open(t)
	signals := 0
	s.OnChange = func() { signals++ }
	n := ask(t, s)
	signals = 0
	if err := s.InterruptReviews(time.Now()); err != nil || signals != 0 {
		t.Fatalf("%v, %d signals", err, signals)
	}
	if got, _ := s.AskedReview(); got != n {
		t.Fatal("one that only waits must stay asked for")
	}
	start(t, s, n)
	if err := s.InterruptReviews(time.Now()); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Review(n); r.Status != ReviewFailed || r.Reason != "interrupted" || r.Ended.IsZero() {
		t.Fatalf("got %+v", r)
	}
	ask(t, s) // free again
}

func TestKnownFindings(t *testing.T) {
	s := open(t)
	for i, fs := range [][]Finding{
		{{Key: "a", Title: "Old A"}, {Key: "b", Title: "B"}},
		{{Key: "a", Title: "New A"}, {Key: "a", Title: "Newest A"}}, // twice in one answer is no reason to lose it
	} {
		n := ask(t, s)
		start(t, s, n)
		if err := s.FinishReview(n, ReviewDone, "", "", fs, time.Now()); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Findings(i + 1); len(got) != 2 {
			t.Fatalf("review %d: %+v", i+1, got)
		}
	}
	if _, err := s.db.Exec(`UPDATE findings SET status = ?, task_id = 'SA-9' WHERE key = 'b'`, FindingTask); err != nil {
		t.Fatal(err)
	}
	got, err := s.KnownFindings()
	if err != nil || len(got) != 2 || got[0].Title != "B" || got[0].Status != FindingTask || got[0].TaskID != "SA-9" || got[1].Title != "Newest A" {
		t.Fatalf("got %+v %v", got, err)
	}
}

// A database from an smc that had no reviews yet, at the same version.
func TestOpenAddsReviewTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Put(&Task{ID: "SA-1", State: Coding})
	if _, err := s.db.Exec(`DROP TABLE reviews; DROP TABLE findings; PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ask(t, s)
	if got, err := s.Get("SA-1"); err != nil || got.State != Coding {
		t.Fatalf("got %+v %v", got, err)
	}
}
