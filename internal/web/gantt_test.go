package web

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

const open = -1 // end of a phase or gap that is still going on

// at is a time in minutes after a fixed moment.
func at(min float64) time.Time {
	if min == open {
		return time.Time{}
	}
	return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).Add(time.Duration(min * float64(time.Minute)))
}

func ph(kind string, start, end float64, note string) pipeline.Phase {
	return pipeline.Phase{Kind: kind, Start: at(start), End: at(end), Note: note}
}

func gap(start, end float64) pipeline.Gap { return pipeline.Gap{Start: at(start), End: at(end)} }

func view(id, st string) scheduler.TaskView {
	return scheduler.TaskView{Task: &task.Task{ID: id, Title: "T", Repo: "app"}, State: &state.Task{ID: id, State: st}}
}

// build returns the gantt of one task at minute 1000.
func build(v scheduler.TaskView, auto bool, off []pipeline.Gap, phases ...pipeline.Phase) ganttTask {
	tl := scheduler.Timeline{Tasks: map[string][]pipeline.Phase{v.Task.ID: phases}, Off: off}
	return buildGantt("shop", []scheduler.TaskView{v}, tl, auto, auto, at(1000)).Tasks[0]
}

func TestGanttStates(t *testing.T) {
	with := func(v scheduler.TaskView, f func(*scheduler.TaskView)) scheduler.TaskView {
		f(&v)
		return v
	}
	blocked := func(v *scheduler.TaskView) { v.Blockers, v.HeldBy = []string{"X", "Y"}, []string{"X", "Y"} }
	waits := func(until time.Time) func(*scheduler.TaskView) {
		return func(v *scheduler.TaskView) { v.Wait = &pipeline.Waiting{Until: until} }
	}
	cancelledBlocker := func(v *scheduler.TaskView) {
		v.Blockers, v.NeedsMe, v.Note = []string{"X"}, true, "blocked by cancelled X"
	}
	for _, tt := range []struct {
		name   string
		view   scheduler.TaskView
		auto   bool
		phases []pipeline.Phase
		icon   string
		live   ganttLive // Since in minutes; 0 = no time
		next   string
		reason string
		note   string
	}{
		{name: "merged", view: view("A", state.Done), phases: []pipeline.Phase{ph("merge", 1, 2, "")}, icon: "done"},
		{name: "running", view: view("A", state.Checks), phases: []pipeline.Phase{ph("code", 1, 5, ""), ph("tests", 5, open, "")},
			icon: "run", live: ganttLive{Style: "run", Kind: "tests", Text: "tests", Since: 5}},
		{name: "AI review", view: view("A", state.PlanReview), phases: []pipeline.Phase{ph("review", 5, open, "plan")},
			icon: "run", live: ganttLive{Style: "run", Kind: "review", Text: "AI review", Since: 5}},
		{name: "fix round", view: view("A", state.Coding), phases: []pipeline.Phase{ph("tests", 1, 5, "failed"), ph("code", 5, open, "fix round 2 of 3")},
			icon: "run", live: ganttLive{Style: "run", Kind: "code", Text: "coding · fix 2 of 3", Since: 5}},
		{name: "stuck", view: with(view("A", state.NeedsMe), func(v *scheduler.TaskView) { v.NeedsMe, v.State.Reason = true, "tests fail" }),
			phases: []pipeline.Phase{ph("bad", 5, open, "tests fail")},
			icon:   "bad", live: ganttLive{Style: "bad", Text: "stuck", Since: 5}, reason: "tests fail"},
		{name: "plan gate", view: view("A", state.PlanApproval), phases: []pipeline.Phase{ph("you", 5, open, "plan")},
			icon: "you", live: ganttLive{Style: "you", Text: "plan needs you", Since: 5}},
		{name: "PR gate", view: view("A", state.CodeApproval), phases: []pipeline.Phase{ph("you", 5, open, "PR")},
			icon: "you", live: ganttLive{Style: "you", Text: "PR needs you", Since: 5}},
		{name: "decided gate", view: with(view("A", state.PlanApproval), func(v *scheduler.TaskView) { v.Decision = true }),
			phases: []pipeline.Phase{ph("you", 5, open, "plan")},
			icon:   "run", live: ganttLive{Style: "run", Text: "decided, picking up"}},
		{name: "auto gate", view: view("A", state.CodeApproval), auto: true, phases: []pipeline.Phase{ph("you", 5, open, "PR")},
			icon: "run", live: ganttLive{Style: "run", Text: "auto-approving"}},
		{name: "auto gate, cancelled blocker", view: with(view("A", state.PlanApproval), cancelledBlocker), auto: true,
			phases: []pipeline.Phase{ph("you", 5, open, "plan")},
			icon:   "run", live: ganttLive{Style: "run", Text: "auto-approving"}, note: "blocked by cancelled X"},
		{name: "waits for a blocker", view: with(view("A", state.PlanApproved), blocked), phases: []pipeline.Phase{ph("wait", 5, open, "for X, Y to merge")},
			icon: "wait", next: "codes after X +1"},
		{name: "codes next", view: view("A", state.PlanApproved), icon: "wait", next: "codes next"},
		{name: "not started", view: with(view("A", state.New), blocked), icon: "new", next: "after X +1"},
		{name: "not started, blocker's plan approved", view: with(view("A", state.New), func(v *scheduler.TaskView) { v.Blockers = []string{"X"} }),
			icon: "new", next: "starts next"},
		{name: "starts next", view: view("A", state.New), icon: "new", next: "starts next"},
		{name: "new, cancelled blocker", view: with(view("A", state.New), cancelledBlocker),
			icon: "you", live: ganttLive{Style: "you", Text: "needs you"}, note: "blocked by cancelled X"},
		{name: "approved, cancelled blocker", view: with(view("A", state.PlanApproved), cancelledBlocker),
			phases: []pipeline.Phase{ph("wait", 5, open, "for X to merge")},
			icon:   "you", live: ganttLive{Style: "you", Text: "needs you"}, note: "blocked by cancelled X"},
		{name: "cancelled", view: with(view("A", state.Cancelled), cancelledBlocker), phases: []pipeline.Phase{ph("plan", 1, 5, "")},
			icon: "cancelled", live: ganttLive{Style: "muted", Text: "cancelled"}, note: "blocked by cancelled X"},
		{name: "can't be scheduled", view: with(view("A", state.New), func(v *scheduler.TaskView) {
			v.Problem, v.Note, v.NeedsMe, v.State.Reason = "depends on unknown task X", "a note", true, "old"
		}), icon: "bad", live: ganttLive{Style: "bad", Text: "can't schedule"}, reason: "depends on unknown task X · old", note: "a note"},
		{name: "free slot", view: with(view("A", state.Coding), waits(time.Time{})), phases: []pipeline.Phase{ph("wait", 5, open, "for a free slot")},
			icon: "wait", live: ganttLive{Style: "muted", Text: "waiting for a free slot", Since: 5}},
		{name: "usage limit", view: with(view("A", state.Coding), waits(at(1001))), phases: []pipeline.Phase{ph("wait", 5, open, "Claude usage limit")},
			icon: "wait", live: ganttLive{Style: "muted", Text: waitText(with(view("A", state.Coding), waits(at(1001))), at(1000))}},
		{name: "free slot, run from a terminal", view: view("A", state.Coding), phases: []pipeline.Phase{ph("wait", 5, open, "for a free slot")},
			icon: "wait", live: ganttLive{Style: "muted", Text: "waiting for a free slot", Since: 5}},
		{name: "usage limit, run from a terminal", view: view("A", state.Coding), phases: []pipeline.Phase{ph("code", 1, 5, ""), ph("wait", 5, open, "Claude usage limit")},
			icon: "wait", live: ganttLive{Style: "muted", Text: "waiting: Claude usage limit", Since: 5}},
		{name: "Jira", view: with(view("A", state.Planning), func(v *scheduler.TaskView) { v.JiraWait = true }), phases: []pipeline.Phase{ph("plan", 5, open, "")},
			icon: "wait", live: ganttLive{Style: "muted", Text: "waiting for Jira", Since: 5}},
		{name: "paused", view: with(view("A", state.Checks), func(v *scheduler.TaskView) { v.Paused = true }),
			phases: []pipeline.Phase{ph("tests", 1, 5, ""), ph("wait", 5, open, "paused by you")},
			icon:   "wait", live: ganttLive{Style: "muted", Text: "paused by you", Since: 5}},
		{name: "paused just now", view: with(view("A", state.Planning), func(v *scheduler.TaskView) { v.Paused, v.JiraWait = true, true }),
			phases: []pipeline.Phase{ph("plan", 5, open, "")},
			icon:   "wait", live: ganttLive{Style: "muted", Text: "paused by you"}},
		{name: "paused at a decided gate", view: with(view("A", state.PlanApproval), func(v *scheduler.TaskView) { v.Paused, v.Decision = true, true }),
			phases: []pipeline.Phase{ph("you", 1, 5, "plan"), ph("wait", 5, open, "paused by you")},
			icon:   "wait", live: ganttLive{Style: "muted", Text: "paused by you", Since: 5}},
		{name: "unreadable state", view: view("A", "error: disk"), icon: "bad", live: ganttLive{Style: "bad", Text: "error"}, reason: "error: disk"},
		{name: "phase behind the state", view: view("A", state.Checks), phases: []pipeline.Phase{ph("code", 5, open, "fix round 1 of 3")},
			icon: "run", live: ganttLive{Style: "run", Kind: "tests", Text: "tests"}},
		{name: "gate, phase behind", view: view("A", state.PlanApproval), phases: []pipeline.Phase{ph("review", 5, open, "plan")},
			icon: "you", live: ganttLive{Style: "you", Text: "plan needs you"}},
		{name: "stuck, no phase", view: view("A", state.NeedsMe), icon: "bad", live: ganttLive{Style: "bad", Text: "stuck"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := build(tt.view, tt.auto, nil, tt.phases...)
			if got.Icon != tt.icon || got.IconLabel == "" || got.Reason != tt.reason || got.Note != tt.note {
				t.Errorf("icon %q (%q), reason %q, note %q", got.Icon, got.IconLabel, got.Reason, got.Note)
			}
			var live ganttLive
			if got.Live != nil {
				live = *got.Live
			}
			if tt.live.Since != 0 {
				tt.live.Since = ms(at(float64(tt.live.Since)))
			}
			if live != tt.live {
				t.Errorf("live %+v, want %+v", live, tt.live)
			}
			next := ""
			if got.Next != nil {
				next = got.Next.Text
			}
			if next != tt.next {
				t.Errorf("next %q, want %q", next, tt.next)
			}
			if got.Cancelled != (tt.name == "cancelled") || got.Merged != (tt.name == "merged") {
				t.Errorf("cancelled %v, merged %v", got.Cancelled, got.Merged)
			}
			if got.Merged && got.MergedAt != ms(at(2)) {
				t.Errorf("merged at %d", got.MergedAt)
			}
		})
	}
}

