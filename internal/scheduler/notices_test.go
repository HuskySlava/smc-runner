package scheduler

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// fakeNotifier records messages as "title | body".
type fakeNotifier struct {
	mu   sync.Mutex
	sent []string
}

func (f *fakeNotifier) Send(title, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, title+" | "+body)
	return nil
}

// take returns what was sent since the last call.
func (f *fakeNotifier) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

var t0 = time.Date(2026, 12, 16, 12, 0, 0, 0, time.Local)

func newNotices() (*Notices, *fakeNotifier) {
	f := &fakeNotifier{}
	return &Notices{Notifier: f, UsageStep: 5, now: func() time.Time { return t0 }}, f
}

func wantSent(t *testing.T, f *fakeNotifier, want ...string) {
	t.Helper()
	if got := f.take(); strings.Join(got, "\n--\n") != strings.Join(want, "\n--\n") {
		t.Fatalf("sent %q\nwant %q", got, want)
	}
}

// view is a task as Snapshot shows it; at is its NeedsMeAt.
func view(id, st string, at time.Time) TaskView {
	gate := st == state.PlanApproval || st == state.CodeApproval || st == state.NeedsMe
	return TaskView{Task: &task.Task{ID: id, Title: "T " + id}, State: &state.Task{ID: id, State: st, NeedsMeAt: at}, NeedsMe: gate}
}

func snapOf(name string, tasks ...TaskView) Snapshot {
	return Snapshot{Name: name, Dir: "/" + name, Tasks: tasks}
}

// see observes and flushes, with time for the group to be sent.
func see(n *Notices, at time.Time, snaps ...Snapshot) {
	for _, s := range snaps {
		n.observe(s, at)
	}
	n.flush(at.Add(groupFor))
}

func TestNoticeReasons(t *testing.T) {
	at := t0.Add(time.Minute)
	stuck := view("A", state.NeedsMe, at)
	stuck.State.Reason = "checks\n failed " + strings.Repeat("é", 200)
	problem := view("A", state.New, time.Time{})
	problem.Problem, problem.NeedsMe = "depends on unknown task X", true
	blocked := view("A", state.New, time.Time{})
	blocked.NeedsMe = true
	for _, c := range []struct {
		v    TaskView
		want string
	}{
		{view("A", state.PlanApproval, at), "approve the plan"},
		{view("A", state.CodeApproval, at), "approve the PR"},
		{stuck, "stuck: checks failed " + strings.Repeat("é", 120-len("stuck: checks failed ")) + "…"},
		{problem, "can't be scheduled: depends on unknown task X"},
		{blocked, "blocked by a cancelled task"},
	} {
		n, f := newNotices()
		see(n, t0, snapOf("app", view("A", state.New, time.Time{})))
		see(n, at, snapOf("app", c.v))
		wantSent(t, f, "smc: app needs you | A - T A: "+c.want)
		for i := range 3 {
			see(n, at.Add(time.Duration(i)*time.Minute), snapOf("app", c.v))
		}
		wantSent(t, f) // no repeats
	}
}

func TestNoticeGrouping(t *testing.T) {
	n, f := newNotices()
	idle := view("A", state.Planning, time.Time{})
	n.observe(snapOf("one", idle, view("B", state.Planning, time.Time{})), t0)
	n.observe(snapOf("two", idle), t0)

	at := t0.Add(time.Minute)
	gate := view("A", state.PlanApproval, at)
	n.observe(snapOf("one", gate, view("B", state.PlanApproval, at)), at)
	n.flush(at.Add(2 * time.Second))
	wantSent(t, f)
	// The other project joins, and I approve B meanwhile.
	approved := view("B", state.PlanApproval, at)
	approved.Decision, approved.NeedsMe = true, false
	n.observe(snapOf("one", gate, approved), at.Add(4*time.Second))
	n.observe(snapOf("two", gate), at.Add(4*time.Second))
	n.flush(at.Add(groupFor))
	wantSent(t, f, "smc: 2 tasks need you | [one] A - T A: approve the plan\n[two] A - T A: approve the plan")
	n.flush(at.Add(time.Minute))
	wantSent(t, f)
}

