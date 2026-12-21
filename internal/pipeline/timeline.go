package pipeline

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"smc-runner/internal/state"
)

// Phase kinds.
const (
	KindPlan   = "plan"
	KindCode   = "code"
	KindTests  = "tests"
	KindReview = "review" // the note says plan or code
	KindMerge  = "merge"
	KindWait   = "wait" // can't go on, and it isn't my turn; the note says why
	KindYou    = "you"  // waits for my approval; the note says plan or PR
	KindBad    = "bad"  // stuck; the note is the reason
)

// Why a step waits (the note of its wait phase).
const (
	waitUsage = "Claude usage limit"
	waitSlot  = "for a free slot"
)

const (
	minWait  = 2 * time.Second  // shorter waits and leftovers are noise
	offAfter = 90 * time.Second // not seen for this long = not running
)

// Phase is what a task was doing for a while.
type Phase struct {
	Kind       string
	Start, End time.Time // zero End = still going on
	Note       string
}

// Gap is a time smc was not running.
type Gap struct {
	Start, End time.Time // zero End = still off
}

// Blocker is a task another one waits for.
type Blocker struct {
	ID       string
	MergedAt time.Time // zero = not merged
}

// MergedAt is when the task was done, or zero.
func MergedAt(ev []state.Event) time.Time {
	for _, e := range ev {
		if e.Kind == "state" && e.Detail == state.Done {
			return e.At
		}
	}
	return time.Time{}
}

// forever stands for "still going on" inside this file, so ends compare.
var forever = time.Unix(1<<40, 0)

func orForever(end time.Time) time.Time {
	if end.IsZero() {
		return forever
	}
	return end
}

// OffGaps returns the times between and after the given runs of smc. What
// happened before the first one is unknown, so it is not a gap.
func OffGaps(procs []state.Process, now time.Time) []Gap {
	if len(procs) == 0 {
		return nil
	}
	procs = append([]state.Process(nil), procs...)
	sort.SliceStable(procs, func(i, j int) bool { return procs[i].Start.Before(procs[j].Start) })
	var out []Gap
	seen := procs[0].Seen
	for _, p := range procs[1:] {
		if p.Start.After(seen) {
			out = append(out, Gap{Start: seen, End: p.Start})
		}
		if p.Seen.After(seen) {
			seen = p.Seen // serve and run can overlap
		}
	}
	if now.Sub(seen) > offAfter {
		out = append(out, Gap{Start: seen})
	}
	return out
}

// Phases builds a task's timeline from its events and waits (both oldest
// first), leaving out the time smc was off. codeFix is the retry limit.
func Phases(ev []state.Event, waits []state.Wait, blockers []Blocker, off []Gap, codeFix int, now time.Time) []Phase {
	waits = endWaits(waits, off)
	var out []Phase
	for _, p := range walk(ev, blockers, codeFix) {
		pieces := []Phase{p}
		switch p.Kind {
		case KindPlan, KindCode, KindTests, KindReview, KindMerge, KindYou, "":
			pieces = cutWaits(p, waits, now)
		}
		for _, g := range off {
			pieces = cutGap(pieces, g)
		}
		for _, c := range pieces {
			if c.Kind == "" {
				continue // see blockerWaits
			}
			// Auto approvals pass a gate in milliseconds, and cutting leaves slivers.
			if c.End.Sub(c.Start) < minWait && (c != p || c.Kind == KindYou || c.Kind == KindWait) {
				continue
			}
			if c.End.Equal(forever) {
				c.End = time.Time{}
			}
			out = append(out, c)
		}
	}
	return out
}

