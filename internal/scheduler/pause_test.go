package scheduler

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/state"
)

func openStore(t *testing.T, proj string) *state.Store {
	t.Helper()
	st, err := state.Open(filepath.Join(config.SMCDir(proj), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func viewOf(t *testing.T, p *Project, id string) TaskView {
	t.Helper()
	for _, v := range p.Snapshot().Tasks {
		if v.Task.ID == id {
			return v
		}
	}
	t.Fatalf("no task %s", id)
	return TaskView{}
}

func TestPauseLeavesOtherProjectsAlone(t *testing.T) {
	paused, fc, sh := newProject(t, "auto", map[string]string{"A": ""})
	other, _, _ := newProject(t, "auto", map[string]string{"Z": ""})
	if err := openStore(t, paused).Pause(time.Now()); err != nil {
		t.Fatal(err)
	}
	h := &Hub{Shared: sh}
	ctx, cancel := context.WithCancel(context.Background())
	h.Start(ctx, []string{paused, other})
	defer h.Wait()
	defer cancel()
	for deadline := time.Now().Add(20 * time.Second); states(t, h.Project("proj-2"))["Z"] != state.Done; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the other project: %v", states(t, h.Project("proj-2")))
		}
	}
	if got := states(t, h.Project("proj"))["A"]; got != state.New || fc.count("A/plan") != 0 {
		t.Fatalf("A is %s, planned %d times", got, fc.count("A/plan"))
	}
	if h.Project("proj").Snapshot().Pause == nil || h.Project("proj-2").Snapshot().Pause != nil {
		t.Fatal("only the first project is paused")
	}
}

func TestRunningStepFinishesWhilePaused(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": ""})
	var p *Project
	sh.Claude = claudeFunc(func(ctx context.Context, st claude.Step) (*claude.Result, error) {
		if strings.HasSuffix(st.LogPath, "-plan.jsonl") {
			if err := p.Pause(); err != nil {
				t.Error(err)
			}
			if snap := p.Snapshot(); snap.Running != 1 || snap.Tasks[0].Paused {
				t.Errorf("while finishing: %+v", snap)
			}
		}
		return fc.Run(ctx, st)
	})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	settle(t, p)
	v := viewOf(t, p, "A")
	if v.State.State != state.PlanReview || !v.Paused || v.NeedsMe || v.Running || fc.count("A/plan") != 1 || fc.count("A/plan_review") != 0 {
		t.Fatalf("after the plan: %+v in %s, calls %v", v, v.State.State, fc.calls)
	}
	if log := strings.Join(p.Snapshot().Log, "\n"); strings.Contains(log, "error") {
		t.Fatalf("a pause is not an error:\n%s", log)
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	if v := viewOf(t, p, "A"); v.State.State != state.PlanApproval || v.Paused || fc.count("A/plan") != 1 {
		t.Fatalf("after Resume: %+v", v)
	}
}

func TestPauseSurvivesRestart(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A"})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { p.Close() }()
	settle(t, p)
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	if v := viewOf(t, p, "A"); v.Paused || !v.NeedsMe {
		t.Fatalf("an open gate still needs me: %+v", v)
	}
	if err := p.Decide("A", true, "", ""); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		settle(t, p)
		if v := viewOf(t, p, "A"); v.State.State != state.PlanApproval || !v.Decision || !v.Paused || v.NeedsMe {
			t.Fatalf("approved while paused: %+v", v)
		}
		ws, _ := p.Store.Waits("A")
		if len(ws) != 1 || ws[0].Why != state.PausedByYou || !ws[0].End.IsZero() {
			t.Fatalf("want one open wait, got %+v", ws)
		}
		if ws, _ := p.Store.Waits("B"); len(ws) != 0 || viewOf(t, p, "B").Paused {
			t.Fatalf("B has not started: %+v", ws)
		}
		p.Close()
		if p, err = Open(proj, sh); err != nil {
			t.Fatal(err)
		}
	}
	if fc.count("A/code") != 0 {
		t.Fatal("A was coded while paused")
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	if got := states(t, p)["A"]; got != state.CodeApproval {
		t.Fatalf("after Resume: %s", got)
	}
	if ws, _ := p.Store.Waits("A"); len(ws) != 1 || ws[0].End.IsZero() {
		t.Fatalf("the wait should end: %+v", ws)
	}
}

func TestRetryAndCancelWhilePaused(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": ""})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	settle(t, p)
	a, _ := p.Store.Get("A")
	a.State, a.StuckFrom, a.Reason = state.NeedsMe, state.PlanReview, "x"
	p.Store.Put(a)
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := p.Retry("A", ""); err != nil {
		t.Fatal(err)
	}
	if err := p.Cancel("B"); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	if got := states(t, p); got["A"] != state.PlanReview || got["B"] != state.Cancelled || fc.count("A/plan_review") != 1 {
		t.Fatalf("while paused: %v, calls %v", got, fc.calls)
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	if got := states(t, p); got["A"] != state.PlanApproval || fc.count("A/plan_review") != 2 {
		t.Fatalf("after Resume: %v, calls %v", got, fc.calls)
	}
}

// Approved and the blocker merged: only the pause holds it.
func TestPausedWithMergedBlocker(t *testing.T) {
	proj, _, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A"})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.Store.Put(&state.Task{ID: "A", State: state.Coding})
	p.Store.Put(&state.Task{ID: "B", State: state.PlanApproved})
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	if viewOf(t, p, "B").Paused {
		t.Fatal("B waits for A, not for me")
	}
	p.Store.Put(&state.Task{ID: "A", State: state.Done})
	if !viewOf(t, p, "B").Paused {
		t.Fatal("only the pause holds B")
	}
}

func TestNewProjectWaitsForStart(t *testing.T) {
	proj, fc, sh := newUnstarted(t, "auto", map[string]string{"A": "", "B": "NOPE", "C": ""})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	settle(t, p)
	if snap := p.Snapshot(); snap.Pause == nil || !snap.Pause.New || len(snap.Tasks) != 3 {
		t.Fatalf("snapshot: %+v", snap)
	}
	if v := viewOf(t, p, "B"); v.Problem != "depends on unknown task NOPE" || !v.NeedsMe {
		t.Fatalf("B: %+v", v)
	}

	// Task files can still change.
	writeTask(t, proj, "D", "A", "Do D")
	writeTask(t, proj, "B", "A", "Do B")
	os.Remove(filepath.Join(config.SMCDir(proj), "tasks", "C.md"))
	settle(t, p)
	got := states(t, p)
	if len(got) != 3 || got["A"] != state.New || got["B"] != state.New || got["D"] != state.New || viewOf(t, p, "B").Problem != "" {
		t.Fatalf("after the edits: %v", got)
	}
	ws, _ := p.Store.Waits("A")
	_, err = os.Stat(filepath.Join(config.SMCDir(proj), "worktrees"))
	if len(fc.calls) != 0 || len(ws) != 0 || !os.IsNotExist(err) {
		t.Fatalf("something ran: calls %v, waits %+v, worktrees %v", fc.calls, ws, err)
	}

	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	for id, st := range states(t, p) {
		if st != state.Done {
			t.Errorf("%s is %s after Start", id, st)
		}
	}
}

// A state.db from before the pause existed, with a task in it.
func TestUpgradeKeepsRunning(t *testing.T) {
	proj, _, sh := newUnstarted(t, "manual", map[string]string{"A": ""})
	db, err := sql.Open("sqlite", filepath.Join(config.SMCDir(proj), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE tasks (id TEXT PRIMARY KEY, data TEXT NOT NULL, updated_at TEXT NOT NULL);
		INSERT INTO tasks VALUES ('OLD', '{"id":"OLD","state":"done"}', '2026-12-16T12:00:00Z');
		PRAGMA user_version = 2;`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	settle(t, p)
	if got := states(t, p)["A"]; got != state.PlanApproval || p.Snapshot().Pause != nil {
		t.Fatalf("A is %s, pause %+v", got, p.Snapshot().Pause)
	}
}

// `smc pause` in a terminal while `smc serve` runs.
func TestPauseFromTerminalIsSignalled(t *testing.T) {
	proj, _, sh := newProject(t, "manual", nil)
	signals := 0
	sh.Changed = func(string) { signals++ }
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	other := openStore(t, proj)
	p.Tick(context.Background())
	for i, do := range []func(time.Time) error{other.Pause, other.Resume} {
		if err := do(time.Now()); err != nil {
			t.Fatal(err)
		}
		p.Tick(context.Background())
		p.Tick(context.Background())
		if signals != i+1 {
			t.Fatalf("%d signals after change %d", signals, i+1)
		}
	}
}
