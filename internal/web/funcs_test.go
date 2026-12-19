package web

import (
	"testing"
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
)

func TestWaitText(t *testing.T) {
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.Local)
	until := func(d time.Duration) *pipeline.Waiting { return &pipeline.Waiting{Until: now.Add(d).UTC()} }
	for _, tt := range []struct {
		name, state string
		heldBy      []string
		wait        *pipeline.Waiting
		want        string
	}{
		{"not planned", state.New, []string{"A"}, nil, "after A"},
		{"plan ready", state.PlanApproved, []string{"A"}, nil, "codes after A"},
		{"several", state.New, []string{"A", "B", "C"}, nil, "after A +2"},
		{"several, plan ready", state.PlanApproved, []string{"A", "B"}, nil, "codes after A +1"},
		{"limit today", state.Coding, nil, until(45 * time.Minute), "Claude limit, until 15:45"},
		{"limit on another day", state.Coding, nil, until(24 * time.Hour), "Claude limit, until Dec 17 15:00"},
		{"slot", state.Planning, nil, &pipeline.Waiting{}, "waiting for a free slot"},
		{"not waiting", state.Coding, nil, nil, ""},
	} {
		v := view("T", tt.state)
		v.HeldBy, v.Wait = tt.heldBy, tt.wait
		if got := waitText(v, now); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
