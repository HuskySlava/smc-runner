package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// heldReview runs a review step only until release or its ctx ends, and passes
// other steps on.
type heldReview struct {
	*fakeClaude
	started chan string // log paths
	release chan struct{}
}

func holdReviews(fc *fakeClaude) *heldReview {
	return &heldReview{fakeClaude: fc, started: make(chan string, 10), release: make(chan struct{})}
}

func (h *heldReview) Run(ctx context.Context, st claude.Step) (*claude.Result, error) {
	if !strings.HasSuffix(st.LogPath, "-project_review.jsonl") {
		return h.fakeClaude.Run(ctx, st)
	}
	h.started <- st.LogPath
	select {
	case <-h.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	r := &claude.Result{Subtype: "success"}
	r.Structured, _ = json.Marshal(map[string]any{"summary": "ok", "findings": []any{}})
	return r, nil
}

func (h *heldReview) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the review never started")
	}
}

func askReview(t *testing.T, st *state.Store) int {
	t.Helper()
	n, err := st.AskReview(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func wantReview(t *testing.T, st *state.Store, n int, status, reason string) {
	t.Helper()
	r, err := st.Review(n)
	if err != nil || r == nil || r.Status != status || r.Reason != reason {
		t.Fatalf("review %d: %+v %v, want %s %q", n, r, err, status, reason)
	}
}

func TestReviewOneAtATimeWhilePaused(t *testing.T) {
	proj, fc, sh := newProject(t, "auto", map[string]string{"A": ""})
	held := holdReviews(fc)
	sh.Claude = held
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	n := askReview(t, p.Store)
	for range 3 {
		p.Tick(context.Background())
	}
	held.waitStarted(t)
	p.Tick(context.Background())
	if _, err := p.Store.AskReview(time.Now()); err == nil {
		t.Fatal("asked for a second one while one runs")
	}
	wantReview(t, p.Store, n, state.ReviewRunning, "")
	close(held.release)
	p.wg.Wait()
	wantReview(t, p.Store, n, state.ReviewDone, "")
	if len(held.started) != 0 || states(t, p)["A"] != state.New || len(fc.calls) != 0 {
		t.Fatalf("%d more reviews, A is %s, calls %v", len(held.started), states(t, p)["A"], fc.calls)
	}

	next := askReview(t, p.Store) // the first one is out of the way
	settle(t, p)
	wantReview(t, p.Store, next, state.ReviewDone, "")
}

func TestReviewWaitsForSlot(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": ""})
	held := holdReviews(fc)
	sh.Claude = held
	slot := pipeline.NewLimiter(1)
	sh.Slots = []pipeline.Limiter{slot}
	fc.delay = 300 * time.Millisecond
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.Tick(context.Background()) // A's plan takes the only slot
	for deadline := time.Now().Add(10 * time.Second); fc.inFlight.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no step started")
		}
	}
	slot <- struct{}{} // taken as soon as the plan is done, before or after others
	n := askReview(t, p.Store)
	p.Tick(context.Background())
	for deadline := time.Now().Add(10 * time.Second); p.Engine.Waiting(state.ReviewID(n)) == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the review doesn't wait for a slot")
		}
	}
	if len(held.started) != 0 {
		t.Fatal("the review runs without a slot")
	}
	close(held.release)
	<-slot
	settle(t, p)
	wantReview(t, p.Store, n, state.ReviewDone, "")
}

func TestDefaultTaskID(t *testing.T) {
	for _, tt := range []struct{ ids, want string }{
		{"", "TASK-R3-2"},
		{"setup docs", "TASK-R3-2"},
		{"CT-1 SMC-1 SMC-2", "SMC-R3-2"},
		{"SMC-1 CT-1", "CT-R3-2"}, // a tie
		{"BE-12-apply BE-R1-4 CT-1", "BE-R3-2"},
		{"a/b-1 a/b-2 CT-1", "CT-R3-2"},
	} {
		var tasks []*task.Task
		for _, id := range strings.Fields(tt.ids) {
			tasks = append(tasks, &task.Task{ID: id})
		}
		if got := DefaultTaskID(tasks, 3, 2); got != tt.want {
			t.Errorf("%q: %s, want %s", tt.ids, got, tt.want)
		}
	}
}

