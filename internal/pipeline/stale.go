package pipeline

import (
	"fmt"
	"path/filepath"
	"slices"

	"smc-runner/internal/config"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// inPlanning is true while the plan can still change (before coding).
func inPlanning(s *state.Task) bool {
	st := s.State
	if st == state.NeedsMe {
		st = s.StuckFrom
	}
	switch st {
	case state.Planning, state.PlanReview, state.PlanApproval, state.PlanApproved:
		return true
	}
	return false
}

// Stale says why a plan no longer fits: the task file changed, its
// dependencies changed, a blocker was re-planned, or the Jira issue's text
// changed. Only plans that are not coded yet can be stale.
func Stale(store *state.Store, t *task.Task, s *state.Task) (string, error) {
	if s.PlanVersion == 0 || !inPlanning(s) {
		return "", nil
	}
	if s.State == state.Planning && (s.PlanSession == "" || s.Feedback == "") {
		// It plans from scratch anyway, and reads everything again then. It may
		// wait a long time first (blockers, a pause): don't re-plan it on every pass.
		return "", nil
	}
	if s.TaskHash != "" && s.TaskHash != t.Hash {
		return "task file changed", nil
	}
	var had []string
	for id := range s.BlockerPlans {
		had = append(had, id)
	}
	now := slices.Clone(t.DependsOn)
	slices.Sort(had)
	slices.Sort(now)
	if !slices.Equal(had, now) {
		return "dependencies changed", nil
	}
	for _, id := range t.DependsOn {
		b, err := store.Get(id)
		if err != nil {
			return "", err
		}
		if b.PlanVersion != s.BlockerPlans[id] {
			return fmt.Sprintf("plan of %s changed", id), nil
		}
	}
	c, err := store.JiraCheck(t.ID)
	if err != nil {
		return "", err
	}
	if jiraEdited(t, s, c) {
		return "Jira issue changed", nil
	}
	return "", nil
}

// codingStarted is true from coding until the merge, also while stuck there.
func codingStarted(s *state.Task) bool {
	return !inPlanning(s) && s.State != state.Done && s.State != state.Cancelled && s.State != state.New
}

// ChangedLate reports a task file edited after coding started; the change is
// not applied, so the UI should say so.
func ChangedLate(t *task.Task, s *state.Task) bool {
	return s.TaskHash != "" && s.TaskHash != t.Hash && codingStarted(s)
}

// Replan resets a task to plan from scratch.
func Replan(store *state.Store, s *state.Task, why string) error {
	if _, err := store.TakeDecision(s.ID, state.PlanApproval); err != nil {
		return err
	}
	s.State, s.StuckFrom, s.Reason = state.Planning, "", ""
	s.PlanSession, s.Feedback, s.PlanRounds = "", "", 0
	if err := store.Put(s); err != nil {
		return err
	}
	return store.Event(s.ID, "stale", why)
}

// PlanPath is the task's current plan file.
func PlanPath(projectDir, id string) string {
	return filepath.Join(config.SMCDir(projectDir), "plans", id, "plan.md")
}

// LogDir holds the task's step logs.
func LogDir(projectDir, id string) string {
	return filepath.Join(config.SMCDir(projectDir), "logs", id)
}
