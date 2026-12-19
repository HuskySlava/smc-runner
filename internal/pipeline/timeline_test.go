package pipeline

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/state"
)

var t0 = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// at is a time in minutes after t0; "-" is the zero time.
func at(t *testing.T, s string) time.Time {
	t.Helper()
	if s == "-" {
		return time.Time{}
	}
	m, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatal(err)
	}
	return t0.Add(time.Duration(m * float64(time.Minute)))
}

// lines splits each line of s into at most n words.
func lines(s string, n int) [][]string {
	var out [][]string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			w := strings.SplitN(l, " ", n)
			for len(w) < n {
				w = append(w, "")
			}
			out = append(out, w)
		}
	}
	return out
}

func span(start, end time.Time) string {
	min := func(x time.Time) string {
		return strconv.FormatFloat(math.Round(x.Sub(t0).Minutes()*1000)/1000, 'f', -1, 64)
	}
	if end.IsZero() {
		return min(start) + " -"
	}
	return min(start) + " " + min(end)
}

func gaps(t *testing.T, s string) []Gap {
	var out []Gap
	for _, w := range lines(s, 2) {
		out = append(out, Gap{Start: at(t, w[0]), End: at(t, w[1])})
	}
	return out
}

func TestPhases(t *testing.T) {
	for _, tt := range []struct {
		name     string
		events   string // minute kind detail
		waits    string // start end why
		blockers string // merged-at id
		off      string // start end
		want     string // kind start end note
	}{
		{
			name: "straight run",
			events: `0 state planning
				10 state plan_review
				15 state plan_approval
				30 state plan_approved
				30.01 state coding
				50 state checks
				55 state code_review
				60 state code_approval
				90 state merging
				92 state done`,
			want: `plan 0 10
				review 10 15 plan
				you 15 30 plan
				code 30.01 50
				tests 50 55
				review 55 60 code
				you 60 90 PR
				merge 90 92`,
		},
		{
			name: "auto approvals leave no gate, short steps stay",
			events: `0 state planning
				10 state plan_review
				15 state plan_approval
				15.01 state plan_approved
				15.02 state coding
				20 state checks
				20.01 state code_review`,
			want: `plan 0 10
				review 10 15 plan
				code 15.02 20
				tests 20 20.01
				review 20.01 - code`,
		},
		{name: "not started"},
		{name: "cancelled before it started", events: `5 state cancelled`},
		{
			name: "cancel",
			events: `0 state planning
				5 state cancelled`,
			want: `plan 0 5`,
		},
		{
			name: "re-plan",
			events: `0 state planning
				5 state plan_review
				8 state plan_approval
				20 stale task file changed
				30 state plan_review`,
			want: `plan 0 5
				review 5 8 plan
				you 8 20 plan
				plan 20 30
				review 30 - plan`,
		},
		{
			name: "fix rounds",
			events: `0 state coding
				5 state checks
				6 state coding
				10 state checks
				11 state code_review
				15 state coding
				20 state checks
				21 state code_review
				25 state code_approval
				40 state coding
				45 state checks
				46 state coding`,
			want: `code 0 5
				tests 5 6 failed
				code 6 10 fix round 1 of 3
				tests 10 11
				review 11 15 code
				code 15 20 fix round 2 of 3
				tests 20 21
				review 21 25 code
				you 25 40 PR
				code 40 45
				tests 45 46 failed
				code 46 - fix round 1 of 3`,
		},
		{
			name: "checks fail while merging",
			events: `0 state merging
				5 state coding`,
			want: `merge 0 5
				code 5 - fix round 1 of 3`,
		},
		{
			name: "stuck then retry",
			events: `0 state coding
				5 state checks
				6 state coding
				8 state needs_me: code: exit status 1
				20 retry
				30 state checks
				31 state coding`,
			want: `code 0 5
				tests 5 6 failed
				code 6 8 fix round 1 of 3
				bad 8 20 code: exit status 1
				code 20 30
				tests 30 31 failed
				code 31 - fix round 1 of 3`,
		},
		{
			name: "retry after the checks limit",
			events: `0 state checks
				5 state needs_me: checks failed (go test ./...), 3 fix rounds in a row
				9 retry look again`,
			want: `tests 0 5 failed
				bad 5 9 checks failed (go test ./...), 3 fix rounds in a row
				code 9 -`,
		},
		{
			name: "retry after the code review limit",
			events: `0 state code_review
				5 state needs_me: code review declined, 3 fix rounds in a row
				9 retry`,
			want: `review 0 5 code
				bad 5 9 code review declined, 3 fix rounds in a row
				code 9 -`,
		},
		{
			name: "retry after the plan review limit",
			events: `0 state plan_review
				5 state needs_me: plan review declined 3 times in a row
				9 retry`,
			want: `review 0 5 plan
				bad 5 9 plan review declined 3 times in a row
				plan 9 -`,
		},
		{
			name: "stuck before planning",
			events: `0 state needs_me: fetch: no network
				5 retry
				6 state planning`,
			want: `bad 0 5 fetch: no network
				plan 6 -`,
		},
		{
			name:     "waiting for a blocker",
			events:   `0 state plan_approved`,
			blockers: `- CT-103`,
			want:     `wait 0 - for CT-103 to merge`,
		},
		{
			name: "two blockers merge one after the other",
			events: `0 state plan_approved
				30.5 state coding`,
			blockers: `10 A
				30 B`,
			want: `wait 0 10 for A, B to merge
				wait 10 30 for B to merge
				code 30.5 -`,
		},
		{
			name: "blocker merged before",
			events: `10 state plan_approved
				11 state coding`,
			blockers: `5 A`,
			want:     `code 11 -`,
		},
		{
			name: "usage pause in the middle of a step",
			events: `0 state coding
				90 state checks`,
			waits: `10 70 Claude usage limit`,
			want: `code 0 10
				wait 10 70 Claude usage limit
				code 70 90
				tests 90 -`,
		},
		{
			name: "pause keeps the step's note",
			events: `0 state checks
				1 state coding`,
			waits: `5 8 for a free slot`,
			want: `tests 0 1 failed
				code 1 5 fix round 1 of 3
				wait 5 8 for a free slot
				code 8 - fix round 1 of 3`,
		},
		{
			name:   "wait right at the start leaves no sliver",
			events: `0 state planning`,
			waits:  `0.01 5 for a free slot`,
			want: `wait 0.01 5 for a free slot
				plan 5 -`,
		},
		{
			name:   "short waits ignored",
			events: `0 state planning`,
			waits: `1 1.02 for a free slot
				999.99 - for a free slot`,
			want: `plan 0 -`,
		},
		{
			name:   "still waiting",
			events: `0 state planning`,
			waits:  `5 - Claude usage limit`,
			want: `plan 0 5
				wait 5 - Claude usage limit`,
		},
		{
			name:   "crash while waiting",
			events: `0 state planning`,
			waits: `5 - Claude usage limit
				40 50 for a free slot`,
			off: `10 30`,
			want: `plan 0 5
				wait 5 10 Claude usage limit
				plan 30 40
				wait 40 50 for a free slot
				plan 50 -`,
		},
		{
			name: "crash while waiting, no gap recorded",
			events: `0 state planning
				30 state plan_review`,
			waits: `5 - Claude usage limit
				10 12 for a free slot
				20 - for a free slot`,
			want: `plan 0 5
				wait 5 10 Claude usage limit
				wait 10 12 for a free slot
				plan 12 20
				wait 20 30 for a free slot
				review 30 - plan`,
		},
		{
			name: "paused before the checks",
			events: `0 state coding
				5 state checks
				40 state code_review`,
			waits: `5.1 30 paused by you`,
			want: `code 0 5
				tests 5 5.1
				wait 5.1 30 paused by you
				tests 30 40
				review 40 - code`,
		},
		{
			name: "paused at a decided gate",
			events: `0 state plan_approval
				40 state plan_approved
				40 state coding`,
			waits: `10 40 paused by you`,
			want: `you 0 10 plan
				wait 10 40 paused by you
				code 40 -`,
		},
		{
			name:     "paused after the blockers merged",
			events:   `0 state plan_approved`,
			waits:    `20 - paused by you`,
			blockers: `10 A`,
			want: `wait 0 10 for A to merge
				wait 20 - paused by you`,
		},
		{
			name:   "paused across an smc restart",
			events: `0 state checks`,
			waits:  `5 - paused by you`,
			off:    `10 30`,
			want: `tests 0 5
				wait 5 10 paused by you
				wait 30 - paused by you`,
		},
		{
			name: "re-planned while paused",
			events: `0 state plan_approval
				20 stale task file changed`,
			waits: `10 30 paused by you`,
			want: `you 0 10 plan
				wait 10 20 paused by you
				wait 20 30 paused by you
				plan 30 -`,
		},
		{
			name: "smc off in the middle of a step",
			events: `0 state coding
				50 state checks`,
			off: `10 40`,
			want: `code 0 10
				code 40 50
				tests 50 -`,
		},
		{
			name: "smc off across phases",
			events: `0 state plan_approval
				20 state cancelled`,
			off: `10 15
				18 30`,
			want: `you 0 10 plan
				you 15 18 plan`,
		},
		{
			name:   "smc off now",
			events: `0 state coding`,
			off:    `10 -`,
			want:   `code 0 10`,
		},
		{
			name: "as saved by the current version",
			events: `0 state planning
				5 usage limit hit; waiting until 2026-12-16T12:20:00Z
				21 state plan_review
				22 state plan_approval
				25 plan edited by me
				25 decision declined plan: shorter
				25 state planning
				30 state plan_review
				31 state plan_approval
				32 stale plan of SA-0 changed
				35 state plan_review
				36 state plan_approval
				40 decision approved plan
				40 state plan_approved
				40 state coding
				50 state needs_me: code failed (error_max_turns): ran out
				60 retry use the other API
				65 state checks
				66 state code_review
				68 state code_approval
				70 decision approved code
				70 state merging
				71 state done`,
			want: `plan 0 21
				review 21 22 plan
				you 22 25 plan
				plan 25 30
				review 30 31 plan
				you 31 32 plan
				plan 32 35
				review 35 36 plan
				you 36 40 plan
				code 40 50
				bad 50 60 code failed (error_max_turns): ran out
				code 60 65
				tests 65 66
				review 66 68 code
				you 68 70 PR
				merge 70 71`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var ev []state.Event
			for _, w := range lines(tt.events, 3) {
				ev = append(ev, state.Event{At: at(t, w[0]), Kind: w[1], Detail: w[2]})
			}
			var waits []state.Wait
			for _, w := range lines(tt.waits, 3) {
				waits = append(waits, state.Wait{Start: at(t, w[0]), End: at(t, w[1]), Why: w[2]})
			}
			var blockers []Blocker
			for _, w := range lines(tt.blockers, 2) {
				blockers = append(blockers, Blocker{MergedAt: at(t, w[0]), ID: w[1]})
			}
			var got, want []string
			for _, p := range Phases(ev, waits, blockers, gaps(t, tt.off), 3, at(t, "1000")) {
				got = append(got, strings.TrimSpace(p.Kind+" "+span(p.Start, p.End)+" "+p.Note))
			}
			for _, w := range lines(tt.want, 1) {
				want = append(want, w[0])
			}
			if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
				t.Fatalf("got:\n%s\n\nwant:\n%s", g, w)
			}
		})
	}
}

func TestOffGaps(t *testing.T) {
	for _, tt := range []struct {
		name, procs, now, want string
	}{
		{"nothing recorded", "", "100", ""},
		{"one gap", "0 10\n20 100", "100", "10 20"},
		{"overlapping processes", "0 50\n10 20\n40 60\n70 100", "100", "60 70"},
		{"seen a moment ago", "0 99", "100", ""},
		{"off now", "0 10\n20 98", "100", "10 20, 98 -"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var procs []state.Process
			for _, w := range lines(tt.procs, 2) {
				procs = append(procs, state.Process{Start: at(t, w[0]), Seen: at(t, w[1])})
			}
			var got []string
			for _, g := range OffGaps(procs, at(t, tt.now)) {
				got = append(got, span(g.Start, g.End))
			}
			if g := strings.Join(got, ", "); g != tt.want {
				t.Fatalf("got %q, want %q", g, tt.want)
			}
		})
	}
}
