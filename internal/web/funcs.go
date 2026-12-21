package web

import (
	"fmt"
	"html/template"
	"strings"
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
)

var labels = map[string]string{
	state.New:          "not started",
	state.Planning:     "planning",
	state.PlanReview:   "AI reviews plan",
	state.PlanApproval: "plan needs you",
	state.PlanApproved: "plan approved · waits for blockers",
	state.Coding:       "coding",
	state.Checks:       "tests & lint",
	state.CodeReview:   "AI reviews code",
	state.CodeApproval: "PR needs you",
	state.Merging:      "merging",
	state.Human:        "human task · needs you",
	state.Done:         "merged",
	state.NeedsMe:      "stuck · needs you",
	state.Cancelled:    "cancelled",
}

var funcs = template.FuncMap{
	"gate": func(v scheduler.TaskView) string {
		switch {
		case isPlanGate(v):
			return "plan"
		case isCodeGate(v):
			return "code"
		case isHumanGate(v):
			return "human"
		case isStuck(v):
			return "stuck"
		}
		return ""
	},
	"trunc": trunc,
	"label": func(v scheduler.TaskView) string {
		if v.Problem != "" {
			return "can't schedule"
		}
		l := labels[v.State.State]
		if l == "" {
			l = v.State.State
		}
		if v.Task.Human && v.State.State == state.Done {
			l = "done"
		}
		if v.Decision {
			l += " · decided"
			if !v.Paused {
				l += ", picking up"
			}
		} else if (v.State.State == state.PlanApproval || v.State.State == state.CodeApproval) && !v.NeedsMe {
			l = strings.Replace(l, "needs you", "auto-approving", 1)
		}
		if v.State.State == state.New && len(v.Blockers) > 0 || v.State.State == state.Planning && len(v.HeldBy) > 0 {
			l = "waits for blocker plans"
			if v.Task.Human {
				l = "human task · waits for blockers"
			}
		}
		if v.Paused {
			if v.State.State == state.PlanApproved {
				l = "plan approved" // its blockers are merged
			}
			l += " · " + state.PausedByYou
		} else if v.JiraWait {
			l = "waits for Jira"
		}
		return l
	},
	// class is the colour family for a task.
	"class": func(v scheduler.TaskView) string {
		switch {
		case v.Problem != "" || v.State.State == state.NeedsMe:
			return "bad"
		case v.NeedsMe:
			return "you"
		case v.Running:
			return "run"
		case v.State.State == state.Done:
			return "ok"
		case v.State.State == state.Cancelled:
			return "off"
		}
		return "idle"
	},
	"isPlanGate":  isPlanGate,
	"isCodeGate":  isCodeGate,
	"isHumanGate": isHumanGate,
	"isStuck":     isStuck,
	"canCancel": func(v scheduler.TaskView) bool {
		return v.State.State != state.Done && v.State.State != state.Cancelled
	},
	"pct": func(f float64) string { return fmt.Sprintf("%.0f%%", f*100) },
	"pctNum": func(f float64) string {
		if f > 1 {
			f = 1
		}
		return fmt.Sprintf("%.0f", f*100)
	},
	"money": func(f float64) string { return fmt.Sprintf("$%.2f", f) },
	"dur": func(d any) string {
		switch v := d.(type) {
		case time.Duration:
			return v.Round(time.Second).String()
		case int64:
			return (time.Duration(v) * time.Millisecond).Round(time.Second).String()
		}
		return ""
	},
	"when": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		if time.Since(t) < 24*time.Hour && t.Day() == time.Now().Day() {
			return t.Local().Format("15:04")
		}
		return t.Local().Format("Jan 2 15:04")
	},
	"ago":        ago,
	"resets":     resets,
	"windowName": pipeline.WindowName,
	"join":       func(s []string) string { return strings.Join(s, ", ") },
	"add":        func(a, b int) int { return a + b },
	"steps":      func(s string) string { return strings.ReplaceAll(s, "_", " ") },
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t).Round(time.Second)
	if d < time.Minute {
		return "just now"
	}
	return strings.TrimSuffix(d.Round(time.Minute).String(), "0s") + " ago"
}

// clock shows a local time, with the weekday in the coming days and the date
// on any other day.
func clock(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	// Count in UTC, where every day has 24 hours.
	day := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
	switch days := int(day(t).Sub(day(now)).Hours() / 24); {
	case days == 0:
		return t.Format("15:04")
	case days >= 1 && days <= 6:
		return t.Format("Mon 15:04")
	}
	return t.Format("Jan 2 15:04")
}

// resets says when a usage window resets, or did if the reading is older than
// that; "" if unknown.
func resets(t time.Time) string {
	if t.Unix() <= 0 {
		return ""
	}
	now := time.Now()
	if t.After(now) {
		return "resets " + clock(t, now)
	}
	return "reset " + clock(t, now)
}

// waitText says what a task that can't go on waits for, or "".
func waitText(v scheduler.TaskView, now time.Time) string {
	if v.Wait != nil {
		return stepWaitText(v.Wait, now)
	}
	if len(v.HeldBy) == 0 {
		return ""
	}
	text := "after " + v.HeldBy[0]
	if v.State.State == state.PlanApproved {
		text = "codes " + text
	}
	if n := len(v.HeldBy) - 1; n > 0 {
		text += fmt.Sprintf(" +%d", n)
	}
	return text
}

// stepWaitText says what a running step waits for.
func stepWaitText(w *pipeline.Waiting, now time.Time) string {
	until := w.Until.Local()
	switch {
	case w.Until.IsZero():
		return "waiting for a free slot"
	case until.Format(time.DateOnly) == now.Local().Format(time.DateOnly):
		return "Claude limit, until " + until.Format("15:04")
	}
	return "Claude limit, until " + until.Format("Jan 2 15:04")
}

// trunc puts s on one line and cuts it to n characters.
func trunc(n int, s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func isPlanGate(v scheduler.TaskView) bool { return v.State.State == state.PlanApproval && !v.Decision }
func isCodeGate(v scheduler.TaskView) bool { return v.State.State == state.CodeApproval && !v.Decision }
func isHumanGate(v scheduler.TaskView) bool {
	return v.State.State == state.Human && !v.Decision
}
func isStuck(v scheduler.TaskView) bool { return v.State.State == state.NeedsMe }
