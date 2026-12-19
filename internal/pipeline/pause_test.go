package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/state"
)

func (v *env) pause(t *testing.T) {
	t.Helper()
	if err := v.e.Store.Pause(time.Now()); err != nil {
		t.Error(err)
	}
}

func (v *env) resume(t *testing.T) {
	t.Helper()
	if err := v.e.Store.Resume(time.Now()); err != nil {
		t.Fatal(err)
	}
}

// pauseDuring pauses the project while the step runs.
func (v *env) pauseDuring(t *testing.T, step string) {
	run := v.fc.byStep[step]
	v.fc.byStep[step] = func(st claude.Step, n int) *claude.Result {
		if n == 1 {
			v.pause(t)
		}
		return run(st, n)
	}
}

// advancePaused wants the task to stop for the pause, saved in this state.
func (v *env) advancePaused(t *testing.T, want string) *state.Task {
	t.Helper()
	if _, err := v.e.Advance(context.Background(), v.t); !errors.Is(err, ErrPaused) {
		t.Fatalf("got %v, want ErrPaused", err)
	}
	s, err := v.e.Store.Get(v.t.ID)
	if err != nil || s.State != want || s.Reason != "" {
		t.Fatalf("saved %+v %v, want state %s", s, err, want)
	}
	return s
}

func TestPauseDuringPlan(t *testing.T) {
	v := newEnv(t, nil)
	v.pauseDuring(t, "plan")
	s := v.advancePaused(t, state.PlanReview)
	plan, _ := os.ReadFile(v.e.planPath(v.t.ID))
	runs, _ := v.e.Store.Runs(v.t.ID)
	if s.PlanVersion != 1 || s.PlanSession == "" || len(plan) == 0 || len(runs) != 1 {
		t.Fatalf("the plan should be saved: %+v, %d bytes, %d runs", s, len(plan), len(runs))
	}
	v.advancePaused(t, state.PlanReview)
	if v.fc.count["plan_review"] != 0 {
		t.Fatal("the review ran while paused")
	}
	v.resume(t)
	v.advance(t, state.PlanApproval)
	if v.fc.count["plan"] != 1 || v.fc.count["plan_review"] != 1 {
		t.Fatalf("counts: %v", v.fc.count)
	}
}

func TestPauseDuringCoding(t *testing.T) {
	v := newEnv(t, []string{"test -f feature.go"})
	v.e.Proj.Approvals.Plan = "auto"
	v.pauseDuring(t, "code")
	v.advancePaused(t, state.Checks)
	logs, _ := filepath.Glob(filepath.Join(v.e.taskDir("logs", v.t.ID), "*-check.log"))
	if len(logs) != 0 || v.host.created != 0 {
		t.Fatalf("while paused: check logs %v, %d PRs", logs, v.host.created)
	}
	v.resume(t)
	v.advance(t, state.CodeApproval)
	if v.fc.count["code"] != 1 || v.host.created != 1 {
		t.Fatalf("counts: %v, %d PRs", v.fc.count, v.host.created)
	}
}