// walk turns the events into phases, as if smc never waited or stopped.
func walk(ev []state.Event, blockers []Blocker, codeFix int) []Phase {
	var out []Phase
	cur, back := state.New, "" // back is where a retry continues
	rounds := 0                // mirrors state.Task.CodeRounds
	open := false
	// enter closes the open phase and opens the one for the new state, if it has one.
	enter := func(st, note string, at time.Time) {
		if open {
			out[len(out)-1].End = at
		}
		cur = st
		p := Phase{Start: at, End: forever, Note: note}
		switch st {
		case state.Planning:
			p.Kind = KindPlan
		case state.PlanReview:
			p.Kind, p.Note = KindReview, "plan"
		case state.PlanApproval:
			p.Kind, p.Note = KindYou, "plan"
		case state.PlanApproved:
			p.Kind = KindWait // becomes blockerWaits below
		case state.Coding:
			p.Kind = KindCode
		case state.Checks:
			p.Kind = KindTests
		case state.CodeReview:
			p.Kind, p.Note = KindReview, "code"
		case state.CodeApproval:
			p.Kind, p.Note = KindYou, "PR"
		case state.Merging:
			p.Kind = KindMerge
		case state.Human:
			p.Kind, p.Note = KindYou, "human task"
		case state.NeedsMe:
			p.Kind = KindBad
		}
		if open = p.Kind != ""; open {
			out = append(out, p)
		}
	}
	for _, e := range ev {
		switch e.Kind {
		case "state":
			st, reason, _ := strings.Cut(e.Detail, ": ") // "needs_me: reason"
			note := ""
			switch st {
			case state.NeedsMe:
				back, note = retryState(cur, reason), reason
			case state.Coding:
				switch cur {
				case state.Checks, state.CodeReview, state.Merging:
					rounds++
					note = fmt.Sprintf("fix round %d of %d", rounds, codeFix)
				}
			case state.CodeApproval:
				rounds = 0
			}
			if cur == state.Checks && (st == state.Coding || strings.HasPrefix(reason, "checks failed (")) {
				out[len(out)-1].Note = "failed"
			}
			enter(st, note, e.At)
		case "retry":
			if cur == state.NeedsMe {
				rounds = 0
				enter(back, "", e.At)
			}
		case "stale":
			rounds = 0
			enter(state.Planning, "", e.At)
		}
	}

	var all []Phase
	for _, p := range out {
		if p.Kind == KindWait {
			all = append(all, blockerWaits(p, blockers)...)
		} else {
			all = append(all, p)
		}
	}
	return all
}

// retryState is the state a retry continues from after getting stuck in st.
// At a retry limit the engine moves the task on before it gives up.
func retryState(st, reason string) string {
	switch {
	case strings.HasPrefix(reason, "checks failed ("), strings.HasPrefix(reason, "code review declined"):
		return state.Coding
	case strings.HasPrefix(reason, "plan review declined"):
		return state.Planning
	}
	return st
}

// blockerWaits splits the time after the plan's approval at each merge, so
// every note names only the blockers still missing. The time after the last
// merge gets no kind: only a pause in it is shown.
func blockerWaits(p Phase, blockers []Blocker) []Phase {
	var out []Phase
	for from := p.Start; from.Before(p.End); {
		to := p.End
		var ids []string
		for _, b := range blockers {
			merged := orForever(b.MergedAt)
			if !merged.After(from) {
				continue
			}
			ids = append(ids, b.ID)
			if merged.Before(to) {
				to = merged
			}
		}
		if len(ids) == 0 {
			out = append(out, Phase{Start: from, End: p.End})
			break
		}
		out = append(out, Phase{Kind: KindWait, Start: from, End: to, Note: "for " + strings.Join(ids, ", ") + " to merge"})
		from = to
	}
	return out
}

// endWaits gives every open wait an end. One left open by a crash ends when
// smc went off, or at the latest when the task waits again. A pause goes on
// while smc is off.
func endWaits(waits []state.Wait, off []Gap) []state.Wait {
	waits = append([]state.Wait(nil), waits...)
	for i := range waits {
		w := &waits[i]
		if !w.End.IsZero() {
			continue
		}
		w.End = forever
		if i+1 < len(waits) {
			w.End = waits[i+1].Start
		}
		if w.Why == state.PausedByYou {
			continue
		}
		for _, g := range off {
			if !orForever(g.End).After(w.Start) {
				continue
			}
			if g.Start.Before(w.End) {
				w.End = g.Start
			}
			break
		}
	}
	return waits
}

// cutWaits splits a step around the waits that started in it, and a pause that
// was on already.
func cutWaits(p Phase, waits []state.Wait, now time.Time) []Phase {
	var out []Phase
	rest := p
	for _, w := range waits {
		if w.Why == state.PausedByYou && w.Start.Before(rest.Start) && rest.Start.Before(w.End) {
			w.Start = rest.Start // re-planned while held, say
		}
		if w.Start.Before(rest.Start) || !w.Start.Before(p.End) {
			continue
		}
		end := w.End
		if p.End.Before(end) {
			end = p.End
		}
		until := end
		if until.Equal(forever) {
			until = now
		}
		if until.Sub(w.Start) < minWait {
			continue
		}
		before := rest
		before.End = w.Start
		out = append(out, before, Phase{Kind: KindWait, Start: w.Start, End: end, Note: w.Why})
		rest.Start = end
	}
	if len(out) > 0 && !rest.Start.Before(rest.End) {
		return out // the wait lasts to the end of the step
	}
	return append(out, rest)
}

// cutGap removes the gap from every phase.
func cutGap(phases []Phase, g Gap) []Phase {
	end := orForever(g.End)
	var out []Phase
	for _, p := range phases {
		if !g.Start.Before(p.End) || !p.Start.Before(end) {
			out = append(out, p)
			continue
		}
		if p.Start.Before(g.Start) {
			left := p
			left.End = g.Start
			out = append(out, left)
		}
		if end.Before(p.End) {
			right := p
			right.Start = end
			out = append(out, right)
		}
	}
	return out
}
