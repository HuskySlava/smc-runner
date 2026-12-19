package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/config"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
)

// reopen restarts smc on the project, with these jira: settings.
func (v *jiraEnv) reopen(t *testing.T, jira string) {
	t.Helper()
	v.p.Close()
	yaml := "repos:\n  app: {host: github}\njira: {" + jira + "}\n"
	if err := os.WriteFile(filepath.Join(config.SMCDir(v.proj), "project.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Open(v.proj, v.sh)
	if err != nil {
		t.Fatal(err)
	}
	v.p = p
}

// settle lets everything run that can, then the moves it made due.
func (v *jiraEnv) settle(t *testing.T) {
	t.Helper()
	settle(t, v.p)
	settle(t, v.p)
}

// pass approves the gate for the tasks and lets them run.
func (v *jiraEnv) pass(t *testing.T, gate string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if got := states(t, v.p)[id]; got != gate {
			t.Fatalf("%s is %q, want it at %s", id, got, gate)
		}
		approve(v.p, id, gate)
	}
	v.settle(t)
}

func (v *jiraEnv) wantMoves(t *testing.T, want ...string) {
	t.Helper()
	v.fj.mu.Lock()
	defer v.fj.mu.Unlock()
	if !slices.Equal(v.fj.moves, want) {
		t.Fatalf("moves %v, want %v", v.fj.moves, want)
	}
}

func (v *jiraEnv) events(t *testing.T, id string) []string {
	t.Helper()
	ev, err := v.p.Store.AllEvents(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ev {
		if e.Kind == "jira" {
			out = append(out, e.Detail)
		}
	}
	return out
}

func TestJiraMoves(t *testing.T) {
	v := newJiraProject(t, nil)
	v.reopen(t, "merged_status: done")
	v.settle(t)
	v.wantMoves(t) // not while planning
	v.pass(t, state.PlanApproval, "J")
	v.wantState(t, state.CodeApproval)
	v.wantMoves(t, "In Progress", "In Review")
	if got := v.view(t).Jira.Status; got != "In Review" {
		t.Fatalf("saved status %q", got)
	}
	v.pass(t, state.CodeApproval, "J")
	v.wantState(t, state.Done)
	v.wantMoves(t, "In Progress", "In Review", "Done")
	tv := v.view(t)
	if tv.Jira.Status != "Done" || tv.Note != "" {
		t.Fatalf("status %q, note %q", tv.Jira.Status, tv.Note)
	}
	if ev, want := v.events(t, "J"), []string{"CT-1: To Do → In Progress", "CT-1: In Progress → In Review", "CT-1: In Review → done"}; !slices.Equal(ev, want) {
		t.Fatalf("events %v", ev)
	}
}

func TestRenamedJiraStatuses(t *testing.T) {
	v := newJiraProject(t, nil)
	v.reopen(t, "start_status: doing, review_status: qa")
	v.settle(t)
	v.pass(t, state.PlanApproval, "J")
	v.pass(t, state.CodeApproval, "J")
	v.wantState(t, state.Done)
	v.wantMoves(t, "Doing", "QA")
}

func TestJiraMovesOff(t *testing.T) {
	v := newJiraProject(t, nil)
	v.reopen(t, "start_status: off, review_status: OFF")
	v.settle(t)
	v.pass(t, state.PlanApproval, "J")
	v.pass(t, state.CodeApproval, "J")
	v.wantState(t, state.Done)
	v.reopen(t, "merged_status: Done") // too late for J
	v.settle(t)
	if n := v.fj.count("CT-1"); len(v.fj.tries) != 0 || n != 1 || len(v.events(t, "J")) != 0 {
		t.Fatalf("tries %v, reads %d (want only the plan's), events %v", v.fj.tries, n, v.events(t, "J"))
	}
}

func TestJiraMovesOnlyOnce(t *testing.T) {
	v := newJiraProject(t, nil)
	v.settle(t)
	v.pass(t, state.PlanApproval, "J")
	v.fj.change(func() { v.fj.status = "To Do" }) // I put it back by hand: smc leaves it
	check := func(what string) {
		t.Helper()
		v.settle(t)
		v.wantState(t, state.CodeApproval)
		v.wantMoves(t, "In Progress", "In Review")
		if n := len(v.events(t, "J")); n != 2 {
			t.Fatalf("after %s: %d events", what, n)
		}
	}
	if err := v.p.Decide("J", false, "rename x", ""); err != nil {
		t.Fatal(err)
	}
	check("my decline")
	if v.fc.count("J/code") != 2 {
		t.Fatal("there was no fix round")
	}

	s, _ := v.p.Store.Get("J")
	s.StuckFrom, s.State, s.Reason = state.Coding, state.NeedsMe, "x"
	v.p.Store.Put(s)
	if err := v.p.Retry("J", "try harder"); err != nil {
		t.Fatal(err)
	}
	check("a retry")

	v.reopen(t, "")
	check("a restart")
}

func TestTwoTasksOnOneJiraIssue(t *testing.T) {
	v := newJiraProject(t, nil)
	writeJiraTask(t, v.proj, "K", "CT-1")
	v.reopen(t, "merged_status: Done")
	v.settle(t)
	v.pass(t, state.PlanApproval, "J")
	v.wantMoves(t, "In Progress") // K isn't ready for review
	v.pass(t, state.PlanApproval, "K")
	v.wantMoves(t, "In Progress", "In Review")
	v.pass(t, state.CodeApproval, "J")
	v.wantState(t, state.Done)
	v.wantMoves(t, "In Progress", "In Review")
	v.pass(t, state.CodeApproval, "K")
	v.wantMoves(t, "In Progress", "In Review", "Done")
	if got := v.view(t).Jira.Status; got != "Done" {
		t.Fatalf("J, merged before the move, shows %q", got)
	}
}

func TestTwoTasksMoveJiraTogether(t *testing.T) {
	v := newJiraProject(t, nil)
	writeJiraTask(t, v.proj, "K", "CT-1")
	v.reopen(t, "merged_status: Done")
	v.settle(t)
	v.pass(t, state.PlanApproval, "J", "K")
	v.pass(t, state.CodeApproval, "J", "K")
	if got := states(t, v.p); got["J"] != state.Done || got["K"] != state.Done {
		t.Fatalf("states %v", got)
	}
	v.wantMoves(t, "In Progress", "In Review", "Done")
	if len(v.fj.tries) != 3 {
		t.Fatalf("tries %v", v.fj.tries)
	}
}

func TestCancelledTaskDoesNotHoldJiraBack(t *testing.T) {
	v := newJiraProject(t, nil)
	writeJiraTask(t, v.proj, "K", "CT-1")
	v.settle(t)
	v.pass(t, state.PlanApproval, "J")
	v.wantMoves(t, "In Progress")
	if err := v.p.Cancel("K"); err != nil {
		t.Fatal(err)
	}
	v.settle(t)
	v.wantMoves(t, "In Progress", "In Review")
}

func TestRefusedJiraMove(t *testing.T) {
	v := newJiraProject(t, nil)
	v.fj.allowed = []string{"In Progress", "QA"}
	v.settle(t)
	v.pass(t, state.PlanApproval, "J")
	v.recheck(t)
	v.pass(t, state.CodeApproval, "J")
	v.wantState(t, state.Done)
	v.wantMoves(t, "In Progress")
	ev := v.events(t, "J")
	if len(v.fj.tries) != 2 || len(ev) != 2 || !strings.HasPrefix(ev[1], "warning: ") || !strings.Contains(ev[1], "it can move to: In Progress, QA") {
		t.Fatalf("tries %v, events %v", v.fj.tries, ev)
	}
	if n := v.view(t).Note; n != "" {
		t.Fatalf("note %q", n)
	}
}

func TestJiraDownDuringMoves(t *testing.T) {
	for _, restart := range []bool{false, true} {
		v := newJiraProject(t, nil)
		v.reopen(t, "merged_status: Done")
		v.settle(t)
		v.fj.change(func() { v.fj.errs["CT-1"] = errDown })
		v.pass(t, state.PlanApproval, "J")
		v.pass(t, state.CodeApproval, "J")
		v.wantState(t, state.Done)
		v.settle(t)
		if n := v.fj.count("CT-1"); n != 2 {
			t.Fatalf("reads = %d, want the plan's and one try until the next is due", n)
		}
		if n := v.view(t).Note; !strings.Contains(n, "Jira move is waiting, trying again by itself: "+errDown.Error()) {
			t.Fatalf("note %q", n)
		}
		v.clk.add(pipeline.JiraRetry)
		v.settle(t)
		if n := v.fj.count("CT-1"); n != 3 || len(v.fj.tries) != 0 {
			t.Fatalf("reads = %d, tries %v", n, v.fj.tries)
		}

		v.fj.change(func() { delete(v.fj.errs, "CT-1") })
		if restart {
			v.reopen(t, "merged_status: Done") // due right away
		} else {
			v.clk.add(pipeline.JiraRetry)
		}
		v.settle(t)
		v.wantMoves(t, "In Progress", "In Review", "Done")
		if tv := v.view(t); tv.Note != "" || tv.Jira.Status != "Done" {
			t.Fatalf("note %q, status %q", tv.Note, tv.Jira.Status)
		}
	}
}

func TestUnreadableJiraKeepsMoveDue(t *testing.T) {
	v := newJiraProject(t, nil)
	v.settle(t)
	v.fj.change(func() { v.fj.errs["CT-1"] = errNotFound })
	v.pass(t, state.PlanApproval, "J")
	v.clk.add(pipeline.JiraRetry)
	v.settle(t)
	if n := v.fj.count("CT-1"); n != 2 {
		t.Fatalf("reads = %d: an error I must fix is tried less often", n)
	}
	v.fj.change(func() { delete(v.fj.errs, "CT-1") })
	v.recheck(t)
	v.wantMoves(t, "In Progress", "In Review")
}

func TestSlowJiraMoveDoesNotHoldUpTheTask(t *testing.T) {
	v := newJiraProject(t, nil)
	v.settle(t)
	block := make(chan struct{})
	v.fj.change(func() { v.fj.block = block })
	tickUntil := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); states(t, v.p)["J"] != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("J is held up: %v", states(t, v.p))
			}
			v.p.Tick(context.Background())
		}
	}
	approve(v.p, "J", state.PlanApproval)
	tickUntil(state.CodeApproval)
	approve(v.p, "J", state.CodeApproval)
	tickUntil(state.Done)
	close(block)
	v.settle(t)
	v.wantMoves(t, "In Progress", "In Review")
}