func TestPauseWhileWaitingForSlot(t *testing.T) {
	v := newEnv(t, nil)
	free, taken := NewLimiter(2), NewLimiter(1)
	v.e.Slots = []Limiter{free, taken}
	if err := taken.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := v.e.Advance(context.Background(), v.t)
		done <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); v.e.Waiting(v.t.ID) == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it never waited")
		}
	}
	v.pause(t)
	select {
	case err := <-done:
		if !errors.Is(err, ErrPaused) {
			t.Fatalf("got %v, want ErrPaused", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting for the slot")
	}
	if free.InUse() != 0 || taken.InUse() != 1 || v.e.Waiting(v.t.ID) != nil {
		t.Fatalf("slots in use: %d, %d; waiting %+v", free.InUse(), taken.InUse(), v.e.Waiting(v.t.ID))
	}

	// A slot that comes free at the same moment doesn't help.
	taken.release()
	if _, err := v.e.run(context.Background(), v.t.ID, "plan", claude.Step{}); !errors.Is(err, ErrPaused) {
		t.Fatalf("got %v, want ErrPaused", err)
	}
	if free.InUse() != 0 || taken.InUse() != 0 || len(v.fc.calls) != 0 {
		t.Fatalf("slots in use: %d, %d; %d calls", free.InUse(), taken.InUse(), len(v.fc.calls))
	}
	v.advancePaused(t, state.Planning)
	v.resume(t)
	v.advance(t, state.PlanApproval)
}

func TestPauseWhileWaitingForUsage(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Usage = &Usage{PauseAt: 0.6}
	got := recordPauses(v.e.Usage)
	reset := time.Now().Add(time.Hour)
	v.e.Usage.update(&claude.RateLimitInfo{Status: "allowed", Windows: map[string]claude.Window{
		"five_hour": {Utilization: 0.7, ResetsAt: reset.Unix()},
	}}, time.Now())
	v.e.Sleep = func(ctx context.Context, _ time.Duration) error {
		v.pause(t)
		<-ctx.Done()
		return ctx.Err()
	}
	v.advancePaused(t, state.Planning)
	if len(v.fc.calls) != 0 || strings.Contains(got(), "resume") {
		t.Fatalf("%d calls, notices %q", len(v.fc.calls), got())
	}
	v.resume(t)
	v.e.Sleep = func(context.Context, time.Duration) error { return nil }
	v.advance(t, state.PlanApproval)
}

func TestPauseJustBeforeMerge(t *testing.T) {
	for _, moved := range []bool{false, true} { // main moves on during the pause
		v := newEnv(t, nil)
		v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
		v.pauseDuring(t, "commit_message")
		s := v.advancePaused(t, state.Merging)
		if v.host.merged != 0 || s.MergeSummary != "Added the flag." {
			t.Fatalf("merged %d times, summary %q", v.host.merged, s.MergeSummary)
		}
		v.advancePaused(t, state.Merging)
		want := 1
		if moved {
			want = 2 // the summary is out of date
			pushToMain(t, v, "unrelated.txt", "x\n")
		}
		v.resume(t)
		s = v.advance(t, state.Done)
		if v.host.merged != 1 || v.fc.count["commit_message"] != want || v.host.subject != "SA-1 - CLI - Added the flag" || s.MergeSummary != "" {
			t.Fatalf("main moved %v: merged %d times as %q, counts %v, left %q", moved, v.host.merged, v.host.subject, v.fc.count, s.MergeSummary)
		}
	}
}

func TestPauseWhileWaitingForMergeLock(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan = "auto"
	s := v.advance(t, state.CodeApproval)
	s.State = state.Merging
	lock := &sync.Mutex{}
	lock.Lock() // another task merges
	v.e.mergeLocks.Store(v.e.repoDir(v.t), lock)
	done := make(chan error, 1)
	go func() { done <- v.e.merge(context.Background(), v.t, s) }()
	v.pause(t)
	lock.Unlock()
	if err := <-done; !errors.Is(err, ErrPaused) {
		t.Fatalf("got %v, want ErrPaused", err)
	}
	if v.fc.count["commit_message"] != 0 || v.host.merged != 0 || s.State != state.Merging {
		t.Fatalf("counts %v, merged %d times, state %s", v.fc.count, v.host.merged, s.State)
	}
}

func TestDecisionWhilePaused(t *testing.T) {
	v := newEnv(t, nil)
	v.advance(t, state.PlanApproval)
	v.pause(t)
	v.decide(state.PlanApproval, true, "")
	v.advancePaused(t, state.PlanApproval)
	if ok, _ := v.e.Store.HasDecision(v.t.ID, state.PlanApproval); !ok {
		t.Fatal("the decision was used while paused")
	}
	v.resume(t)
	v.advance(t, state.CodeApproval)
}
