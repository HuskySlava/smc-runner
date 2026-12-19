package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"smc-runner/internal/config"
	"smc-runner/internal/jira"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// JiraMove is a move of an issue that is due.
type JiraMove struct {
	Stage int
	To    string
	IDs   []string // the tasks it is for
	From  string   // status before an earlier try with an unclear result
	Skip  bool     // nothing to do in Jira, only to be marked as done
}

// NextJiraMove returns the earliest move that is due for the issue, or nil. It
// doesn't ask Jira. loadOK is false while some task file can't be read: that
// task may link to the same issue, so moves that need all its tasks wait.
func (e *Engine) NextJiraMove(key string, tasks []*task.Task, loadOK bool) (*JiraMove, error) {
	saved, err := e.Store.JiraMoves()
	if err != nil {
		return nil, err
	}
	var linked []*state.Task
	for _, t := range tasks {
		if t.Jira != key {
			continue
		}
		s, err := e.Store.Get(t.ID)
		if err != nil {
			return nil, err
		}
		if s.State != state.Cancelled {
			linked = append(linked, s)
		}
	}
	for _, m := range []JiraMove{
		{Stage: state.StageCoding, To: e.Proj.Jira.StartStatus},
		{Stage: state.StageReview, To: e.Proj.Jira.ReviewStatus},
		{Stage: state.StageMerged, To: e.Proj.Jira.MergedStatus},
	} {
		triggered, all, done := false, true, false
		for _, s := range linked {
			sm := saved[s.ID][m.Stage]
			switch {
			case sm.Done:
				done = true
			case !s.Got(m.Stage):
				all = false
			default:
				m.IDs = append(m.IDs, s.ID)
				triggered = triggered || s.Triggers(m.Stage)
				if sm.From != "" {
					m.From = sm.From
				}
			}
		}
		if !triggered {
			continue
		}
		switch {
		case m.To == config.Off:
			m.Skip = true
		case m.Stage == state.StageCoding:
			m.Skip = done // the first task to start moved it
		case !loadOK || !all:
			continue
		}
		return &m, nil
	}
	return nil, nil
}

// MoveJira makes every move that is due for the issue, in order. After an
// error the move is still due. Calls for the same issue must not overlap.
func (e *Engine) MoveJira(ctx context.Context, key string, tasks []*task.Task, loadOK bool) error {
	for {
		m, err := e.NextJiraMove(key, tasks, loadOK)
		if err != nil || m == nil {
			return err
		}
		if m.Skip {
			err = e.Store.FinishJiraMove(m.IDs, m.Stage, "")
		} else {
			err = e.moveJira(ctx, key, tasks, m)
		}
		if err != nil {
			return err
		}
	}
}

// moveJira makes one move, or finds that it isn't needed or allowed.
func (e *Engine) moveJira(ctx context.Context, key string, tasks []*task.Task, m *JiraMove) error {
	at := e.Now()
	is, err := e.readJira(ctx, key)
	if err != nil {
		return ctxOr(ctx, err)
	}
	finish := func(event string) error {
		if err := e.Store.FinishJiraMove(m.IDs, m.Stage, event); err != nil {
			return err
		}
		if event != "" {
			e.say("%s: jira: %s", strings.Join(m.IDs, ", "), event)
		}
		return nil
	}
	cur := is.Status.Name
	switch {
	case strings.EqualFold(cur, m.To):
		if m.From == "" {
			return finish("")
		}
		// The earlier try worked after all.
		if err := finish(movedEvent(key, m.From, cur)); err != nil {
			return err
		}
		return e.saveJira(key, tasks, is, at)
	case m.From != "" && !strings.EqualFold(cur, m.From):
		// The earlier try worked or someone moved it: either way, not ours to move now.
		return finish("")
	}
	back, err := e.movesBack(ctx, key, is, m)
	if err != nil {
		return ctxOr(ctx, err)
	}
	if back {
		return finish("")
	}

	// Saved first: if the result is unclear, the next try can tell what happened.
	if err := e.Store.TryJiraMove(m.IDs, m.Stage, cur); err != nil {
		return err
	}
	if err := e.Jira.Move(ctx, key, m.To); err != nil {
		if ctx.Err() != nil || errors.Is(err, jira.ErrUnavailable) {
			return ctxOr(ctx, err)
		}
		return finish("warning: " + err.Error())
	}
	if err := finish(movedEvent(key, cur, m.To)); err != nil {
		return err
	}
	at = e.Now()
	if now, err := e.readJira(ctx, key); err == nil {
		is = now
	} else {
		is.Status.Name = m.To
	}
	return e.saveJira(key, tasks, is, at)
}

// movesBack reports whether the issue is already further along than the move.
func (e *Engine) movesBack(ctx context.Context, key string, is *jira.Issue, m *JiraMove) (bool, error) {
	const done = "done"
	switch {
	case m.Stage == state.StageCoding:
		return is.Status.Category != "new", nil
	case is.Status.Category != done:
		return false, nil
	case m.Stage == state.StageReview:
		return true, nil
	}
	// After the merge, from one done status to another is fine.
	ts, err := e.Jira.Transitions(ctx, key)
	if err != nil {
		return false, err
	}
	for _, t := range ts {
		if strings.EqualFold(t.To.Name, m.To) {
			return t.To.Category != done, nil
		}
	}
	return false, nil // not allowed: the try gives the warning
}

// saveJira saves the issue for every task linked to it.
func (e *Engine) saveJira(key string, tasks []*task.Task, is *jira.Issue, at time.Time) error {
	for _, t := range tasks {
		if t.Jira != key {
			continue
		}
		if err := e.Store.PutJiraCheck(t.ID, &state.JiraCheck{Key: key, At: at, Issue: jiraCopy(key, is, at)}); err != nil {
			return err
		}
	}
	return nil
}

func movedEvent(key, from, to string) string { return fmt.Sprintf("%s: %s → %s", key, from, to) }

// ctxOr returns the context's error if it ended, else err.
func ctxOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
