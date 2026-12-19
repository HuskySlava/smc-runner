package web

import (
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
)

// counts is how many tasks are in each group. Every task is in exactly one, so
// the groups add up to Total.
type counts struct {
	Total, Merged, Cancelled, NeedYou, Running, Waiting, NotStarted int

	FirstNeedsYou string // task id
}

// countTasks groups the tasks. FirstNeedsYou is the first in the given order.
func countTasks(views []scheduler.TaskView) counts {
	c := counts{Total: len(views)}
	for _, v := range views {
		switch {
		case v.State.State == state.Done:
			c.Merged++
		case v.State.State == state.Cancelled:
			c.Cancelled++
		case v.NeedsMe:
			if c.NeedYou == 0 {
				c.FirstNeedsYou = v.Task.ID
			}
			c.NeedYou++
		case v.Wait != nil || v.JiraWait: // held, even though Running is true
			c.Waiting++
		case v.Running:
			c.Running++
		case v.State.State == state.New:
			c.NotStarted++
		default: // between steps, such as an approved plan whose blockers aren't merged
			c.Waiting++
		}
	}
	return c
}

// usageData is the last seen Claude usage. No windows = no reading.
type usageData struct {
	Windows []usageWindow
	SeenAt  time.Time
	PauseAt float64 // 0 = never
}

type usageWindow struct {
	pipeline.Window
	PauseAt float64
}

func (s *Server) usage() (usageData, []pipeline.LimitHit) {
	windows, hits, seenAt := s.Usage.Snapshot()
	d := usageData{SeenAt: seenAt}
	if s.Usage != nil {
		d.PauseAt = s.Usage.PauseAt
	}
	for _, w := range windows {
		d.Windows = append(d.Windows, usageWindow{w, d.PauseAt})
	}
	return d, hits
}

// banner is a line above the gantt about the whole project.
type banner struct {
	Class string // a colour family from app.css
	Text  string
}

// limitBanner says that tasks wait for the Claude limit, or is nil. With
// several times the latest counts: a task that wakes earlier pauses again.
func limitBanner(views []scheduler.TaskView, now time.Time) *banner {
	var until time.Time
	for _, v := range views {
		if v.Wait != nil && v.Wait.Until.After(until) {
			until = v.Wait.Until
		}
	}
	if until.IsZero() {
		return nil
	}
	return &banner{Class: "idle", Text: "Paused by the Claude limit, continues at " + clock(until, now)}
}