func TestNoticeOncePerEvent(t *testing.T) {
	n, f := newNotices()
	at := t0.Add(time.Minute)
	gate := view("A", state.CodeApproval, at)
	see(n, t0, snapOf("app", view("A", state.CodeReview, time.Time{})))

	// I decide before it was ever notified; taking the decision makes
	// NeedsMe flicker.
	decided := gate
	decided.Decision, decided.NeedsMe = true, false
	see(n, at, snapOf("app", decided))
	see(n, at, snapOf("app", gate))
	wantSent(t, f)

	// Stuck, retried, and stuck again before we look: both notify.
	see(n, at, snapOf("app", view("A", state.NeedsMe, at.Add(time.Minute))))
	see(n, at, snapOf("app", view("A", state.NeedsMe, at.Add(2*time.Minute))))
	if got := f.take(); len(got) != 2 {
		t.Fatalf("sent %q, want 2", got)
	}

	// My retry puts it straight back at a gate: I know.
	see(n, at, snapOf("app", view("A", state.CodeApproval, at.Add(2*time.Minute))))
	// A read error, or a half-saved file, changes nothing.
	see(n, at, snapOf("app", view("A", "error: busy", time.Time{})))
	broken := snapOf("app")
	broken.LoadErr = "A.md: missing --- header"
	see(n, at, broken)
	see(n, at, snapOf("app", view("A", state.CodeApproval, at.Add(2*time.Minute))))
	wantSent(t, f)
}

func TestNothingRepeatedAfterRestart(t *testing.T) {
	old := t0.Add(-time.Hour)
	problem := view("C", state.New, time.Time{})
	problem.Problem, problem.NeedsMe = "x", true
	waiting := snapOf("app", view("A", state.PlanApproval, old), view("B", state.NeedsMe, old), problem)
	finished := snapOf("fin", view("A", state.Done, old), view("B", state.Cancelled, time.Time{}))
	windows := []pipeline.Window{{Name: "five_hour", Utilization: 0.42, ResetsAt: t0.Add(time.Hour)}}

	n, f := newNotices()
	for range 3 {
		see(n, t0, waiting, finished)
		n.Reading(windows)
	}
	wantSent(t, f)

	// B's file was broken when smc started: it waited before that too.
	n, f = newNotices()
	partial := snapOf("app", waiting.Tasks[0])
	partial.LoadErr = "B.md: broken"
	see(n, t0, partial)
	see(n, t0.Add(time.Minute), snapOf("app", waiting.Tasks[:2]...))
	wantSent(t, f)
}

func TestGanttFinished(t *testing.T) {
	n, f := newNotices()
	a, b := view("A", state.Merging, time.Time{}), view("B", state.Coding, time.Time{})
	doneA, doneB := view("A", state.Done, time.Time{}), view("B", state.Cancelled, time.Time{})
	see(n, t0, snapOf("app", a, b))
	see(n, t0, snapOf("app", doneA, b))
	wantSent(t, f) // not for each merge

	broken := snapOf("app", doneA, doneB)
	broken.LoadErr = "C.md: broken"
	see(n, t0, broken)
	wantSent(t, f)
	see(n, t0, snapOf("app", doneA, doneB))
	see(n, t0, snapOf("app", doneA, doneB))
	wantSent(t, f, "smc: app is finished | 1 merged, 1 cancelled")

	// Another task later: finished again.
	see(n, t0, snapOf("app", doneA, doneB, view("C", state.New, time.Time{})))
	see(n, t0, snapOf("app", doneA, doneB, view("C", state.Done, time.Time{})))
	wantSent(t, f, "smc: app is finished | 2 merged, 1 cancelled")
}

