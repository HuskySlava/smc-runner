package web

import (
	"testing"
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
)

func TestCountTasks(t *testing.T) {
	type tv = scheduler.TaskView
	needsMe := func(v *tv) { v.NeedsMe = true }
	running := func(v *tv) { v.Running = true }
	slot := func(v *tv) { v.Running, v.Wait = true, &pipeline.Waiting{} }
	limit := func(v *tv) { v.Running, v.Wait = true, &pipeline.Waiting{Until: time.Now()} }
	sum := func(c counts) int {
		return c.Merged + c.Cancelled + c.NeedYou + c.Running + c.Waiting + c.NotStarted
	}

	var all []tv
	var total counts
	for _, tt := range []struct {
		name, state string
		change      func(*tv)
		want        counts
	}{
		{"merged", state.Done, nil, counts{Merged: 1}},
		{"merged, with a problem", state.Done, needsMe, counts{Merged: 1}},
		{"cancelled", state.Cancelled, nil, counts{Cancelled: 1}},
		{"cancelled, blocker too", state.Cancelled, needsMe, counts{Cancelled: 1}},
		{"plan gate", state.PlanApproval, needsMe, counts{NeedYou: 1}},
		{"PR gate", state.CodeApproval, needsMe, counts{NeedYou: 1}},
		{"stuck", state.NeedsMe, needsMe, counts{NeedYou: 1}},
		{"can't be scheduled", state.New, func(v *tv) { v.Problem, v.NeedsMe = "cycle", true }, counts{NeedYou: 1}},
		{"cancelled blocker", state.New, func(v *tv) { v.Blockers, v.NeedsMe = []string{"X"}, true }, counts{NeedYou: 1}},
		{"planning", state.Planning, running, counts{Running: 1}},
		{"plan review", state.PlanReview, running, counts{Running: 1}},
		{"coding", state.Coding, running, counts{Running: 1}},
		{"checks", state.Checks, running, counts{Running: 1}},
		{"code review", state.CodeReview, running, counts{Running: 1}},
		{"merging", state.Merging, running, counts{Running: 1}},
		{"starting", state.New, running, counts{Running: 1}},
		{"waits for a slot", state.Coding, slot, counts{Waiting: 1}},
		{"waits for the limit", state.Planning, limit, counts{Waiting: 1}},
		{"waits for Jira", state.Planning, func(v *tv) { v.JiraWait = true }, counts{Waiting: 1}},
		{"plan approved", state.PlanApproved, nil, counts{Waiting: 1}},
		{"decided", state.PlanApproval, func(v *tv) { v.Decision = true }, counts{Waiting: 1}},
		{"between steps", state.Coding, nil, counts{Waiting: 1}},
		{"not started", state.New, nil, counts{NotStarted: 1}},
		{"behind a blocker", state.New, func(v *tv) { v.HeldBy = []string{"X"} }, counts{NotStarted: 1}},
	} {
		v := view(tt.name, tt.state)
		if tt.change != nil {
			tt.change(&v)
		}
		all = append(all, v)
		total.Merged += tt.want.Merged
		total.Cancelled += tt.want.Cancelled
		total.NeedYou += tt.want.NeedYou
		total.Running += tt.want.Running
		total.Waiting += tt.want.Waiting
		total.NotStarted += tt.want.NotStarted

		tt.want.Total = 1
		if tt.want.NeedYou > 0 {
			tt.want.FirstNeedsYou = tt.name
		}
		if got := countTasks([]tv{v}); got != tt.want || sum(got) != got.Total {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}

	total.Total, total.FirstNeedsYou = len(all), "plan gate"
	if got := countTasks(all); got != total || sum(got) != got.Total {
		t.Errorf("all: %+v, want %+v", got, total)
	}
	if got := countTasks(nil); got != (counts{}) {
		t.Errorf("no tasks: %+v", got)
	}
}

func TestLimitBanner(t *testing.T) {
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.Local)
	none, slot, early, late := view("A", state.Coding), view("B", state.Coding), view("C", state.Coding), view("D", state.Coding)
	slot.Wait = &pipeline.Waiting{}
	early.Wait = &pipeline.Waiting{Until: now.Add(time.Hour)}
	late.Wait = &pipeline.Waiting{Until: now.Add(2 * time.Hour)}
	for _, tt := range []struct {
		name  string
		views []scheduler.TaskView
		want  string
	}{
		{"no waits", []scheduler.TaskView{none}, ""},
		{"slot only", []scheduler.TaskView{none, slot}, ""},
		{"one", []scheduler.TaskView{none, slot, early}, "Paused by the Claude limit, continues at 16:00"},
		{"the latest", []scheduler.TaskView{late, early}, "Paused by the Claude limit, continues at 17:00"},
	} {
		got := ""
		if b := limitBanner(tt.views, now); b != nil {
			got = b.Text
		}
		if got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestClock(t *testing.T) {
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.Local) // a Wednesday
	for _, tt := range []struct {
		day, hour int
		want      string
	}{
		{16, 22, "22:00"},
		{17, 1, "Thu 01:00"},
		{19, 9, "Sat 09:00"},
		{22, 23, "Tue 23:00"},
		{23, 9, "Dec 23 09:00"},
		{15, 23, "Dec 15 23:00"},
	} {
		if got := clock(time.Date(2026, 12, tt.day, tt.hour, 0, 0, 0, time.Local), now); got != tt.want {
			t.Errorf("Dec %d: %q, want %q", tt.day, got, tt.want)
		}
	}
}

func TestResetsAndAgo(t *testing.T) {
	now := time.Now()
	future, past := now.Add(time.Hour), now.Add(-time.Hour)
	for _, tt := range []struct{ got, want string }{
		{resets(future), "resets " + clock(future, now)},
		{resets(past), "reset " + clock(past, now)},
		{resets(time.Unix(0, 0)), ""},
		{resets(time.Time{}), ""},
		{ago(now.Add(-3 * time.Minute)), "3m ago"},
		{ago(now), "just now"},
		{ago(time.Time{}), "never"},
	} {
		if tt.got != tt.want {
			t.Errorf("%q, want %q", tt.got, tt.want)
		}
	}
}
