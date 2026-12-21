package scheduler

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"smc-runner/internal/notify"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
)

// groupFor is how long a task that needs me waits for others to join its
// notification.
const groupFor = 5 * time.Second

// usageWindows are the usage windows I hear about, by Claude Code's name.
var usageWindows = map[string]string{
	"five_hour": "5-hour limit",
	"seven_day": "weekly limit",
}

// Notices turns what happens into desktop notifications. What it sees first
// (after a restart, say) is only the starting point. Safe for concurrent use.
type Notices struct {
	Notifier  notify.Notifier // must not block
	UsageStep int             // percent; 0 = no usage notifications

	now func() time.Time // overridable in tests

	mu       sync.Mutex
	projects map[string]*seenProject // by folder
	windows  map[string]*seenWindow
	pending  []waiting // tasks for the next "needs you" notification
	since    time.Time // when the first of them was added
}

type seenProject struct {
	start  time.Time
	tasks  map[string]seenTask
	moved  bool // a task finished since the last "finished" notification
	review int  // the newest finished review so far
}

type seenTask struct {
	needsMe  bool
	at       time.Time // its last NeedsMeAt
	finished bool
}

type seenWindow struct {
	resetsAt time.Time
	step     int // highest reached
}

// waiting is a task that needs me.
type waiting struct{ dir, project, id, title, reason string }

// observe compares a project with how it was last time.
func (n *Notices) observe(snap Snapshot, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	p := n.projects[snap.Dir]
	first := p == nil
	if first {
		p = &seenProject{start: now, tasks: map[string]seenTask{}}
		if n.projects == nil {
			n.projects = map[string]*seenProject{}
		}
		n.projects[snap.Dir] = p
	}

	if r := snap.Review.Last; r != nil && r.Number > p.review {
		p.review = r.Number
		if !first && r.Ended.After(p.start) {
			body := "See the project's page."
			if r.Status == state.ReviewFailed {
				body = short(r.Reason)
			}
			n.Notifier.Send("smc: review of "+snap.Name+" "+snap.Review.Result(), body)
		}
	}

	present := map[string]bool{}
	merged, cancelled := 0, 0
	for _, v := range snap.Tasks {
		id, s := v.Task.ID, v.State
		present[id] = true
		if strings.HasPrefix(s.State, "error:") {
			continue // couldn't be read this time
		}
		old, known := p.tasks[id]
		cur := seenTask{at: s.NeedsMeAt}
		switch s.State {
		case state.Done:
			merged++
			cur.finished = true
		case state.Cancelled:
			cancelled++
			cur.finished = true
		}
		cur.needsMe = v.NeedsMe && !cur.finished
		p.tasks[id] = cur
		if known && cur.finished && !old.finished {
			p.moved = true
		}
		w := waiting{dir: snap.Dir, project: snap.Name, id: id, title: short(v.Task.Title), reason: short(reason(v))}
		n.track(w, cur.needsMe, !first && isNew(v, old, known, p.start), now)
	}
	if snap.LoadErr != "" {
		return // a file may be half-saved: missing tasks may come back
	}
	n.drop(func(w waiting) bool { return w.dir == snap.Dir && !present[w.id] })
	if p.moved && len(snap.Tasks) > 0 && merged+cancelled == len(snap.Tasks) {
		p.moved = false
		body := fmt.Sprintf("%d merged", merged)
		if cancelled > 0 {
			body += fmt.Sprintf(", %d cancelled", cancelled)
		}
		n.Notifier.Send("smc: "+snap.Name+" is finished", body)
	}
}

// isNew reports whether a task that needs me does so for a new reason. At a
// gate or stuck only NeedsMeAt tells: NeedsMe flickers while my decision is
// being taken.
func isNew(v TaskView, old seenTask, known bool, start time.Time) bool {
	switch v.State.State {
	case state.PlanApproval, state.CodeApproval, state.Human, state.NeedsMe:
		if at := v.State.NeedsMeAt; known && !at.Equal(old.at) || !known && at.After(start) {
			return true
		}
		if v.Problem == "" {
			return false
		}
	}
	return !old.needsMe
}