func TestUsageSteps(t *testing.T) {
	n, f := newNotices()
	reset, week := t0.Add(3*time.Hour+45*time.Minute), t0.AddDate(0, 0, 3)
	five := func(u float64, at time.Time) {
		n.Reading([]pipeline.Window{{Name: "five_hour", Utilization: u, ResetsAt: at}})
	}
	const title = "smc: Claude usage | Claude usage: "
	five(0.08, reset)
	five(0.09, reset)
	wantSent(t, f)
	five(0.10, reset)
	wantSent(t, f, title+"10% of your 5-hour limit, resets 15:45")
	five(0.29, reset.Add(time.Second)) // a jump; 0.29*100 < 29
	wantSent(t, f, title+"29% of your 5-hour limit, resets 15:45")
	five(0.24, reset)
	five(0.26, reset)
	wantSent(t, f) // a small drop repeats nothing

	// The weekly window is separate; unknown windows are ignored.
	weekly := func(u float64) {
		n.Reading([]pipeline.Window{
			{Name: "other", Utilization: u, ResetsAt: week},
			{Name: "seven_day", Utilization: u, ResetsAt: week},
		})
	}
	weekly(0.11)
	weekly(0.15)
	wantSent(t, f, title+"15% of your weekly limit, resets Dec 19 12:00")

	// A reset starts over; a late reading of the old window is ignored.
	next := reset.Add(5 * time.Hour)
	five(0.02, next)
	five(0.95, reset)
	wantSent(t, f)
	five(0.05, next)
	wantSent(t, f, title+"5% of your 5-hour limit, resets 20:45")

	n.UsageStep = 0
	five(0.5, next)
	wantSent(t, f)
}

func TestPauseNotices(t *testing.T) {
	n, f := newNotices()
	n.UsageStep = 0 // only turns the steps off
	n.Paused(t0.Add(time.Hour))
	n.Resumed()
	wantSent(t, f, "smc: paused on the Claude usage limit | Work continues at 13:00.",
		"smc: work resumed | The pause on the Claude usage limit is over.")
}

func TestReviewNotices(t *testing.T) {
	ended := func(n int, status, reason string, found int, at time.Time) Snapshot {
		s := snapOf("app", view("A", state.Coding, time.Time{}))
		s.Review = ReviewView{Last: &state.Review{Number: n, Status: status, Reason: reason, Ended: at}, Found: found}
		return s
	}
	old, at := t0.Add(-time.Hour), t0.Add(time.Minute)
	const page = " | See the project's page."

	n, f := newNotices()
	for _, s := range []Snapshot{
		ended(1, state.ReviewDone, "", 2, old), // before smc started
		ended(2, state.ReviewDone, "", 5, at),
		ended(3, state.ReviewDone, "", 1, at),
		ended(4, state.ReviewDone, "", 0, at),
		ended(5, state.ReviewFailed, "no\n usable answer", 0, at),
	} {
		if s.Review.Last.Number == 3 {
			s.LoadErr = "B.md: broken"
		}
		for range 3 {
			see(n, t0, s)
		}
	}
	wantSent(t, f, "smc: review of app found 5 things"+page, "smc: review of app found 1 thing"+page,
		"smc: review of app found nothing"+page, "smc: review of app failed | no usable answer")

	// After a restart, also if I haven't opened it yet.
	n, f = newNotices()
	see(n, t0, ended(5, state.ReviewDone, "", 5, old))
	see(n, at, ended(5, state.ReviewDone, "", 5, old))
	wantSent(t, f)

	// The first one ever.
	n, f = newNotices()
	see(n, t0, snapOf("app"))
	see(n, at, ended(1, state.ReviewDone, "", 5, at))
	wantSent(t, f, "smc: review of app found 5 things"+page)
}

// claudeFunc runs a check before each AI step.
type claudeFunc func(context.Context, claude.Step) (*claude.Result, error)

func (f claudeFunc) Run(ctx context.Context, st claude.Step) (*claude.Result, error) {
	return f(ctx, st)
}

func TestHubNotifies(t *testing.T) {
	proj, fc, sh := newProject(t, "auto", map[string]string{"A": "", "B": ""})
	st, err := state.Open(filepath.Join(config.SMCDir(proj), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Put(&state.Task{ID: "B", State: state.Cancelled})
	st.Close()

	n, f := newNotices()
	sh.Claude = claudeFunc(func(ctx context.Context, s claude.Step) (*claude.Result, error) {
		n.mu.Lock()
		if n.projects[proj] == nil {
			t.Error("a step ran before the starting point was set")
		}
		n.mu.Unlock()
		return fc.Run(ctx, s)
	})
	h := &Hub{Shared: sh, Notices: n}
	ctx, cancel := context.WithCancel(context.Background())
	h.Start(ctx, []string{proj})
	var got []string
	for deadline := time.Now().Add(20 * time.Second); len(got) == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
		got = f.take()
	}
	cancel()
	h.Wait()
	got = append(got, f.take()...)
	if len(got) != 1 || got[0] != "smc: proj is finished | 1 merged, 1 cancelled" {
		t.Fatalf("sent %q", got)
	}
}
