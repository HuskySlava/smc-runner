package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"smc-runner/internal/claude"
	"smc-runner/internal/jira"
	"smc-runner/internal/state"
)

// fakeJira serves one issue, or err.
type fakeJira struct {
	mu    sync.Mutex
	issue jira.Issue
	err   error
	reads int

	allowed []jira.Status // where the issue can move
	moves   []string
	lost    bool // moves work, but the answer gets lost
}

func (f *fakeJira) Transitions(context.Context, string) ([]jira.Transition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	var out []jira.Transition
	for _, s := range f.allowed {
		out = append(out, jira.Transition{Name: "to " + s.Name, To: s})
	}
	return out, nil
}

func (f *fakeJira) Move(_ context.Context, key, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves = append(f.moves, status)
	if f.err != nil {
		return f.err
	}
	for _, s := range f.allowed {
		if strings.EqualFold(s.Name, status) {
			f.issue.Status = s
			if f.lost {
				return errDown
			}
			return nil
		}
	}
	return fmt.Errorf("jira %s can't move to %q", key, status)
}

func (f *fakeJira) Issue(_ context.Context, key string) (*jira.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	is := f.issue
	is.Key, is.URL = key, "https://jira.example/browse/"+key
	return &is, nil
}

func (f *fakeJira) set(desc string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issue.Description, f.err = desc, err
}

var errDown = fmt.Errorf("%w: CT-1: HTTP 503", jira.ErrUnavailable)

func newJiraEnv(t *testing.T) (*env, *fakeJira) {
	t.Helper()
	v := newEnv(t, nil)
	f := &fakeJira{issue: jira.Issue{Summary: "Login page", Description: "Add it.\n## Plan\nFast.", Status: jira.Status{Name: "To Do"}}}
	v.e.Jira = f
	v.t.Jira, v.t.Body, v.t.Hash = "CT-1", "", "h1"
	return v, f
}

func TestJiraTextInEveryPrompt(t *testing.T) {
	v, f := newJiraEnv(t)
	v.t.Body = "Only for admins."
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	v.fc.byStep["plan"] = func(claude.Step, int) *claude.Result {
		f.set("Changed midway.", nil)
		return &claude.Result{Text: "plan"}
	}
	s := v.advance(t, state.Done)
	if len(v.fc.calls) != 5 {
		t.Fatalf("calls = %d, want 5", len(v.fc.calls))
	}
	for _, c := range v.fc.calls {
		for _, want := range []string{
			"Only for admins.", "## From Jira: CT-1", "the task file wins",
			"> Title: Login page\n> \n> Add it.\n> ## Plan\n> Fast.",
		} {
			if !strings.Contains(c.Prompt, want) {
				t.Errorf("%s: want %q in:\n%s", c.LogPath, want, c.Prompt)
			}
		}
		if strings.Contains(c.Prompt, "Changed midway") {
			t.Errorf("%s: must use the saved copy:\n%s", c.LogPath, c.Prompt)
		}
	}
	if s.Jira == nil || s.Jira.Status != "To Do" || s.Jira.URL == "" || s.Jira.ReadAt.IsZero() || f.reads != 1 {
		t.Fatalf("saved %+v after %d reads", s.Jira, f.reads)
	}
}

func TestNoJiraTextWithoutLink(t *testing.T) {
	v, f := newJiraEnv(t)
	v.t.Jira, v.t.Body = "", "Add a flag."
	v.advance(t, state.PlanApproval)
	for _, c := range v.fc.calls {
		if strings.Contains(c.Prompt, "Jira") {
			t.Errorf("%s: no link, but the prompt has:\n%s", c.LogPath, c.Prompt)
		}
	}
	if f.reads != 0 {
		t.Fatalf("reads = %d", f.reads)
	}
}

func TestJiraEmptyDescription(t *testing.T) {
	v, f := newJiraEnv(t)
	f.set(" \n", nil)
	v.advance(t, state.PlanApproval)
	if p := v.fc.calls[0].Prompt; !strings.Contains(p, "> (no description)") {
		t.Fatalf("prompt:\n%s", p)
	}
}

func TestJiraDownThenRecovers(t *testing.T) {
	v, f := newJiraEnv(t)
	f.set("", errDown)
	v.advance(t, state.Planning)
	v.advance(t, state.Planning)
	if len(v.fc.calls) != 0 || f.reads != 2 {
		t.Fatalf("calls = %d, reads = %d", len(v.fc.calls), f.reads)
	}
	waits := 0
	ev, _ := v.e.Store.Events(v.t.ID, 20)
	for _, e := range ev {
		if e.Kind == "jira" {
			waits++
		}
	}
	if waits != 1 {
		t.Fatalf("want one waiting event, got %+v", ev)
	}
	f.set("Back.", nil)
	v.advance(t, state.PlanApproval)
	if p := v.fc.calls[0].Prompt; !strings.Contains(p, "> Back.") {
		t.Fatalf("prompt:\n%s", p)
	}
}

func TestReplanWhileJiraIsDownUsesSavedCopy(t *testing.T) {
	v, f := newJiraEnv(t)
	s := v.advance(t, state.PlanApproval)
	f.set("", errDown)
	if err := Replan(v.e.Store, s, "test"); err != nil {
		t.Fatal(err)
	}
	s = v.advance(t, state.PlanApproval)
	if v.fc.count["plan"] != 2 || s.PlanVersion != 2 || !strings.Contains(v.fc.calls[2].Prompt, "> Add it.") {
		t.Fatalf("version %d, prompt:\n%s", s.PlanVersion, v.fc.calls[2].Prompt)
	}
}

func TestPermanentJiraErrorGoesToMe(t *testing.T) {
	v, f := newJiraEnv(t)
	retry := func() {
		s, _ := v.e.Store.Get(v.t.ID)
		s.State, s.Reason = s.StuckFrom, ""
		v.e.Store.Put(s)
	}
	f.set("", errors.New("jira CT-1: not found"))
	if s := v.advance(t, state.NeedsMe); s.Reason != "jira CT-1: not found" || s.StuckFrom != state.Planning {
		t.Fatalf("got %+v", s)
	}
	v.e.Jira = nil
	retry()
	if s := v.advance(t, state.NeedsMe); !strings.Contains(s.Reason, "jira is not configured") {
		t.Fatalf("reason %q", s.Reason)
	}
	if len(v.fc.calls) != 0 {
		t.Fatalf("no AI step should run, got %d", len(v.fc.calls))
	}
	v.e.Jira = f
	f.set("Fixed.", nil)
	retry()
	v.advance(t, state.PlanApproval)
}

func TestCancelledJiraReadIsNotSaved(t *testing.T) {
	v, f := newJiraEnv(t)
	v.advance(t, state.PlanApproval)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.set("", errDown)
	if _, err := v.e.CheckJira(ctx, v.t); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if c, _ := v.e.Store.JiraCheck(v.t.ID); c.Err != "" || c.Issue == nil {
		t.Fatalf("got %+v", c)
	}
}
