package web

import (
	"net/url"
	"slices"
	"strings"
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// ganttData is what gantt.js draws. Times are Unix milliseconds; 0 = still
// going on, or unknown.
type ganttData struct {
	Now   int64       `json:"now"`
	Off   []ganttGap  `json:"off"` // smc was not running
	Tasks []ganttTask `json:"tasks"`
}

type ganttGap struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type ganttTask struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Repo      string     `json:"repo"`
	URL       string     `json:"url"`
	Icon      string     `json:"icon"` // done, run, bad, you, wait, new or cancelled
	IconLabel string     `json:"iconLabel"`
	Jira      *ganttJira `json:"jira"`
	PR        *ganttPR   `json:"pr"`
	After     string     `json:"after"`
	Reason    string     `json:"reason"` // why it is stuck or can't be scheduled
	Note      string     `json:"note"`
	Cancelled bool       `json:"cancelled"`
	Merged    bool       `json:"merged"`
	MergedAt  int64      `json:"mergedAt"`
	Bars      []ganttBar `json:"bars"`
	Live      *ganttLive `json:"live"`
	Next      *ganttNext `json:"next"`
	Deps      []string   `json:"deps"`   // the tasks it depends on directly, for the arrows
	Blocks    int        `json:"blocks"` // unfinished tasks that wait for it, if it is stuck or needs me
}

type ganttJira struct {
	Key    string `json:"key"`
	URL    string `json:"url"` // empty = don't link
	Status string `json:"status"`
}

type ganttPR struct {
	Number int    `json:"number"`
	URL    string `json:"url"` // empty = don't link
}

type ganttBar struct {
	Kind  string `json:"kind"` // a pipeline.Kind
	Start int64  `json:"start"`
	End   int64  `json:"end"`
	Text  string `json:"text"`
	Thin  bool   `json:"thin"`
}

// ganttLive is what the task is doing now, shown right of the now line.
type ganttLive struct {
	Style string `json:"style"` // you, bad, run or muted
	Kind  string `json:"kind"`  // colour of the pulsing dot; empty = no dot
	Text  string `json:"text"`
	Since int64  `json:"since"`
}

// ganttNext is the dashed box of a step that has not started.
type ganttNext struct {
	Text string `json:"text"`
	Step int    `json:"step"` // place in the order of the boxes
}

var kindNames = map[string]string{
	pipeline.KindPlan:   "Planning",
	pipeline.KindCode:   "Coding",
	pipeline.KindTests:  "Tests",
	pipeline.KindReview: "AI review",
	pipeline.KindMerge:  "Merging",
	pipeline.KindWait:   "Waiting",
	pipeline.KindYou:    "Waiting for you",
	pipeline.KindBad:    "Stuck",
}

// workKinds maps the states in which smc works to the kind of their phase.
var workKinds = map[string]string{
	state.Planning:   pipeline.KindPlan,
	state.PlanReview: pipeline.KindReview,
	state.Coding:     pipeline.KindCode,
	state.Checks:     pipeline.KindTests,
	state.CodeReview: pipeline.KindReview,
	state.Merging:    pipeline.KindMerge,
}

