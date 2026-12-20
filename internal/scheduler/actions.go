package scheduler

import (
	"fmt"
	"os"
	"strings"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
)

// Decide approves or declines the gate the task waits at. planEdit, if set
// and different, replaces the plan file first (my edits).
func (p *Project) Decide(id string, approve bool, msg, planEdit string) error {
	s, err := p.Store.Get(id)
	if err != nil {
		return err
	}
	if s.State == state.Human {
		return fmt.Errorf("%s is a human task: mark it done instead", id)
	}
	if s.State != state.PlanApproval && s.State != state.CodeApproval {
		return fmt.Errorf("%s is %s, not waiting for approval", id, s.State)
	}
	if s.State == state.PlanApproval && strings.TrimSpace(planEdit) != "" {
		path := pipeline.PlanPath(p.Dir(), id)
		cur, _ := os.ReadFile(path)
		edit := strings.ReplaceAll(planEdit, "\r\n", "\n")
		if strings.TrimSpace(edit) != strings.TrimSpace(string(cur)) {
			if err := os.WriteFile(path, []byte(edit), 0o644); err != nil {
				return err
			}
			p.Store.Event(id, "plan", "edited by me")
			if !approve && strings.TrimSpace(msg) == "" {
				msg = "I edited the plan file. Review my edits and produce the full plan with them applied."
			}
		}
	}
	if err := p.Store.Decide(state.Decision{TaskID: id, Gate: s.State, Approve: approve, Message: msg}); err != nil {
		return err
	}
	verb := "declined"
	if approve {
		verb = "approved"
	}
	detail := verb + " " + strings.TrimSuffix(s.State, "_approval")
	if msg != "" {
		detail += ": " + msg
	}
	p.Store.Event(id, "decision", detail)
	p.Wake()
	return nil
}

// MarkDone says that the human task was done, so the tasks after it can move.
func (p *Project) MarkDone(id string) error {
	s, err := p.Store.Get(id)
	if err != nil {
		return err
	}
	if err := MarkDone(p.Store, s); err != nil {
		return err
	}
	p.Wake()
	return nil
}

// MarkDone is the part of Project.MarkDone that `smc done` shares.
func MarkDone(store *state.Store, s *state.Task) error {
	if s.State != state.Human {
		return fmt.Errorf("%s is %s, not a human task that waits to be marked done", s.ID, s.State)
	}
	if err := store.Decide(state.Decision{TaskID: s.ID, Gate: state.Human, Approve: true}); err != nil {
		return err
	}
	return store.Event(s.ID, "decision", "marked done by me")
}

// Retry sends a stuck task back to where it got stuck, with an optional hint.
func (p *Project) Retry(id, hint string) error {
	s, err := p.Store.Get(id)
	if err != nil {
		return err
	}
	if s.State != state.NeedsMe {
		return fmt.Errorf("%s is %s, not stuck", id, s.State)
	}
	s.State, s.Reason, s.PlanRounds, s.CodeRounds, s.ConflictTries = s.StuckFrom, "", 0, 0, 0
	if s.State == "" {
		s.State = state.New
	}
	if hint = strings.TrimSpace(hint); hint != "" {
		s.Feedback = strings.TrimSpace(s.Feedback + "\n\nHint from the human: " + hint)
		s.FeedbackFromHuman = true
	}
	// First, so the old Jira error can't send the task straight back.
	if err := p.Store.ResetJiraCheck(id, p.now()); err != nil {
		return err
	}
	if err := p.Store.Put(s); err != nil {
		return err
	}
	p.Store.Event(id, "retry", hint)
	p.Wake()
	return nil
}

// Cancel stops the task (if it's running) and marks it cancelled. Its
// worktree and PR are kept.
func (p *Project) Cancel(id string) error {
	p.mu.Lock()
	stop := p.cancels[id]
	p.mu.Unlock()
	if stop != nil {
		stop()
		p.waitStopped(id)
	}
	s, err := p.Store.Get(id)
	if err != nil {
		return err
	}
	if s.State == state.Done {
		return fmt.Errorf("%s is already done", id)
	}
	s.StuckFrom, s.State = s.State, state.Cancelled
	if err := p.Store.Put(s); err != nil {
		return err
	}
	p.Store.Event(id, "state", state.Cancelled)
	p.Wake()
	return nil
}

// Pause stops the project from starting anything new. What runs now finishes.
func (p *Project) Pause() error {
	if err := p.Store.Pause(p.now()); err != nil {
		return err
	}
	p.Wake()
	return nil
}

// Resume ends a pause, or starts a new project.
func (p *Project) Resume() error {
	if err := p.Store.Resume(p.now()); err != nil {
		return err
	}
	p.Wake()
	return nil
}

func (p *Project) waitStopped(id string) {
	for {
		p.mu.Lock()
		running, stopped := p.running[id], p.stopped
		p.mu.Unlock()
		if !running {
			return
		}
		<-stopped
	}
}
