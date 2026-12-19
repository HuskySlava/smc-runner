package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"smc-runner/internal/config"
	"smc-runner/internal/jira"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
)

// fakeJira answers every key with the same issue, unless the key has an error.
type fakeJira struct {
	mu     sync.Mutex
	desc   string
	status string
	errs   map[string]error
	reads  map[string]int
	block  chan struct{} // if set, reads wait for it to close

	allowed []string // where the issue can move
	tries   []string // moves asked for
	moves   []string // moves made
}

// boardStatuses maps each status of the fake board to its category.
var boardStatuses = map[string]string{
	"To Do": "new", "In Progress": "indeterminate", "Doing": "indeterminate",
	"In Review": "indeterminate", "QA": "indeterminate", "Done": "done",
}

func (f *fakeJira) Transitions(_ context.Context, key string) ([]jira.Transition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	var out []jira.Transition
	for _, s := range f.allowed {
		out = append(out, jira.Transition{Name: s, To: jira.Status{Name: s, Category: boardStatuses[s]}})
	}
	return out, nil
}

func (f *fakeJira) Move(_ context.Context, key, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tries = append(f.tries, status)
	if err := f.errs[key]; err != nil {
		return err
	}
	for _, s := range f.allowed {
		if strings.EqualFold(s, status) {
			f.status = s
			f.moves = append(f.moves, s)
			return nil
		}
	}
	return fmt.Errorf("jira %s can't move to %q; it can move to: %s", key, status, strings.Join(f.allowed, ", "))
}

func (f *fakeJira) Issue(ctx context.Context, key string) (*jira.Issue, error) {
	f.mu.Lock()
	f.reads[key]++
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	return &jira.Issue{Key: key, Summary: "Issue " + key, Description: f.desc,
		Status: jira.Status{Name: f.status, Category: boardStatuses[f.status]}, URL: "https://jira.example/browse/" + key}, nil
}

func (f *fakeJira) change(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeJira) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[key]
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var (
	errDown     = fmt.Errorf("%w: HTTP 503", jira.ErrUnavailable)
	errNotFound = errors.New("jira: not found (HTTP 404)")
)

