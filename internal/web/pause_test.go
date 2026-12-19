package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
)

func TestPauseAndStart(t *testing.T) {
	s, h, hub := setupProject(t, stubClaude{}, func(context.Context, time.Duration) error { return nil }, false)
	press := func(action string) {
		t.Helper()
		if w := post(h, "127.0.0.1:7777", "/p/shop/"+action, url.Values{}); w.Code != http.StatusForbidden {
			t.Fatalf("%s without a token: %d", action, w.Code)
		}
		for range 2 { // twice does no harm
			w := post(h, "127.0.0.1:7777", "/p/shop/"+action, url.Values{"token": {s.token}})
			if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || loc != "/p/shop" {
				t.Fatalf("%s: %d %s", action, w.Code, loc)
			}
		}
	}
	const pauseForm, resumeForm = `action="/p/shop/pause"`, `action="/p/shop/resume"`

	// New: shown, but nothing runs.
	_, body := get(t, h, "/p/shop")
	wantIn(t, section(t, body, "banners"), "Not started yet. Check the plan, then press Start", resumeForm, ">Start</button>", s.token)
	if g := ganttOn(t, body); strings.Contains(body, pauseForm) || g["A"].Icon != "new" || g["B"].Icon != "new" {
		t.Fatalf("not started:\n%s", body)
	}
	_, body = get(t, h, "/")
	wantIn(t, section(t, body, "projects"), `<span class="badge idle">not started</span>`)
	if inbox := section(t, body, "inbox"); !strings.Contains(inbox, "Nothing.") || strings.Contains(inbox, "is running") {
		t.Fatalf("inbox:\n%s", inbox)
	}

	press("resume")
	waitState(t, hub, "A", state.PlanApproval)
	_, body = get(t, h, "/p/shop")
	wantIn(t, body, pauseForm)
	if strings.Contains(body, resumeForm) {
		t.Fatalf("a banner while running:\n%s", body)
	}

	press("pause")
	pause, err := hub.Project("shop").Store.Paused()
	if err != nil || pause == nil {
		t.Fatalf("pause %+v %v", pause, err)
	}
	post(h, "127.0.0.1:7777", "/p/shop/t/A/approve", url.Values{"token": {s.token}})
	_, body = get(t, h, "/p/shop")
	wantIn(t, section(t, body, "banners"), "Paused by you since "+clock(pause.Since, time.Now()), ">Resume</button>")
	if a := ganttOn(t, body)["A"]; a.Icon != "wait" || a.Live == nil || a.Live.Text != "paused by you" {
		t.Fatalf("A: %+v", a)
	}
	_, body = get(t, h, "/")
	wantIn(t, section(t, body, "projects"), `<span class="badge idle">paused</span>`)
	_, body = get(t, h, "/p/shop/t/A")
	wantIn(t, body, "decided · paused by you")

	press("resume")
	waitState(t, hub, "A", state.CodeApproval)
	if w := post(h, "127.0.0.1:7777", "/p/nope/pause", url.Values{"token": {s.token}}); w.Code != 404 {
		t.Fatalf("unknown project: %d", w.Code)
	}
}

func TestPauseBanner(t *testing.T) {
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.Local)
	me := &state.Pause{Since: now.Add(-20 * time.Minute)}
	for _, tt := range []struct {
		pause        *state.Pause
		running      int
		text, button string
	}{
		{nil, 2, "", ""},
		{me, 0, "Paused by you since 21:40", "Resume"},
		{me, 1, "Paused by you since 21:40 · 1 step still finishing", "Resume"},
		{me, 2, "Paused by you since 21:40 · 2 steps still finishing", "Resume"},
		{&state.Pause{New: true}, 0, "Not started yet. Check the plan, then press Start", "Start"},
	} {
		var got banner
		if b := pauseBanner(scheduler.Snapshot{Name: "shop", Pause: tt.pause, Running: tt.running}, now); b != nil {
			got = *b
		}
		if got.Text != tt.text || got.Button != tt.button || (got.Action == "/p/shop/resume") != (tt.text != "") {
			t.Errorf("got %+v, want %q %q", got, tt.text, tt.button)
		}
	}
}

func TestPausedLabel(t *testing.T) {
	label := funcs["label"].(func(scheduler.TaskView) string)
	for _, tt := range []struct {
		state    string
		decision bool
		want     string
	}{
		{state.Coding, false, "coding · paused by you"},
		{state.PlanApproval, true, "plan needs you · decided · paused by you"},
		{state.CodeApproval, false, "PR auto-approving · paused by you"},
		{state.PlanApproved, false, "plan approved · paused by you"},
	} {
		v := view("A", tt.state)
		v.Paused, v.Decision = true, tt.decision
		if got := label(v); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.state, got, tt.want)
		}
	}
}
