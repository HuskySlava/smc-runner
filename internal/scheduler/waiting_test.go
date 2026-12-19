package scheduler

import (
	"slices"
	"strings"
	"testing"

	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// graph makes tasks from lines like "B plan_approved A C": id, state, blockers.
func graph(lines ...string) ([]*task.Task, map[string]*state.Task) {
	var tasks []*task.Task
	states := map[string]*state.Task{}
	for _, l := range lines {
		f := strings.Fields(l)
		tasks = append(tasks, &task.Task{ID: f[0], DependsOn: f[2:]})
		states[f[0]] = &state.Task{ID: f[0], State: f[1]}
	}
	return tasks, states
}

func TestBlocks(t *testing.T) {
	for _, tt := range []struct {
		name  string
		graph []string
		want  int
	}{
		{"nobody waits", []string{"A needs_me", "B new"}, 0},
		{"its own blockers don't count", []string{"X coding", "A needs_me X"}, 0},
		{"chain", []string{"A needs_me", "B plan_approved A", "C new B", "D new C"}, 3},
		{"diamond", []string{"A needs_me", "B new A", "C new A", "D new B C"}, 3},
		{"same blocker twice", []string{"A needs_me", "B new A A"}, 1},
		{"merged and cancelled", []string{"A needs_me", "B done A", "C cancelled A", "D new A"}, 1},
		{"not through merged or cancelled", []string{"A needs_me", "B done A", "C cancelled A", "D new B", "E new C"}, 0},
		{"but around them", []string{"A needs_me", "B cancelled A", "C new A", "D new B C"}, 2},
		{"cycle", []string{"A new C", "B new A", "C new B"}, 2},
		{"itself", []string{"A new A"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tasks, states := graph(tt.graph...)
			if got := blocks("A", tasks, states); got != tt.want {
				t.Fatalf("got %d, want %d", got, tt.want)
			}
		})
	}
}

func TestHeldBy(t *testing.T) {
	others := []string{"N new", "P plan_approval", "R plan_approved", "C coding", "D done", "X cancelled"}
	for _, tt := range []struct{ task, want string }{
		{"T new N P R C D X", "N P X"},               // until their plans are approved
		{"T plan_approved N P R C D X", "N P R C X"}, // until they are merged
		{"T new P N P", "P N"},
		{"T new R D", ""},
		{"T planning N P R C D X", "N P X"}, // a re-plan waits like the first plan
		{"T plan_approved D", ""},
		{"T new", ""},
		{"T plan_approval N", ""},
		{"T coding N", ""},
		{"T needs_me N", ""},
		{"T cancelled N", ""},
	} {
		tasks, states := graph(append(others, tt.task)...)
		if got := heldBy(tasks[len(others)], states); !slices.Equal(got, strings.Fields(tt.want)) {
			t.Errorf("%s: held by %v, want %s", tt.task, got, tt.want)
		}
	}
}

func TestSnapshotWaiting(t *testing.T) {
	proj, _, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A", "C": "B"})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	put := func(id, st, from string) {
		t.Helper()
		if err := p.Store.Put(&state.Task{ID: id, State: st, StuckFrom: from}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id string, blocks int, heldBy ...string) {
		t.Helper()
		for _, v := range p.Snapshot().Tasks {
			if v.Task.ID == id && (v.Blocks != blocks || !slices.Equal(v.HeldBy, heldBy)) {
				t.Errorf("%s is %s: blocks %d, held by %v; want %d, %v", id, v.State.State, v.Blocks, v.HeldBy, blocks, heldBy)
			}
		}
	}

	put("A", state.PlanApproval, "")
	check("A", 2)
	check("B", 0, "A")
	check("C", 0, "B")
	put("A", state.Coding, "") // doesn't need me
	put("B", state.PlanApproved, "")
	check("A", 0)
	check("B", 0, "A")
	check("C", 0)
	put("B", state.NeedsMe, state.PlanApproved) // stuck: no waiting reason
	check("B", 1)
	put("B", state.Cancelled, "")
	check("B", 0)
}