func TestMakeTask(t *testing.T) {
	proj, _, sh := newProject(t, "manual", map[string]string{"CT-1": "", "CT-2": "CT-9"}) // CT-9 doesn't exist
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	n := askReview(t, p.Store)
	if err := p.Store.StartReview(n, "fable", time.Now()); err != nil {
		t.Fatal(err)
	}
	in := state.Finding{Title: "Lost event", Repo: "app", Severity: "high", Problem: "The event is\n---\nlost.", Fix: "Send it again.",
		Files: []state.FindingFile{{Path: "a.go", Line: 3}, {Path: "b.go"}}}
	if err := p.Store.FinishReview(n, state.ReviewDone, "", "", []state.Finding{in, in, in}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fs, err := p.Store.Findings(n)
	if err != nil {
		t.Fatal(err)
	}
	tasksDir := filepath.Join(config.SMCDir(proj), "tasks")
	if err := p.Store.Put(&state.Task{ID: "OLD-1", State: state.Done}); err != nil { // its file is gone
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasksDir, "broken.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := func() int {
		left, _ := os.ReadDir(tasksDir)
		return len(left)
	}
	before := files()
	for _, tt := range []struct{ id, title, repo, deps, want string }{
		{"../x", "T", "app", "", "can't be a task id"},
		{"", "T", "app", "", "needs an id"},
		{"ct-1", "T", "app", "", "already exists"},
		{"broken", "T", "app", "", "already exists"},
		{"old-1", "T", "app", "", "there was a task OLD-1"},
		{"CT-3", " ", "app", "", "title is required"},
		{"CT-3", "T", "nope", "", `repo "nope" is not in project.yaml`},
		{"CT-3", "T", "app", "CT-1, CT-7", "depends on unknown task CT-7"},
		{"CT-9", "T", "app", "CT-2", "dependency cycle"},
	} {
		if err := p.MakeTask(fs[0].ID, tt.id, tt.title, tt.repo, tt.deps); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%+v: got %v", tt, err)
		}
	}
	if f, _ := p.Store.Finding(fs[0].ID); f.Status != state.FindingOpen || files() != before {
		t.Fatalf("a refusal left something behind: %+v, %d files, want %d", f, files(), before)
	}

	if err := p.MakeTask(fs[0].ID, "CT-R1-1", "Lost event", "app", "CT-1,CT-2  CT-1"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(tasksDir, "CT-R1-1.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tk, err := task.Parse(path, data)
	if err != nil || tk.ID != "CT-R1-1" || tk.Title != "Lost event" || tk.Repo != "app" || strings.Join(tk.DependsOn, " ") != "CT-1 CT-2" {
		t.Fatalf("got %+v %v", tk, err)
	}
	for _, want := range []string{"The event is\n---\nlost.", "Where (in `app`)", "- a.go:3\n- b.go\n", "Send it again."} {
		if !strings.Contains(tk.Body, want) {
			t.Errorf("missing %q:\n%s", want, tk.Body)
		}
	}
	if !strings.HasSuffix(tk.Body, "\nFound by project review 1.") {
		t.Errorf("last line:\n%s", tk.Body)
	}
	if f, _ := p.Store.Finding(fs[0].ID); f.Status != state.FindingTask || f.TaskID != "CT-R1-1" || p.Task("CT-R1-1") == nil || files() != before+1 {
		t.Fatalf("finding %+v, task %v, %d files", f, p.Task("CT-R1-1"), files())
	}
	if err := p.MakeTask(fs[0].ID, "CT-R1-9", "T", "app", ""); err == nil || !strings.Contains(err.Error(), "not open") {
		t.Fatalf("made twice: %v", err)
	}
	if err := p.MakeTask(999, "CT-R1-9", "T", "app", ""); err == nil {
		t.Fatal("no such finding")
	}

	// smc stopped after it wrote the file: the same form again links it, another doesn't.
	data, err = task.Format("CT-R1-2", "T", "app", nil, findingBody(&fs[1]))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasksDir, "CT-R1-2.md"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.MakeTask(fs[1].ID, "CT-R1-2", "Other", "app", ""); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("got %v", err)
	}
	if err := p.MakeTask(fs[1].ID, "CT-R1-2", "T", "app", ""); err != nil {
		t.Fatal(err)
	}
	if f, _ := p.Store.Finding(fs[1].ID); f.TaskID != "CT-R1-2" {
		t.Fatalf("got %+v", f)
	}
}

func TestSnapshotReview(t *testing.T) {
	proj, _, sh := newProject(t, "manual", nil)
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if v := p.Snapshot().Review; v != (ReviewView{}) {
		t.Fatalf("got %+v", v)
	}
	if err := p.AskReview(); err != nil {
		t.Fatal(err)
	}
	if err := p.AskReview(); err == nil {
		t.Fatal("asked twice")
	}
	if v := p.Snapshot().Review; v.Open == nil || v.Open.Number != 1 || v.Last != nil {
		t.Fatalf("got %+v", v)
	}
	if err := p.Store.StartReview(1, "fable", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := p.Store.FinishReview(1, state.ReviewDone, "", "", []state.Finding{{Key: "a"}, {Key: "b"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	askReview(t, p.Store)
	if v := p.Snapshot().Review; v.Open == nil || v.Open.Number != 2 || v.Last == nil || v.Last.Number != 1 || v.Found != 2 {
		t.Fatalf("got %+v", v)
	}
}

func TestRunCleansUpInterruptedReview(t *testing.T) {
	proj, _, sh := newProject(t, "manual", nil)
	st := openStore(t, proj)
	n := askReview(t, st)
	if err := st.StartReview(n, "fable", time.Now()); err != nil {
		t.Fatal(err)
	}
	reviews := filepath.Join(config.SMCDir(proj), "review")
	if err := git.AddDetached(filepath.Join(proj, "app"), filepath.Join(reviews, "1", "app"), "main"); err != nil {
		t.Fatal(err)
	}
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	wantReview(t, st, n, state.ReviewRunning, "") // only Run may say so: `smc run` on one task opens it too
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.Run(ctx)
	wantReview(t, st, n, state.ReviewFailed, "interrupted")
	if left, _ := os.ReadDir(reviews); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
	if out, err := git.Run(filepath.Join(proj, "app"), "worktree", "list"); err != nil || strings.Contains(out, "\n") {
		t.Fatalf("%v:\n%s", err, out)
	}
}

func TestStopDuringReview(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", nil)
	held := holdReviews(fc)
	sh.Claude = held
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	n := askReview(t, p.Store)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	held.waitStarted(t)
	cancel()
	<-done
	wantReview(t, p.Store, n, state.ReviewFailed, "interrupted")
	if left, _ := os.ReadDir(filepath.Join(config.SMCDir(proj), "review")); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}
