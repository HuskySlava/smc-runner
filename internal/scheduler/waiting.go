package scheduler

import (
	"slices"

	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// heldBy returns the blockers that keep t from its next step now: from planning
// until their plans are approved, from coding until they are merged.
func heldBy(t *task.Task, states map[string]*state.Task) []string {
	var passes func(*state.Task) bool
	switch states[t.ID].State {
	case state.New, state.Planning:
		passes = (*state.Task).PlanIsApproved
		if t.Human {
			passes = func(b *state.Task) bool { return b.State == state.Done }
		}
	case state.PlanApproved:
		passes = func(b *state.Task) bool { return b.State == state.Done }
	default:
		return nil
	}
	var out []string
	for _, id := range t.DependsOn {
		if b := states[id]; (b == nil || !passes(b)) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// blocks counts the unfinished tasks that wait for id, directly or through
// other unfinished tasks.
func blocks(id string, tasks []*task.Task, states map[string]*state.Task) int {
	dependents := map[string][]string{}
	for _, t := range tasks {
		for _, d := range t.DependsOn {
			dependents[d] = append(dependents[d], t.ID)
		}
	}
	seen := map[string]bool{id: true} // also ends cycles
	for todo := []string{id}; len(todo) > 0; todo = todo[1:] {
		for _, d := range dependents[todo[0]] {
			if !seen[d] && !finished(states[d]) {
				seen[d] = true
				todo = append(todo, d)
			}
		}
	}
	return len(seen) - 1
}

// finished reports whether the task is merged or cancelled.
func finished(s *state.Task) bool { return s.State == state.Done || s.State == state.Cancelled }
