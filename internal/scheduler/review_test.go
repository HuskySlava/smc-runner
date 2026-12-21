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