// track adds, refreshes or drops a task in the next notification.
func (n *Notices) track(w waiting, needsMe, isNew bool, now time.Time) {
	if !needsMe {
		n.drop(func(o waiting) bool { return o.dir == w.dir && o.id == w.id })
		return
	}
	for i, o := range n.pending {
		if o.dir == w.dir && o.id == w.id {
			n.pending[i] = w
			return
		}
	}
	if isNew {
		if len(n.pending) == 0 {
			n.since = now
		}
		n.pending = append(n.pending, w)
	}
}

func (n *Notices) drop(match func(waiting) bool) {
	var keep []waiting
	for _, w := range n.pending {
		if !match(w) {
			keep = append(keep, w)
		}
	}
	n.pending = keep
}

// flush sends the tasks that need me once others had time to join.
func (n *Notices) flush(now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.pending) == 0 || now.Sub(n.since) < groupFor {
		return
	}
	title := "smc: " + n.pending[0].project + " needs you"
	var lines []string
	for _, w := range n.pending {
		line := fmt.Sprintf("%s - %s: %s", w.id, w.title, w.reason)
		if len(n.pending) > 1 {
			line = "[" + w.project + "] " + line
		}
		lines = append(lines, line)
	}
	if len(lines) > 1 {
		title = fmt.Sprintf("smc: %d tasks need you", len(lines))
	}
	n.pending = nil
	n.Notifier.Send(title, strings.Join(lines, "\n"))
}

// Reading notifies when a usage window passes another step.
func (n *Notices) Reading(windows []pipeline.Window) {
	if n.UsageStep <= 0 {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, w := range windows {
		limit, ok := usageWindows[w.Name]
		if !ok || w.ResetsAt.Unix() <= 0 {
			continue
		}
		pct := int(w.Utilization*100 + 1e-6) // 0.29*100 is just under 29
		step := pct / n.UsageStep
		old := n.windows[w.Name]
		if old == nil {
			if n.windows == nil {
				n.windows = map[string]*seenWindow{}
			}
			n.windows[w.Name] = &seenWindow{resetsAt: w.ResetsAt, step: step}
			continue
		}
		switch moved := w.ResetsAt.Sub(old.resetsAt); {
		case moved < -time.Minute:
			continue // an old reading
		case moved > time.Minute:
			old.step = 0 // the window was reset
		}
		old.resetsAt = w.ResetsAt
		if step > old.step {
			old.step = step
			n.Notifier.Send("smc: Claude usage",
				fmt.Sprintf("Claude usage: %d%% of your %s, resets %s", pct, limit, n.clock(w.ResetsAt)))
		}
	}
}

// Paused notifies that work waits for the usage limit.
func (n *Notices) Paused(until time.Time) {
	n.Notifier.Send("smc: paused on the Claude usage limit", "Work continues at "+n.clock(until)+".")
}

// Resumed notifies that the pause is over.
func (n *Notices) Resumed() {
	n.Notifier.Send("smc: work resumed", "The pause on the Claude usage limit is over.")
}

// clock shows a local time, with the date if it isn't today.
func (n *Notices) clock(t time.Time) string {
	now := time.Now()
	if n.now != nil {
		now = n.now()
	}
	t, now = t.Local(), now.Local()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("Jan 2 15:04")
}

// reason says what a task that needs me waits for.
func reason(v TaskView) string {
	if v.Problem != "" {
		return "can't be scheduled: " + v.Problem
	}
	switch v.State.State {
	case state.PlanApproval:
		return "approve the plan"
	case state.CodeApproval:
		return "approve the PR"
	case state.Human:
		return "human task: do it, then mark it done"
	case state.NeedsMe:
		return "stuck: " + v.State.Reason
	}
	return "blocked by a cancelled task"
}

// short puts s on one line of at most about 120 characters.
func short(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return string(r)
}