func TestBrokenTaskFileHoldsJiraReview(t *testing.T) {
	v := newJiraProject(t, nil)
	v.settle(t)
	bad := filepath.Join(config.SMCDir(v.proj), "tasks", "bad.md")
	if err := os.WriteFile(bad, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	v.pass(t, state.PlanApproval, "J")
	v.wantState(t, state.CodeApproval)
	v.wantMoves(t, "In Progress")
	writeJiraTask(t, v.proj, "bad", "CT-2")
	v.settle(t)
	v.wantMoves(t, "In Progress", "In Review")
}

func TestOldDoneTaskMovesNothing(t *testing.T) {
	v := newJiraProject(t, nil)
	v.reopen(t, "merged_status: Done")
	if err := v.p.Store.Put(&state.Task{ID: "J", State: state.Done}); err != nil {
		t.Fatal(err)
	}
	v.settle(t)
	if n := v.fj.count("CT-1"); n != 0 || len(v.fj.tries) != 0 {
		t.Fatalf("reads %d, tries %v", n, v.fj.tries)
	}
}

// An open page refreshes on a signal, so the last one must come after the
// change is there to see.
func TestJiraMoveSignals(t *testing.T) {
	v := newJiraProject(t, nil)
	var note, status string // at the last signal
	v.sh.Changed = func(string) {
		tv := v.view(t)
		note, status = tv.Note, tv.Jira.Status
	}
	v.reopen(t, "")
	s := &state.Task{ID: "J", State: state.Coding}
	s.Reach(state.StageCoding)
	v.p.Store.Put(s)

	const waits = "Jira move is waiting"
	v.fj.errs["CT-1"] = errDown
	v.p.MoveJira(context.Background(), false)
	if !strings.Contains(note, waits) {
		t.Fatalf("the wait was not signalled: note %q", note)
	}
	delete(v.fj.errs, "CT-1")
	v.p.MoveJira(context.Background(), true)
	if status != "In Progress" || strings.Contains(note, waits) {
		t.Fatalf("the move was not signalled: status %q, note %q", status, note)
	}
}

func TestMoveJiraWithoutTick(t *testing.T) {
	v := newJiraProject(t, nil)
	s := &state.Task{ID: "J", State: state.Coding}
	s.Reach(state.StageCoding)
	v.p.Store.Put(s)
	v.fj.errs["CT-1"] = errDown
	ctx := context.Background()
	v.p.MoveJira(ctx, false)
	v.fj.change(func() { delete(v.fj.errs, "CT-1") })
	v.p.MoveJira(ctx, false)
	v.wantMoves(t) // not due yet
	v.p.MoveJira(ctx, true)
	v.wantMoves(t, "In Progress")
}