// bars writes bars as "kind thick|thin text".
func bars(t ganttTask) string {
	var out []string
	for _, b := range t.Bars {
		w := "thick"
		if b.Thin {
			w = "thin"
		}
		out = append(out, b.Kind+" "+w+" "+b.Text)
	}
	return strings.Join(out, "\n")
}

func TestGanttBars(t *testing.T) {
	past := ph("you", 1, 5, "plan")
	current := ph("you", 10, open, "PR")
	decided := view("A", state.CodeApproval)
	decided.Decision = true
	jira := view("A", state.Planning)
	jira.JiraWait = true
	pausedJira := jira
	pausedJira.Paused = true
	for _, tt := range []struct {
		name   string
		view   scheduler.TaskView
		auto   bool
		phases []pipeline.Phase
		want   string
	}{
		{"past and current gate", view("A", state.CodeApproval), false, []pipeline.Phase{past, ph("code", 5, 10, ""), current},
			"you thin Waiting for you: plan\ncode thick Coding\nyou thick Waiting for you: PR"},
		{"decided", decided, false, []pipeline.Phase{current}, "you thin Waiting for you: PR"},
		{"auto", view("A", state.CodeApproval), true, []pipeline.Phase{ph("review", 5, 10, "code"), current}, "review thick AI review: code"},
		{"stuck", view("A", state.NeedsMe), false, []pipeline.Phase{ph("bad", 5, open, "why")}, "bad thick Stuck: why"},
		{"waiting", view("A", state.Coding), false, []pipeline.Phase{ph("wait", 5, open, "Claude usage limit")}, "wait thin Waiting: Claude usage limit"},
		{"Jira", jira, false, []pipeline.Phase{ph("plan", 1, 5, ""), ph("plan", 8, open, "")}, "plan thick Planning\nwait thin Waiting: for Jira"},
		{"Jira, paused", pausedJira, false, []pipeline.Phase{ph("plan", 1, 5, ""), ph("wait", 5, open, "paused by you")}, "plan thick Planning\nwait thin Waiting: paused by you"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := bars(build(tt.view, tt.auto, nil, tt.phases...)); got != tt.want {
				t.Fatalf("got:\n%s\n\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestGanttSinceAroundOffTime(t *testing.T) {
	for _, tt := range []struct {
		name   string
		state  string
		off    []pipeline.Gap
		phases []pipeline.Phase
		since  float64
		bars   string
	}{
		{"stuck", state.NeedsMe, []pipeline.Gap{gap(20, 30)},
			[]pipeline.Phase{ph("code", 1, 10, ""), ph("bad", 10, 20, "x"), ph("bad", 30, open, "x")}, 10,
			"code thick Coding\nbad thick Stuck: x\nbad thick Stuck: x"},
		{"plan gate", state.PlanApproval, []pipeline.Gap{gap(20, 30)},
			[]pipeline.Phase{ph("you", 10, 20, "plan"), ph("you", 30, open, "plan")}, 10,
			"you thin Waiting for you: plan\nyou thick Waiting for you: plan"},
		{"a short piece between two gaps was dropped", state.NeedsMe, []pipeline.Gap{gap(20, 30), gap(30.02, 40)},
			[]pipeline.Phase{ph("bad", 10, 20, "x"), ph("bad", 40, open, "x")}, 10, ""},
		{"stuck again after work", state.NeedsMe, []pipeline.Gap{gap(5, 6)},
			[]pipeline.Phase{ph("bad", 10, 20, "x"), ph("code", 20, 25, ""), ph("bad", 25, open, "x")}, 25, ""},
		{"stuck again before planning", state.NeedsMe, []pipeline.Gap{gap(5, 6)},
			[]pipeline.Phase{ph("bad", 10, 20, "x"), ph("bad", 21, open, "x")}, 21, ""},
		{"stuck again, smc off for a part of the time between", state.NeedsMe, []pipeline.Gap{gap(20, 30)},
			[]pipeline.Phase{ph("bad", 10, 20, "x"), ph("bad", 31, open, "x")}, 31, ""},
		{"a step starts again", state.Coding, []pipeline.Gap{gap(20, 30)},
			[]pipeline.Phase{ph("code", 10, 20, ""), ph("code", 30, open, "")}, 30, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := build(view("A", tt.state), false, tt.off, tt.phases...)
			if got.Live.Since != ms(at(tt.since)) {
				t.Errorf("since %v, want %v", time.UnixMilli(got.Live.Since).UTC(), at(tt.since))
			}
			if b := bars(got); tt.bars != "" && b != tt.bars {
				t.Errorf("got:\n%s\n\nwant:\n%s", b, tt.bars)
			}
		})
	}
}

func TestGanttNextSteps(t *testing.T) {
	after := func(id, st string, blockers ...string) scheduler.TaskView {
		v := view(id, st)
		v.Blockers = blockers
		return v
	}
	d := buildGantt("shop", []scheduler.TaskView{
		after("RUN", state.Coding),
		after("STUCK", state.NeedsMe),
		after("A", state.PlanApproved, "RUN"),
		after("S", state.New, "STUCK"),
		after("B", state.New, "A"),
		after("C", state.New, "RUN", "B"),
	}, scheduler.Timeline{}, false, false, at(1000))
	want := map[string]int{"A": 0, "S": 0, "B": 1, "C": 2}
	for _, g := range d.Tasks {
		step, ok := want[g.ID]
		if ok != (g.Next != nil) || ok && g.Next.Step != step {
			t.Errorf("%s: next %+v, want step %d (%v)", g.ID, g.Next, step, ok)
		}
	}
	if d.Tasks[2].ID != "A" || d.Tasks[5].ID != "C" {
		t.Fatalf("order changed: %+v", d.Tasks)
	}
}

func TestGanttDepsAndBlocks(t *testing.T) {
	a := view("A", state.NeedsMe)
	a.NeedsMe, a.Blocks = true, 3
	b := view("B", state.Planning)
	b.Task.DependsOn = []string{"A", "GONE", "A", "B"}
	b.NeedsMe, b.Blocks = true, 2 // another blocker was cancelled, but it still plans
	g := buildGantt("shop", []scheduler.TaskView{a, b}, scheduler.Timeline{}, false, false, at(1000)).Tasks
	if g[0].Deps == nil || len(g[0].Deps) != 0 || g[0].Blocks != 3 {
		t.Errorf("A: deps %#v, blocks %d", g[0].Deps, g[0].Blocks)
	}
	if !slices.Equal(g[1].Deps, []string{"A"}) || g[1].Blocks != 0 {
		t.Errorf("B: deps %#v, blocks %d", g[1].Deps, g[1].Blocks)
	}
}

func TestGanttLinks(t *testing.T) {
	for raw, want := range map[string]string{
		"https://x.example/1":    "https://x.example/1",
		"http://x.example/1":     "http://x.example/1",
		"javascript:alert(1)":    "",
		"data:text/html,x":       "",
		"//x.example/1":          "",
		"https:":                 "",
		"":                       "",
		" javascript:alert(1)":   "",
		"JavaScript://x/%0aa(1)": "",
	} {
		v := view("A/1", state.CodeApproval)
		v.Jira = &scheduler.JiraView{Key: "CT-1", URL: raw, Status: "To Do"}
		v.State.PRNumber, v.State.PRURL = 7, raw
		g := build(v, false, nil)
		if *g.Jira != (ganttJira{Key: "CT-1", URL: want, Status: "To Do"}) || *g.PR != (ganttPR{Number: 7, URL: want}) {
			t.Errorf("%q: jira %+v, pr %+v", raw, g.Jira, g.PR)
		}
		if g.URL != "/p/shop/t/A%2F1" {
			t.Errorf("page %q", g.URL)
		}
	}
}

func TestGanttEmptyAndOff(t *testing.T) {
	b, err := json.Marshal(buildGantt("shop", nil, scheduler.Timeline{}, false, false, time.UnixMilli(5)))
	if err != nil || string(b) != `{"now":5,"off":[],"tasks":[]}` {
		t.Fatalf("%s %v", b, err)
	}
	if b, _ := json.Marshal(build(view("A", state.New), false, nil)); !strings.Contains(string(b), `"bars":[]`) {
		t.Fatalf("%s", b)
	}
	d := buildGantt("shop", nil, scheduler.Timeline{Off: []pipeline.Gap{gap(1, 2), gap(5, open)}}, false, false, at(1000))
	if len(d.Off) != 2 || d.Off[0] != (ganttGap{ms(at(1)), ms(at(2))}) || d.Off[1] != (ganttGap{ms(at(5)), 0}) {
		t.Fatalf("off: %+v", d.Off)
	}
}