func writeJiraTask(t *testing.T, proj, id, key string) {
	t.Helper()
	src := "---\nid: " + id + "\ntitle: T\nrepo: app\njira: " + key + "\n---\n"
	if err := os.WriteFile(filepath.Join(config.SMCDir(proj), "tasks", id+".md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

type jiraEnv struct {
	p    *Project
	proj string
	fc   *fakeClaude
	fj   *fakeJira
	clk  *fakeClock
	sh   Shared
}

// newJiraProject has task J linked to CT-1, plus the given plain tasks.
func newJiraProject(t *testing.T, tasks map[string]string) *jiraEnv {
	t.Helper()
	proj, fc, sh := newProject(t, "manual", tasks)
	writeJiraTask(t, proj, "J", "CT-1")
	fj := &fakeJira{desc: "Old text.", status: "To Do", errs: map[string]error{}, reads: map[string]int{},
		allowed: []string{"To Do", "In Progress", "Doing", "In Review", "QA", "Done"}}
	clk := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	sh.Jira, sh.JiraURL, sh.Now = fj, "https://jira.example", clk.now
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	v := &jiraEnv{p: p, proj: proj, fc: fc, fj: fj, clk: clk, sh: sh}
	t.Cleanup(func() { v.p.Close() })
	return v
}

// recheck lets the next check of the issue come due and be acted on.
func (v *jiraEnv) recheck(t *testing.T) {
	t.Helper()
	v.clk.add(pipeline.JiraEvery)
	settle(t, v.p)
	settle(t, v.p) // what a check saw is applied on the next pass
}

func (v *jiraEnv) view(t *testing.T) TaskView {
	t.Helper()
	for _, tv := range v.p.Snapshot().Tasks {
		if tv.Task.ID == "J" {
			return tv
		}
	}
	t.Fatal("no task J")
	return TaskView{}
}

// stale returns the reasons J was re-planned.
func (v *jiraEnv) stale(t *testing.T) []string {
	t.Helper()
	ev, err := v.p.Store.Events("J", 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ev {
		if e.Kind == "stale" {
			out = append(out, e.Detail)
		}
	}
	return out
}

func (v *jiraEnv) wantState(t *testing.T, want string) {
	t.Helper()
	if got := states(t, v.p)["J"]; got != want {
		t.Fatalf("J is %q, want %q", got, want)
	}
}

func TestJiraEditReplansOnce(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	v.wantState(t, state.PlanApproval)
	settle(t, v.p)
	if n := v.fj.count("CT-1"); n != 1 {
		t.Fatalf("reads = %d, want 1 until the next check is due", n)
	}

	v.fj.change(func() { v.fj.desc = "New text." })
	v.recheck(t)
	v.recheck(t)
	if got := v.stale(t); len(got) != 1 || got[0] != "Jira issue changed" {
		t.Fatalf("stale events: %v", got)
	}
	v.wantState(t, state.PlanApproval)
	s, _ := v.p.Store.Get("J")
	if v.fc.count("J/plan") != 2 || s.Jira.Description != "New text." {
		t.Fatalf("plans = %d, saved %+v", v.fc.count("J/plan"), s.Jira)
	}
}

func TestJiraStatusChangeOnlyShows(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	v.fj.change(func() { v.fj.status = "In Progress" })
	v.recheck(t)
	if got := v.stale(t); len(got) != 0 || v.fc.count("J/plan") != 1 {
		t.Fatalf("a status change must not re-plan: %v", got)
	}
	if j := v.view(t).Jira; j == nil || *j != (JiraView{Key: "CT-1", URL: "https://jira.example/browse/CT-1", Status: "In Progress"}) {
		t.Fatalf("view: %+v", j)
	}
}

func TestJiraEditAfterCodingIsANote(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	approve(v.p, "J", state.PlanApproval)
	settle(t, v.p)
	v.wantState(t, state.CodeApproval)
	if n := v.view(t).Note; n != "" {
		t.Fatalf("note %q", n)
	}

	v.fj.change(func() { v.fj.desc, v.fj.status = "New text.", "In Review" })
	v.recheck(t)
	v.wantState(t, state.CodeApproval)
	tv := v.view(t)
	if !strings.Contains(tv.Note, "Jira issue changed after coding started") || tv.Jira.Status != "In Review" || len(v.stale(t)) != 0 {
		t.Fatalf("note %q, jira %+v", tv.Note, tv.Jira)
	}

	// A broken token is only a note now, next to the other one.
	v.fj.change(func() { v.fj.errs["CT-1"] = errNotFound })
	v.recheck(t)
	v.wantState(t, state.CodeApproval)
	if n := v.view(t).Note; !strings.Contains(n, "change not applied; can't read Jira: "+errNotFound.Error()) {
		t.Fatalf("note %q", n)
	}

	// Merged: no more reads.
	approve(v.p, "J", state.CodeApproval)
	settle(t, v.p)
	v.wantState(t, state.Done)
	n := v.fj.count("CT-1")
	v.recheck(t)
	if got := v.fj.count("CT-1"); got != n {
		t.Fatalf("a merged task is still checked: %d reads, then %d", n, got)
	}
}

func TestJiraDownWaitsAndRecovers(t *testing.T) {
	v := newJiraProject(t, map[string]string{"A": ""})
	v.fj.errs["CT-1"] = errDown
	for range 5 {
		settle(t, v.p)
	}
	if got := states(t, v.p); got["A"] != state.PlanApproval || got["J"] != state.Planning {
		t.Fatalf("got %v", got)
	}
	if n := v.fj.count("CT-1"); n != 1 {
		t.Fatalf("reads = %d, want 1 until the retry is due", n)
	}
	tv := v.view(t)
	if !tv.JiraWait || tv.NeedsMe || !strings.Contains(tv.Note, "waiting for Jira") || tv.Jira.URL != "https://jira.example/browse/CT-1" {
		t.Fatalf("view %+v", tv)
	}

	v.fj.change(func() { delete(v.fj.errs, "CT-1") })
	v.clk.add(pipeline.JiraRetry)
	settle(t, v.p)
	v.wantState(t, state.PlanApproval)
	if tv := v.view(t); tv.JiraWait || tv.Note != "" {
		t.Fatalf("view %+v", tv)
	}
}

func TestSlowJiraDoesNotHoldUpOthers(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	block := make(chan struct{})
	v.fj.change(func() { v.fj.block = block })
	v.clk.add(pipeline.JiraEvery)
	writeTask(t, v.proj, "B", "", "Do B")

	deadline := time.Now().Add(10 * time.Second)
	for states(t, v.p)["B"] != state.PlanApproval {
		if time.Now().After(deadline) {
			t.Fatalf("B is held up: %v", states(t, v.p))
		}
		v.p.Tick(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
	if n := v.fj.count("CT-1"); n != 2 {
		t.Errorf("reads = %d, want one re-check in flight", n)
	}
	close(block)
	settle(t, v.p)
}

func TestJiraErrorAtPlanApproval(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	v.fj.change(func() { v.fj.errs["CT-1"] = errNotFound })
	v.recheck(t)
	v.wantState(t, state.NeedsMe+": "+errNotFound.Error())
	if at := v.view(t).State.NeedsMeAt; !at.Equal(v.clk.now()) { // else no notification
		t.Fatalf("NeedsMeAt = %s, want %s", at, v.clk.now())
	}

	// Retry before the fix: it comes back, with a fresh look.
	if err := v.p.Retry("J", ""); err != nil {
		t.Fatal(err)
	}
	settle(t, v.p)
	settle(t, v.p)
	v.wantState(t, state.NeedsMe+": "+errNotFound.Error())

	v.fj.change(func() { delete(v.fj.errs, "CT-1") })
	if err := v.p.Retry("J", ""); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		settle(t, v.p)
	}
	v.wantState(t, state.PlanApproval)
	if v.fc.count("J/plan") != 1 {
		t.Fatalf("plans = %d, want no re-plan", v.fc.count("J/plan"))
	}
}

func TestEditToWrongJiraKey(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	v.fj.errs["CT-9"] = errNotFound
	writeJiraTask(t, v.proj, "J", "CT-9")
	for range 5 {
		v.recheck(t)
	}
	v.wantState(t, state.NeedsMe+": "+errNotFound.Error())
	if got := v.stale(t); len(got) != 1 || got[0] != "task file changed" || v.fj.count("CT-9") != 1 {
		t.Fatalf("stale events %v, reads %d", got, v.fj.count("CT-9"))
	}
}

func TestJiraFailsDuringReplan(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	v.fj.change(func() { v.fj.desc = "New text." })
	v.clk.add(pipeline.JiraEvery)
	v.p.Tick(context.Background())
	v.p.wg.Wait() // the re-check saw the edit; nothing acted on it yet
	v.fj.change(func() { v.fj.errs["CT-1"] = errNotFound })
	for range 5 {
		settle(t, v.p)
	}
	v.wantState(t, state.NeedsMe+": "+errNotFound.Error())
	if got := v.stale(t); len(got) != 1 || got[0] != "Jira issue changed" || v.fj.count("CT-1") != 3 {
		t.Fatalf("stale events %v, reads %d", got, v.fj.count("CT-1"))
	}

	v.fj.change(func() { delete(v.fj.errs, "CT-1") })
	if err := v.p.Retry("J", ""); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		settle(t, v.p)
	}
	v.wantState(t, state.PlanApproval)
	s, _ := v.p.Store.Get("J")
	if s.PlanVersion != 2 || s.Jira.Description != "New text." || len(v.stale(t)) != 1 {
		t.Fatalf("version %d, saved %+v, stale %v", s.PlanVersion, s.Jira, v.stale(t))
	}
}

func TestNewJiraKeyWhileDown(t *testing.T) {
	v := newJiraProject(t, nil)
	settle(t, v.p)
	v.fj.errs["CT-2"] = errDown
	writeJiraTask(t, v.proj, "J", "CT-2")
	for range 5 {
		settle(t, v.p)
	}
	v.wantState(t, state.Planning)
	if got := v.stale(t); len(got) != 1 || v.fj.count("CT-2") != 1 || !v.view(t).JiraWait {
		t.Fatalf("stale events %v, reads %d", got, v.fj.count("CT-2"))
	}
	v.fj.change(func() { delete(v.fj.errs, "CT-2") })
	v.clk.add(pipeline.JiraRetry)
	for range 3 {
		settle(t, v.p)
	}
	v.wantState(t, state.PlanApproval)
	s, _ := v.p.Store.Get("J")
	if s.Jira.Key != "CT-2" || s.PlanVersion != 2 || len(v.stale(t)) != 1 || v.fj.count("CT-2") != 2 {
		t.Fatalf("saved %+v, version %d, stale %v, reads %d", s.Jira, s.PlanVersion, v.stale(t), v.fj.count("CT-2"))
	}
}