// buildGantt works out what each task shows. tasks must be sorted by depth.
func buildGantt(proj string, tasks []scheduler.TaskView, tl scheduler.Timeline, autoPlan, autoCode bool, now time.Time) ganttData {
	d := ganttData{Now: now.UnixMilli(), Off: []ganttGap{}, Tasks: []ganttTask{}}
	for _, g := range tl.Off {
		d.Off = append(d.Off, ganttGap{Start: ms(g.Start), End: ms(g.End)})
	}
	known := map[string]bool{}
	for _, v := range tasks {
		known[v.Task.ID] = true
	}
	steps := map[string]int{} // task id → step of its dashed box
	for _, v := range tasks {
		phases := tl.Tasks[v.Task.ID]
		t := ganttTask{
			ID:    v.Task.ID,
			Title: v.Task.Title,
			Repo:  repoText(v.Task),
			URL:   "/p/" + url.PathEscape(proj) + "/t/" + url.PathEscape(v.Task.ID),
			After: strings.Join(v.Task.DependsOn, ", "),
			Note:  v.Note,
			Deps:  []string{},
		}
		for _, id := range v.Task.DependsOn {
			if known[id] && id != t.ID && !slices.Contains(t.Deps, id) {
				t.Deps = append(t.Deps, id)
			}
		}
		if v.Jira != nil {
			t.Jira = &ganttJira{Key: v.Jira.Key, URL: webURL(v.Jira.URL), Status: v.Jira.Status}
		}
		if v.State.PRNumber != 0 || v.State.PRURL != "" {
			t.PR = &ganttPR{Number: v.State.PRNumber, URL: webURL(v.State.PRURL)}
		}
		var why []string
		for _, s := range []string{v.Problem, v.State.Reason} {
			if s != "" {
				why = append(why, s)
			}
		}
		t.Reason = strings.Join(why, " · ")

		gate, auto := "", false
		switch v.State.State {
		case state.PlanApproval:
			gate, auto = "plan", autoPlan
		case state.CodeApproval:
			gate, auto = "PR", autoCode
		case state.Human:
			gate = "human task"
		}
		// Not v.NeedsMe: a cancelled blocker sets that too.
		gateNeedsMe := gate != "" && !v.Decision && !auto
		t.Bars = ganttBars(phases, gateNeedsMe, auto, v.JiraWait && !v.Paused)
		t.show(v, phases, tl.Off, gate, gateNeedsMe, waitText(v, now))
		// Only next to a label that says so: see gateNeedsMe.
		if t.Live != nil && (t.Live.Style == "you" || t.Live.Style == "bad") {
			t.Blocks = v.Blocks
		}

		if t.Next != nil {
			for _, b := range v.Blockers {
				if s, ok := steps[b]; ok && s+1 > t.Next.Step {
					t.Next.Step = s + 1
				}
			}
			steps[t.ID] = t.Next.Step
		}
		d.Tasks = append(d.Tasks, t)
	}
	return d
}

// repoText is what the row shows as the repo: a human task says so.
func repoText(t *task.Task) string {
	if !t.Human {
		return t.Repo
	}
	return strings.TrimSpace("human " + t.Repo)
}

func ganttBars(phases []pipeline.Phase, gateNeedsMe, autoGate, jiraWait bool) []ganttBar {
	bars := []ganttBar{}
	for _, p := range phases {
		open := p.End.IsZero()
		if open && autoGate && p.Kind == pipeline.KindYou {
			continue // passes by itself
		}
		if open && jiraWait && (p.Kind == pipeline.KindPlan || p.Kind == pipeline.KindWait) {
			p.Kind, p.Note = pipeline.KindWait, "for Jira"
		}
		b := ganttBar{Kind: p.Kind, Start: ms(p.Start), End: ms(p.End), Text: kindNames[p.Kind]}
		if p.Note != "" {
			b.Text += ": " + p.Note
		}
		b.Thin = p.Kind == pipeline.KindWait || p.Kind == pipeline.KindYou && !(open && gateNeedsMe)
		bars = append(bars, b)
	}
	return bars
}

