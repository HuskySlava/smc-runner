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

func TestSeeReview(t *testing.T) {
	s := open(t)
	n := ask(t, s)
	signals := 0
	s.OnChange = func() { signals++ }
	see := func(at time.Time, wantSignals int) {
		t.Helper()
		if err := s.SeeReview(n, at); err != nil || signals != wantSignals {
			t.Fatalf("%v, %d signals, want %d", err, signals, wantSignals)
		}
	}
	see(time.Now(), 0)
	start(t, s, n)
	signals = 0
	see(time.Now(), 0)
	if r, _ := s.Review(n); !r.SeenAt.IsZero() {
		t.Fatal("seen before it ended")
	}
	if err := s.FinishReview(n, ReviewFailed, "x", "", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	signals = 0
	at := time.Now()
	see(at, 1)
	see(at.Add(time.Hour), 1) // else an open page would refresh itself forever
	if r, _ := s.Review(n); !r.SeenAt.Equal(at) {
		t.Fatalf("seen at %s, want %s", r.SeenAt, at)
	}
}

func TestFindingStatus(t *testing.T) {
	s := open(t)
	n := ask(t, s)
	start(t, s, n)
	if err := s.FinishReview(n, ReviewDone, "", "", []Finding{{Key: "a"}, {Key: "b"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fs, _ := s.Findings(n)
	id := fs[0].ID
	want := func(status, taskID, note string) {
		t.Helper()
		f, err := s.Finding(id)
		if err != nil || f == nil || f.Status != status || f.TaskID != taskID || f.Note != note {
			t.Fatalf("got %+v %v, want %s %q %q", f, err, status, taskID, note)
		}
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("not refused")
		}
	}
	refused(s.ReopenFinding(id)) // it is open
	ok(s.DismissFinding(id, "on purpose"))
	want(FindingDismissed, "", "on purpose")
	refused(s.DismissFinding(id, "again"))
	refused(s.SetFindingTask(id, "A-1"))
	ok(s.ReopenFinding(id))
	want(FindingOpen, "", "")
	ok(s.SetFindingTask(id, "A-1"))
	want(FindingTask, "A-1", "")
	refused(s.SetFindingTask(id, "A-2"))
	refused(s.DismissFinding(id, ""))
	refused(s.ReopenFinding(id))
	want(FindingTask, "A-1", "")
	if f, _ := s.Finding(fs[1].ID); f.Status != FindingOpen {
		t.Fatalf("the other one changed: %+v", f)
	}
	if f, err := s.Finding(999); f != nil || err != nil {
		t.Fatalf("got %+v %v", f, err)
	}
}

// A database from the first smc with reviews.
func TestOpenAddsReviewColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	n := ask(t, s)
	start(t, s, n)
	if err := s.FinishReview(n, ReviewDone, "", "All good.", []Finding{{Key: "a", Title: "One"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ALTER TABLE reviews DROP COLUMN seen_at; ALTER TABLE findings DROP COLUMN note`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for range 2 { // the second time there is nothing to add
		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		r, err := s.Review(n)
		if err != nil || r.Summary != "All good." || !r.SeenAt.IsZero() {
			t.Fatalf("got %+v %v", r, err)
		}
		fs, err := s.Findings(n)
		if err != nil || len(fs) != 1 || fs[0].Title != "One" || fs[0].Note != "" {
			t.Fatalf("got %+v %v", fs, err)
		}
		s.Close()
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
