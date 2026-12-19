package pipeline

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/jira"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

var (
	toDo       = jira.Status{Name: "To Do", Category: "new"}
	inProgress = jira.Status{Name: "In Progress", Category: "indeterminate"}
	inReview   = jira.Status{Name: "In Review", Category: "indeterminate"}
	doneSt     = jira.Status{Name: "Done", Category: "done"}
	closed     = jira.Status{Name: "Closed", Category: "done"}
)

// newMoveEnv has the task at a milestone, with the earlier moves done.
func newMoveEnv(t *testing.T, stage int, status jira.Status) (*env, *fakeJira) {
	t.Helper()
	v, f := newJiraEnv(t)
	v.e.Now = time.Now
	v.e.Proj.Jira.MergedStatus = "Done"
	f.issue.Status = status
	f.allowed = []jira.Status{toDo, inProgress, inReview, doneSt, closed}
	s := &state.Task{ID: v.t.ID, State: state.Coding}
	for st := state.StageCoding; st <= stage; st++ {
		s.Reach(st)
		if st < stage {
			if err := v.e.Store.FinishJiraMove([]string{s.ID}, st, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := v.e.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	return v, f
}

func (v *env) moveJira() error {
	return v.e.MoveJira(context.Background(), "CT-1", []*task.Task{v.t}, true)
}

func (v *env) jiraEvents(t *testing.T) []string {
	t.Helper()
	ev, err := v.e.Store.AllEvents(v.t.ID)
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

func TestStageIsSaved(t *testing.T) {
	v := newEnv(t, nil)
	if s := v.advance(t, state.PlanApproval); s.Stage != 0 {
		t.Fatalf("planning: stage %d", s.Stage)
	}
	v.decide(state.PlanApproval, true, "")
	var during []int
	v.fc.byStep["code_review"] = func(_ claude.Step, n int) *claude.Result {
		s, _ := v.e.Store.Get(v.t.ID)
		during = append(during, s.Stage)
		if n == 1 {
			return decline("fix it")
		}
		return approve()
	}
	if s := v.advance(t, state.CodeApproval); s.Stage != state.StageReview {
		t.Fatalf("AI approved: stage %d", s.Stage)
	}
	v.decide(state.CodeApproval, false, "rename x")
	if s := v.advance(t, state.CodeApproval); s.Stage != state.StageReview {
		t.Fatalf("after my decline: stage %d", s.Stage)
	}
	if want := []int{1, 1, 2}; !reflect.DeepEqual(during, want) {
		t.Fatalf("stages during the AI reviews: %v, want %v", during, want)
	}
	v.decide(state.CodeApproval, true, "")
	if s := v.advance(t, state.Done); s.Stage != state.StageMerged || s.OldStage != 0 {
		t.Fatalf("merged: %+v", s)
	}
}

func TestStageWithAutoApprovals(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	review := 0
	v.fc.byStep["commit_message"] = func(claude.Step, int) *claude.Result {
		s, _ := v.e.Store.Get(v.t.ID)
		review = s.Stage
		return structured(map[string]string{"summary": "Added the flag."})
	}
	s := v.advance(t, state.Done)
	if review != state.StageReview || s.Stage != state.StageMerged || s.OldStage != 0 {
		t.Fatalf("stage %d while merging, then %+v", review, s)
	}
}

func TestJiraMoveGuards(t *testing.T) {
	for _, tt := range []struct {
		name   string
		stage  int
		from   jira.Status
		merged string
		want   []string // moves asked for
	}{
		{"start", state.StageCoding, toDo, "Done", []string{"In Progress"}},
		{"start, further along", state.StageCoding, inReview, "Done", nil},
		{"start, done", state.StageCoding, doneSt, "Done", nil},
		{"start, there in other casing", state.StageCoding, jira.Status{Name: "IN PROGRESS", Category: "new"}, "Done", nil},
		{"review", state.StageReview, inProgress, "Done", []string{"In Review"}},
		{"review, done", state.StageReview, closed, "Done", nil},
		{"review, there", state.StageReview, inReview, "Done", nil},
		{"merged", state.StageMerged, inReview, "done", []string{"done"}},
		{"merged, from done back", state.StageMerged, doneSt, "In Review", nil},
		{"merged, from done to done", state.StageMerged, doneSt, "Closed", []string{"Closed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, f := newMoveEnv(t, tt.stage, tt.from)
			v.e.Proj.Jira.MergedStatus = tt.merged
			for range 2 { // the second call finds nothing to do
				if err := v.moveJira(); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(f.moves, tt.want) {
				t.Fatalf("moves %v, want %v", f.moves, tt.want)
			}
			if ev := v.jiraEvents(t); len(ev) != len(tt.want) {
				t.Fatalf("events %v", ev)
			}
			if m, err := v.e.NextJiraMove("CT-1", []*task.Task{v.t}, true); m != nil || err != nil {
				t.Fatalf("still due: %+v %v", m, err)
			}
		})
	}
}

func TestJiraMoveWithLostAnswer(t *testing.T) {
	v, f := newMoveEnv(t, state.StageCoding, toDo)
	f.lost = true
	if err := v.moveJira(); !errors.Is(err, jira.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if err := v.moveJira(); err != nil {
		t.Fatal(err)
	}
	if ev := v.jiraEvents(t); len(f.moves) != 1 || len(ev) != 1 || ev[0] != "CT-1: To Do → In Progress" {
		t.Fatalf("moves %v, events %v", f.moves, ev)
	}
	if c, _ := v.e.Store.JiraCheck(v.t.ID); c.Issue == nil || c.Issue.Status != "In Progress" {
		t.Fatalf("saved %+v", c)
	}

	// Someone moved it on before smc looked again.
	v, f = newMoveEnv(t, state.StageCoding, toDo)
	f.lost = true
	v.moveJira()
	f.issue.Status = jira.Status{Name: "Backlog", Category: "new"}
	if err := v.moveJira(); err != nil {
		t.Fatal(err)
	}
	if len(f.moves) != 1 || f.issue.Status.Name != "Backlog" {
		t.Fatalf("moves %v, now in %s", f.moves, f.issue.Status.Name)
	}
}

func TestCancelledJiraMoveStaysDue(t *testing.T) {
	v, f := newMoveEnv(t, state.StageCoding, toDo)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.err = errors.New("jira CT-1: cancelled")
	if err := v.e.MoveJira(ctx, "CT-1", []*task.Task{v.t}, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	f.err = nil
	if err := v.moveJira(); err != nil || len(f.moves) != 1 {
		t.Fatalf("moves %v, %v", f.moves, err)
	}
}

func TestJiraMoveNotConfigured(t *testing.T) {
	v, _ := newMoveEnv(t, state.StageCoding, toDo)
	v.e.Jira = nil
	if err := v.moveJira(); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
	if m, _ := v.e.NextJiraMove("CT-1", []*task.Task{v.t}, true); m == nil {
		t.Fatal("the move should stay due")
	}
}

// A PR that was ready before this version and merges now must not go to review.
func TestJiraMovesOfOldTasks(t *testing.T) {
	v, f := newMoveEnv(t, 0, toDo)
	s := &state.Task{ID: v.t.ID, State: state.Merging}
	s.Reach(state.StageMerged)
	s.State = state.Done
	if err := v.e.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	if err := v.moveJira(); err != nil || !reflect.DeepEqual(f.moves, []string{"Done"}) {
		t.Fatalf("moves %v, %v", f.moves, err)
	}
}