// show sets the icon and what is right of the now line. wait is its waitText.
func (t *ganttTask) show(v scheduler.TaskView, phases []pipeline.Phase, off []pipeline.Gap, gate string, gateNeedsMe bool, wait string) {
	// The state and the timeline are read one after the other, so for one
	// refresh the open phase may not match the state. Then no time is shown.
	var open pipeline.Phase
	if n := len(phases); n > 0 && phases[n-1].End.IsZero() {
		open = phases[n-1]
	}
	waiting := func(kind string) int64 {
		if open.Kind != kind {
			return 0
		}
		return ms(waitingSince(phases, off))
	}
	kind, works := workKinds[v.State.State]

	switch st := v.State.State; {
	case st == state.Cancelled:
		t.Icon, t.IconLabel, t.Cancelled = "cancelled", "cancelled", true
		t.Live = &ganttLive{Style: "muted", Text: "cancelled"}
	case st == state.Done:
		t.Icon, t.IconLabel, t.Merged = "done", "merged", true
		if v.Task.Human {
			t.IconLabel = "done"
		}
		if n := len(phases); n > 0 {
			t.MergedAt = ms(phases[n-1].End)
		}
	case v.Problem != "":
		t.Icon, t.IconLabel = "bad", "can't schedule"
		t.Live = &ganttLive{Style: "bad", Text: "can't schedule"}
	case st == state.NeedsMe:
		t.Icon, t.IconLabel = "bad", "stuck"
		t.Live = &ganttLive{Style: "bad", Text: "stuck", Since: waiting(pipeline.KindBad)}
	case gateNeedsMe:
		t.Icon, t.IconLabel = "you", "needs you"
		t.Live = &ganttLive{Style: "you", Text: gate + " needs you", Since: waiting(pipeline.KindYou)}
	case v.Paused && (works || gate != ""):
		t.Icon, t.IconLabel = "wait", "waiting"
		t.Live = &ganttLive{Style: "muted", Text: state.PausedByYou}
		if open.Note == state.PausedByYou {
			t.Live.Since = waiting(pipeline.KindWait)
		}
	case gate != "" && v.Decision:
		t.Icon, t.IconLabel = "run", "running"
		t.Live = &ganttLive{Style: "run", Text: "decided, picking up"}
	case gate != "":
		t.Icon, t.IconLabel = "run", "running"
		t.Live = &ganttLive{Style: "run", Text: "auto-approving"}
	case (st == state.New || st == state.PlanApproved) && v.NeedsMe: // a blocker was cancelled; the note says which
		t.Icon, t.IconLabel = "you", "needs you"
		t.Live = &ganttLive{Style: "you", Text: "needs you"}
	case st == state.New:
		t.Icon, t.IconLabel = "new", "not started"
		t.Next = &ganttNext{Text: "starts next"}
		if wait != "" {
			t.Next.Text = wait
		}
	case st == state.PlanApproved:
		t.Icon, t.IconLabel = "wait", "waiting"
		t.Next = &ganttNext{Text: "codes next"}
		if wait != "" {
			t.Next.Text = wait
		}
	case v.JiraWait:
		t.Icon, t.IconLabel = "wait", "waiting"
		t.Live = &ganttLive{Style: "muted", Text: "waiting for Jira"}
		if open.Kind == pipeline.KindPlan || open.Kind == pipeline.KindWait {
			t.Live.Since = ms(open.Start)
		}
	case works && v.Wait != nil:
		t.Icon, t.IconLabel = "wait", "waiting"
		t.Live = &ganttLive{Style: "muted", Text: wait}
		// A limit shows its end instead: there is no room for both.
		if open.Kind == pipeline.KindWait && v.Wait.Until.IsZero() {
			t.Live.Since = ms(open.Start)
		}
	case works && open.Kind == pipeline.KindWait: // `smc run` in a terminal, or the wait ended just now
		t.Icon, t.IconLabel = "wait", "waiting"
		t.Live = &ganttLive{Style: "muted", Text: "waiting: " + open.Note, Since: ms(open.Start)}
		if strings.HasPrefix(open.Note, "for ") {
			t.Live.Text = "waiting " + open.Note
		}
	case works:
		t.Icon, t.IconLabel = "run", "running"
		t.Live = &ganttLive{Style: "run", Kind: kind, Text: kindNames[kind]}
		if kind != pipeline.KindReview {
			t.Live.Text = strings.ToLower(t.Live.Text)
		}
		if open.Kind == kind {
			// A step runs again after a restart, so its time restarts too.
			t.Live.Since = ms(open.Start)
			if round, ok := strings.CutPrefix(open.Note, "fix round "); ok {
				t.Live.Text += " · fix " + round
			}
		}
	default: // the state can't be read
		t.Icon, t.IconLabel = "bad", "error"
		t.Live = &ganttLive{Style: "bad", Text: "error"}
		if t.Reason != "" {
			t.Reason += " · "
		}
		t.Reason += st
	}
}

// waitingSince is when the last phase really started. The timeline cuts the
// time smc was off out of every phase, but the task waited for me all along.
func waitingSince(phases []pipeline.Phase, off []pipeline.Gap) time.Time {
	i := len(phases) - 1
	for ; i > 0; i-- {
		a, b := phases[i-1], phases[i]
		if a.Kind != b.Kind || a.Note != b.Note || !onlyOff(a.End, b.Start, off) {
			break
		}
	}
	return phases[i].Start
}

// onlyOff reports whether smc was off between the two times. Up to 2s may be
// missing: the timeline drops shorter pieces between two gaps.
func onlyOff(from, to time.Time, off []pipeline.Gap) bool {
	rest, found := to.Sub(from), false
	for _, g := range off {
		start, end := g.Start, g.End
		if start.Before(from) {
			start = from
		}
		if end.IsZero() || end.After(to) {
			end = to
		}
		if end.After(start) {
			rest -= end.Sub(start)
			found = true
		}
	}
	return found && rest < 2*time.Second
}

// webURL returns raw if it is an http(s) address, else "".
func webURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return raw
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
