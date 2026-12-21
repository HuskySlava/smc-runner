package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/jira"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
)

type stubClaude struct {
	rate *claude.RateLimitInfo // reported by every step; nil = none
}

func (c stubClaude) Run(_ context.Context, st claude.Step) (*claude.Result, error) {
	r := &claude.Result{SessionID: "s", Subtype: "success", Text: "## Goal\nThe plan", RateLimit: c.rate}
	switch {
	case strings.Contains(st.JSONSchema, "verdict"):
		r.Structured = []byte(`{"verdict":"approve","summary":"ok","comments":[]}`)
	case st.JSONSchema != "":
		r.Structured = []byte(`{"summary":"Did it"}`)
	case st.PermissionMode == "acceptEdits":
		os.WriteFile(filepath.Join(st.Dir, "change.txt"), []byte(time.Now().String()), 0o644)
	}
	return r, nil
}

type stubHost struct{}

func (stubHost) Check() error { return nil }
func (stubHost) CreateDraftPR(string, string, string, string, string) (int, string, bool, error) {
	return 1, "https://github.com/x/y/pull/1", true, nil
}
func (stubHost) Comment(string, int, string) error { return nil }
func (stubHost) MarkReady(string, int) error       { return nil }
func (stubHost) HumanComments(string, int, time.Time) ([]codehost.Comment, error) {
	return nil, nil
}
func (stubHost) Mergeable(string, int) (bool, string, error)   { return true, "", nil }
func (stubHost) SquashMerge(string, int, string, string) error { return nil }

const evilTitle = `</script><img src=x onerror=alert(1)>`

func setup(t *testing.T) (*Server, http.Handler, *scheduler.Hub) {
	t.Helper()
	return setupWith(t, stubClaude{})
}

func setupWith(t *testing.T, cl pipeline.Claude) (*Server, http.Handler, *scheduler.Hub) {
	t.Helper()
	return setupSleep(t, cl, func(context.Context, time.Duration) error { return nil })
}

func setupSleep(t *testing.T, cl pipeline.Claude, sleep func(context.Context, time.Duration) error) (*Server, http.Handler, *scheduler.Hub) {
	t.Helper()
	return setupProject(t, cl, sleep, true)
}

// setupProject leaves the project waiting for Start unless started is set.
func setupProject(t *testing.T, cl pipeline.Claude, sleep func(context.Context, time.Duration) error, started bool) (*Server, http.Handler, *scheduler.Hub) {
	t.Helper()
	root := t.TempDir()
	proj := filepath.Join(root, "shop")
	repo := filepath.Join(proj, "app")
	origin := filepath.Join(root, "o.git")
	t.Setenv("GIT_AUTHOR_NAME", "T")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "T")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	for _, c := range [][]string{{root, "init", "-q", "--bare", "-b", "main", origin}} {
		if _, err := git.Run(c[0], c[1:]...); err != nil {
			t.Fatal(err)
		}
	}
	os.MkdirAll(proj, 0o755)
	git.Run(proj, "clone", "-q", origin, repo)
	os.WriteFile(filepath.Join(repo, "f"), []byte("x"), 0o644)
	git.Run(repo, "add", ".")
	git.Run(repo, "commit", "-qm", "init")
	git.Run(repo, "push", "-q", "origin", "main")
	smc := config.SMCDir(proj)
	os.MkdirAll(filepath.Join(smc, "tasks"), 0o755)
	os.WriteFile(filepath.Join(smc, "project.yaml"), []byte("repos:\n  app: {host: github}\n"), 0o644)
	os.WriteFile(filepath.Join(smc, "tasks", "A.md"), []byte("---\nid: A\ntitle: First <b>\nrepo: app\n---\nDo A\n"), 0o644)
	os.WriteFile(filepath.Join(smc, "tasks", "B.md"), []byte("---\nid: B\ntitle: '"+evilTitle+"'\nrepo: app\ndepends_on: [A]\n---\nDo B\n"), 0o644)

	if started {
		st, err := state.Open(filepath.Join(smc, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Resume(time.Now()); err != nil {
			t.Fatal(err)
		}
		st.Close()
	}

	usage := &pipeline.Usage{PauseAt: 0.6}
	hub := &scheduler.Hub{GlobalPath: filepath.Join(root, "config.yaml"), Shared: scheduler.Shared{
		Claude: cl, Hosts: codehost.Hosts{codehost.GitHub: stubHost{}}, Jira: &stubJira{}, Usage: usage,
		Sleep: sleep,
	}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); hub.Wait() })
	hub.Start(ctx, []string{proj})
	s := &Server{Hub: hub, Usage: usage}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return s, h, hub
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	r := httptest.NewRequest("GET", "http://127.0.0.1:7777"+path, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// ganttOn decodes the gantt's data on a project page: its tasks by id.
func ganttOn(t *testing.T, body string) map[string]ganttTask {
	t.Helper()
	_, rest, ok := strings.Cut(body, `id="gantt-data" data-live>`)
	raw, _, _ := strings.Cut(rest, "</script>")
	var d ganttData
	if err := json.Unmarshal([]byte(raw), &d); !ok || err != nil {
		t.Fatalf("gantt data: %v\n%s", err, body)
	}
	tasks := map[string]ganttTask{}
	for _, g := range d.Tasks {
		tasks[g.ID] = g
	}
	return tasks
}

func post(h http.Handler, host, path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://"+host+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func waitState(t *testing.T, hub *scheduler.Hub, id, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s, _ := hub.Project("shop").Store.Get(id)
		if s.State == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	s, _ := hub.Project("shop").Store.Get(id)
	t.Fatalf("%s: state %s (%s), want %s", id, s.State, s.Reason, want)
}

func TestPagesAndApproval(t *testing.T) {
	s, h, hub := setup(t)
	waitState(t, hub, "A", state.PlanApproval)

	code, body := get(t, h, "/")
	if code != 200 || !strings.Contains(body, "Needs you") || !strings.Contains(body, "plan needs you") {
		t.Fatalf("home %d:\n%s", code, body)
	}
	if !strings.Contains(body, "First &lt;b&gt;") {
		t.Fatalf("titles must be escaped")
	}
	code, body = get(t, h, "/p/shop")
	if code != 200 || strings.Contains(body, evilTitle) || strings.Contains(body, "<img") {
		t.Fatalf("project %d:\n%s", code, body)
	}
	g := ganttOn(t, body)
	if a := g["A"]; a.Icon != "you" || a.Live == nil || a.Live.Text != "plan needs you" || a.URL != "/p/shop/t/A" || a.Blocks != 1 {
		t.Fatalf("A: %+v", a)
	}
	if b := g["B"]; b.Title != evilTitle || b.Next == nil || b.Next.Text != "after A" || !slices.Equal(b.Deps, []string{"A"}) {
		t.Fatalf("B: %+v", b)
	}
	for _, want := range []string{`<main class="wide">`, "Activity", `id="gantt-empty" hidden>`, `<section id="gantt">`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	code, body = get(t, h, "/p/shop/t/A")
	if strings.Contains(body, `class="wide"`) || strings.Contains(body, "gantt.js") {
		t.Fatalf("only the project page is wide and has the gantt:\n%s", body)
	}
	if code != 200 || !strings.Contains(body, "Approve the plan?") || !strings.Contains(body, "The plan") {
		t.Fatalf("task %d:\n%s", code, body)
	}
	if code, _ := get(t, h, "/p/shop/report"); code != 200 {
		t.Fatalf("report %d", code)
	}
	if code, _ := get(t, h, "/p/nope"); code != 404 {
		t.Fatalf("unknown project %d", code)
	}

	// No token, or not localhost: refused.
	if w := post(h, "127.0.0.1:7777", "/p/shop/t/A/approve", url.Values{}); w.Code != 403 {
		t.Fatalf("post without token: %d", w.Code)
	}
	if w := post(h, "evil.example:7777", "/p/shop/t/A/approve", url.Values{"token": {s.token}}); w.Code != 403 {
		t.Fatalf("post from other host: %d", w.Code)
	}

	// Approve with an edited plan: saved, and the task moves on.
	w := post(h, "127.0.0.1:7777", "/p/shop/t/A/approve", url.Values{"token": {s.token}, "plan": {"## Goal\nMy edit"}})
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "flash=approved") {
		t.Fatalf("approve: %d %s", w.Code, w.Header().Get("Location"))
	}
	b, _ := os.ReadFile(pipeline.PlanPath(hub.Project("shop").Dir(), "A"))
	if string(b) != "## Goal\nMy edit" {
		t.Fatalf("plan edit not saved: %q", b)
	}
	waitState(t, hub, "A", state.CodeApproval)
	waitState(t, hub, "B", state.PlanApproval) // planned ahead

	_, body = get(t, h, "/p/shop")
	if a := ganttOn(t, body)["A"]; a.PR == nil || *a.PR != (ganttPR{1, "https://github.com/x/y/pull/1"}) || len(a.Bars) == 0 {
		t.Fatalf("A with a PR: %+v", a)
	}
	if err := hub.Project("shop").Decide("B", true, "", ""); err != nil {
		t.Fatal(err)
	}
	waitState(t, hub, "B", state.PlanApproved)
	_, body = get(t, h, "/p/shop")
	if b := ganttOn(t, body)["B"]; b.Next == nil || b.Next.Text != "codes after A" {
		t.Fatalf("B with its plan approved: %+v", b)
	}

	// The PR gate doesn't name a host: the repo may be on any.
	_, body = get(t, h, "/p/shop/t/A")
	if !strings.Contains(body, "Review it here") || strings.Contains(body, "Review it on GitHub") {
		t.Fatalf("PR gate wording:\n%s", body)
	}

	// Logs list and log view (the stub doesn't write logs; the real runner does).
	logDir := pipeline.LogDir(hub.Project("shop").Dir(), "A")
	os.WriteFile(filepath.Join(logDir, "99-code.jsonl"), []byte(
		`{"type":"system","subtype":"init","model":"opus","tools":["Read"]}`+"\n"+
			`{"type":"assistant","message":{"content":[{"type":"text","text":"Looking"},{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`+"\n"+
			`{"type":"user","message":{"content":[{"type":"tool_result","is_error":true,"content":"denied"}]}}`+"\n"+
			`{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.5,"result":"All done"}`+"\n"), 0o644)
	_, body = get(t, h, "/p/shop/t/A")
	if !strings.Contains(body, "99-code.jsonl") {
		t.Fatalf("logs not listed:\n%s", body)
	}
	code, body = get(t, h, "/p/shop/t/A/log/99-code.jsonl")
	for _, want := range []string{"start · opus", "go test ./...", "e-error", "done · success · 3 turns", "All done"} {
		if code != 200 || !strings.Contains(body, want) {
			t.Fatalf("log view missing %q (%d):\n%s", want, code, body)
		}
	}
	if code, _ := get(t, h, "/p/shop/t/A/log/..%2Fstate.db"); code != 404 {
		t.Fatalf("path traversal: %d", code)
	}

	// Decline the PR; approve after the fix; done.
	post(h, "127.0.0.1:7777", "/p/shop/t/A/decline", url.Values{"token": {s.token}, "message": {"rename"}})
	waitState(t, hub, "A", state.CodeApproval)
	post(h, "127.0.0.1:7777", "/p/shop/t/A/approve", url.Values{"token": {s.token}})
	waitState(t, hub, "A", state.Done)
}

func TestReportShowsReviews(t *testing.T) {
	_, h, hub := setup(t)
	waitState(t, hub, "A", state.PlanApproval)
	st := hub.Project("shop").Store
	if _, err := st.AskReview(time.Now()); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if r, err := st.Review(1); err != nil {
			t.Fatal(err)
		} else if r.Status == state.ReviewDone {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("review: %+v", r)
		}
	}
	// The stub's own run costs nothing.
	if err := st.AddRun(state.Run{TaskID: state.ReviewID(1), Step: config.StepProjectReview, CostUSD: 1.25, Turns: 7}); err != nil {
		t.Fatal(err)
	}
	_, body := get(t, h, "/p/shop/report")
	wantIn(t, body, "<b>$1.25</b><span>est. cost</span>", "<tr><td>project review</td><td>2</td><td>0s</td><td>7</td><td>$1.25</td></tr>")
}

// The task id in a log or plan address must not lead out of the task's folder.
func TestHumanTaskPage(t *testing.T) {
	s, h, hub := setup(t)
	p := hub.Project("shop")
	src := "---\nid: H\ntitle: Apply\nhuman: true\n---\nApply the <b>migration</b>.\n"
	if err := os.WriteFile(filepath.Join(config.SMCDir(p.Dir()), "tasks", "H.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	p.Wake()
	waitState(t, hub, "H", state.Human)

	_, body := get(t, h, "/p/shop/t/H")
	wantIn(t, body, "What to do", "Apply the &lt;b&gt;migration&lt;/b&gt;.", "Mark done", "human task")
	_, body = get(t, h, "/p/shop")
	if g := ganttOn(t, body)["H"]; g.Icon != "you" || g.Live == nil || g.Live.Text != "human task needs you" || g.Repo != "human" {
		t.Fatalf("H: %+v", g)
	}
	// Like every POST, it needs the token.
	if w := post(h, "127.0.0.1:7777", "/p/shop/t/H/done", url.Values{}); w.Code != 403 {
		t.Fatalf("post without token: %d", w.Code)
	}
	post(h, "127.0.0.1:7777", "/p/shop/t/H/done", url.Values{"token": {s.token}, "gate": {"human"}})
	waitState(t, hub, "H", state.Done)
	_, body = get(t, h, "/p/shop/t/H")
	if strings.Contains(body, "Mark done") {
		t.Fatalf("a done task must not offer the button")
	}
}

func TestFilesOnlyOfKnownTasks(t *testing.T) {
	_, h, hub := setup(t)
	dir := hub.Project("shop").Dir()
	if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "outside.txt"), []byte("OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/p/shop/t/%2e%2e/log/project.yaml",
		"/p/shop/t/%2e%2e%2f%2e%2e%2f%2e%2e/log/outside.txt",
		"/p/shop/t/%2e%2e%2f%2e%2e%2f%2e%2e/plan/outside.txt",
		"/p/shop/t/nope/log/x.log",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7777"+path, nil))
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "OUTSIDE") {
			t.Errorf("%s: got %d, want 404:\n%s", path, rec.Code, rec.Body)
		}
	}
}

// A form made for another gate or an older plan must not decide anything.
func TestDecisionFromOldPage(t *testing.T) {
	s, h, hub := setup(t)
	waitState(t, hub, "A", state.PlanApproval)
	p := hub.Project("shop")
	_, body := get(t, h, "/p/shop/t/A")
	wantIn(t, body, `name="gate" value="plan"`, `name="version" value="1"`)

	plan := pipeline.PlanPath(p.Dir(), "A")
	before, _ := os.ReadFile(plan)
	for _, form := range []url.Values{
		{"gate": {"plan"}, "version": {"0"}, "plan": {"an older plan"}},
		{"gate": {"code"}},
	} {
		form.Set("token", s.token)
		w := post(h, "127.0.0.1:7777", "/p/shop/t/A/approve", form)
		if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "error=") {
			t.Fatalf("%v: %d %s", form, w.Code, w.Header().Get("Location"))
		}
	}
	after, _ := os.ReadFile(plan)
	if ok, _ := p.Store.HasDecision("A", state.PlanApproval); ok || string(after) != string(before) {
		t.Fatalf("an old page decided or changed the plan: %q", after)
	}

	w := post(h, "127.0.0.1:7777", "/p/shop/t/A/approve", url.Values{"token": {s.token}, "gate": {"plan"}, "version": {"1"}})
	if !strings.Contains(w.Header().Get("Location"), "flash=approved") {
		t.Fatalf("approve: %s", w.Header().Get("Location"))
	}
	waitState(t, hub, "A", state.CodeApproval)
	_, body = get(t, h, "/p/shop/t/A")
	wantIn(t, body, `name="gate" value="code"`)
}

func TestLogThinking(t *testing.T) {
	_, h, hub := setup(t)
	logDir := pipeline.LogDir(hub.Project("shop").Dir(), "A")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	log := thinkingLine("") + thinkingLine("Maybe <b>bold</b> "+strings.Repeat("hmm ", 1200)+"the-very-end")
	if err := os.WriteFile(filepath.Join(logDir, "98-code.jsonl"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body := get(t, h, "/p/shop/t/A/log/98-code.jsonl")
	for _, want := range []string{`<div class="e-title">thinking</div>`, "&lt;b&gt;bold&lt;/b&gt;", "the-very-end"} {
		if code != 200 || !strings.Contains(body, want) {
			t.Fatalf("missing %q (%d):\n%s", want, code, body)
		}
	}
	if n := strings.Count(body, `class="e-thinking"`); n != 1 {
		t.Fatalf("%d thinking entries, want 1:\n%s", n, body)
	}
	if strings.Contains(body, "<b>bold") || strings.Contains(body, "sig-secret") {
		t.Fatalf("not escaped, or shows a signature:\n%s", body)
	}
}

func TestProjectPage(t *testing.T) {
	s, h, hub := setup(t)

	code, js := get(t, h, "/static/gantt.js")
	if code != 200 || strings.Contains(js, "innerHTML") {
		t.Fatalf("gantt.js %d; it must not write HTML", code)
	}
	if _, body := get(t, h, "/"); strings.Contains(body, `class="wide"`) {
		t.Fatalf("home must not be wide:\n%s", body)
	}

	// Links and notes get onto the page.
	v := view("J", state.CodeApproval)
	v.Note = evilTitle
	v.Jira = &scheduler.JiraView{Key: "CT-1", URL: "https://jira.example/browse/CT-1", Status: "In Progress"}
	v.State.PRNumber, v.State.PRURL = 7, "https://github.com/x/y/pull/7"
	var b strings.Builder
	err := s.tmpl.ExecuteTemplate(&b, "project.html", page{Data: projectData{
		Gantt: buildGantt("shop", []scheduler.TaskView{v}, scheduler.Timeline{}, false, false, time.Now())}})
	if err != nil || strings.Contains(b.String(), "<img") {
		t.Fatalf("%v\n%s", err, b.String())
	}
	g := ganttOn(t, b.String())["J"]
	if g.Note != evilTitle || *g.Jira != (ganttJira{"CT-1", "https://jira.example/browse/CT-1", "In Progress"}) ||
		*g.PR != (ganttPR{7, "https://github.com/x/y/pull/7"}) {
		t.Fatalf("J: %+v", g)
	}

	// A broken task file is reported.
	os.WriteFile(filepath.Join(config.SMCDir(hub.Project("shop").Dir()), "tasks", "bad.md"), []byte("nope"), 0o644)
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, body := get(t, h, "/p/shop")
		if strings.Contains(body, "Task files: ") && strings.Contains(body, "bad.md") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no load error:\n%s", body)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// section returns a live section of a page.
func section(t *testing.T, body, id string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, `<section id="`+id+`" data-live`)
	if !ok {
		t.Fatalf("no section %s:\n%s", id, body)
	}
	text, _, _ := strings.Cut(rest, "</section>")
	return text
}

func wantIn(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q:\n%s", want, text)
		}
	}
}

func TestSummaryWithoutReading(t *testing.T) {
	_, h, hub := setup(t)
	waitState(t, hub, "A", state.PlanApproval)
	_, body := get(t, h, "/p/shop")
	strip := section(t, body, "summary")
	wantIn(t, strip, "No usage reading yet", "0 of 2 merged", `href="/p/shop/t/A">1 needs you</a>`, "1 not started")
	for _, bad := range []string{"0%", "cancelled", "seen", `class="bar"`} {
		if strings.Contains(strip, bad) {
			t.Fatalf("unexpected %q:\n%s", bad, strip)
		}
	}
	if b := section(t, body, "banners"); strings.Contains(b, "<p") {
		t.Fatalf("nothing is paused:\n%s", b)
	}
}

func TestSummaryWithReading(t *testing.T) {
	now := time.Now()
	_, h, hub := setupWith(t, stubClaude{rate: &claude.RateLimitInfo{Status: "allowed", Windows: map[string]claude.Window{
		"five_hour": {Utilization: 0.48, ResetsAt: now.Add(time.Hour).Unix()},
		"seven_day": {Utilization: 0.21, ResetsAt: now.Add(72 * time.Hour).Unix()},
	}}})
	waitState(t, hub, "A", state.PlanApproval)
	for path, id := range map[string]string{"/": "usage", "/p/shop": "summary"} {
		_, body := get(t, h, path)
		text := section(t, body, id)
		wantIn(t, text, "5-hour limit", "Weekly", "48%", "21%", `class="mark" style="left: 60%"`, "just now",
			"resets "+clock(now.Add(time.Hour), now), "resets "+clock(now.Add(72*time.Hour), now))
		if strings.Contains(text, "hot") {
			t.Fatalf("%s: below the pause level:\n%s", path, text)
		}
	}
}

func TestPausedBanner(t *testing.T) {
	reset := time.Now().Add(time.Hour)
	wake := make(chan struct{})
	_, h, hub := setupSleep(t, stubClaude{rate: &claude.RateLimitInfo{Status: "allowed", Windows: map[string]claude.Window{
		"five_hour": {Utilization: 0.7, ResetsAt: reset.Unix()},
	}}}, func(ctx context.Context, _ time.Duration) error {
		select {
		case <-wake:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if w := hub.Project("shop").Engine.Waiting("A"); w != nil && !w.Until.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("A never paused")
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, body := get(t, h, "/p/shop")
	wantIn(t, section(t, body, "banners"), `<p class="banner idle">Paused by the Claude limit, continues at `+clock(reset, time.Now())+"</p>")
	wantIn(t, section(t, body, "summary"), "0 running", "0 need you", "1 waiting", "1 not started", `class="hot"`)

	close(wake)
	waitState(t, hub, "A", state.PlanApproval)
	_, body = get(t, h, "/p/shop")
	if b := section(t, body, "banners"); strings.Contains(b, "Paused") {
		t.Fatalf("the pause is over:\n%s", b)
	}
}

// stubJira knows CT-1, which can't move, and CT-3, which moves once and then
// can't be reached. For any other key Jira is down.
type stubJira struct{ moved atomic.Bool }

func (j *stubJira) Issue(_ context.Context, key string) (*jira.Issue, error) {
	st := jira.Status{Name: "In Progress", Category: "indeterminate"}
	switch {
	case key == "CT-3" && !j.moved.Load():
		st = jira.Status{Name: "To Do", Category: "new"}
	case key != "CT-1":
		return nil, fmt.Errorf("%w: %s: HTTP 503", jira.ErrUnavailable, key)
	}
	return &jira.Issue{Key: key, Summary: "T", Status: st, URL: "https://jira.example/browse/" + key}, nil
}

func (j *stubJira) Transitions(context.Context, string) ([]jira.Transition, error) { return nil, nil }

func (j *stubJira) Move(_ context.Context, key, status string) error {
	if key == "CT-3" {
		j.moved.Store(true)
		return nil
	}
	return fmt.Errorf("jira %s can't move to %q; it can move to: Blocked, Done", key, status)
}

func TestJiraMovesOnTaskPage(t *testing.T) {
	_, h, hub := setup(t)
	p := hub.Project("shop")
	want := map[string][]string{
		"J": {"warning: jira CT-1 can&#39;t move to &#34;In Review&#34;; it can move to: Blocked, Done"},
		"K": {"CT-3: To Do → In Progress", "Jira move is waiting, trying again by itself: "},
	}
	for id, key := range map[string]string{"J": "CT-1", "K": "CT-3"} {
		os.WriteFile(filepath.Join(config.SMCDir(p.Dir()), "tasks", id+".md"), []byte("---\nid: "+id+"\ntitle: T\nrepo: app\njira: "+key+"\n---\n"), 0o644)
	}
	for id := range want {
		waitState(t, hub, id, state.PlanApproval)
		if err := p.Decide(id, true, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for id, texts := range want {
		waitState(t, hub, id, state.CodeApproval)
		for _, text := range texts {
			deadline := time.Now().Add(10 * time.Second)
			for {
				_, body := get(t, h, "/p/shop/t/"+id)
				if strings.Contains(body, text) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("missing %q:\n%s", text, body)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
}

func TestJiraOnTaskPage(t *testing.T) {
	_, h, hub := setup(t)
	tasks := filepath.Join(config.SMCDir(hub.Project("shop").Dir()), "tasks")
	os.WriteFile(filepath.Join(tasks, "J.md"), []byte("---\nid: J\ntitle: T\nrepo: app\njira: CT-1\n---\n"), 0o644)
	os.WriteFile(filepath.Join(tasks, "K.md"), []byte("---\nid: K\ntitle: T\nrepo: app\njira: CT-2\n---\n"), 0o644)
	waitState(t, hub, "J", state.PlanApproval)
	deadline := time.Now().Add(10 * time.Second)
	for { // K is planning a moment before the first read fails
		if c, _ := hub.Project("shop").Store.JiraCheck("K"); c.Err != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("K's issue was never read")
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitState(t, hub, "K", state.Planning)

	_, body := get(t, h, "/p/shop/t/J")
	for _, want := range []string{`<a href="https://jira.example/browse/CT-1" target="_blank" rel="noopener">CT-1 ↗</a>`, "In Progress"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	_, body = get(t, h, "/p/shop/t/K")
	for _, want := range []string{"waits for Jira", "waiting for Jira, trying again by itself", "CT-2"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Writing v") {
		t.Fatalf("nothing is being written:\n%s", body)
	}
}

func TestEvents(t *testing.T) {
	s, h, hub := setup(t)
	waitState(t, hub, "A", state.PlanApproval)
	for _, path := range []string{"/", "/p/shop", "/p/shop/report", "/p/shop/t/A"} {
		if _, body := get(t, h, path); !strings.Contains(body, `id="conn"`) {
			t.Fatalf("%s has no connection marker:\n%s", path, body)
		}
	}

	srv := httptest.NewServer(h)
	defer srv.Close()
	client := &http.Client{Timeout: 20 * time.Second} // reading the stream too
	resp, err := client.Get(srv.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != 200 || ct != "text/event-stream" {
		t.Fatalf("events: %d %s", resp.StatusCode, ct)
	}

	// Fetch the page only when told to, as the browser does.
	post(h, "127.0.0.1:7777", "/p/shop/t/A/approve", url.Values{"token": {s.token}})
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var change struct{ Projects []string }
		if err := json.Unmarshal([]byte(data), &change); err != nil || change.Projects == nil {
			t.Fatalf("%q: %v", data, err)
		}
		if !slices.Contains(change.Projects, "shop") {
			continue
		}
		if _, body := get(t, h, "/p/shop/t/A"); strings.Contains(body, "Approve the PR?") {
			return
		}
	}
	t.Fatalf("the stream ended before the page showed the PR gate: %v", sc.Err())
}

func TestEventsRefusesOtherHosts(t *testing.T) {
	h, err := (&Server{Hub: &scheduler.Hub{}}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // a stream would not end
	defer cancel()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://evil.example/events", nil).WithContext(ctx))
	if w.Code != http.StatusForbidden {
		t.Fatalf("got %d", w.Code)
	}
}

func TestAddProject(t *testing.T) {
	s, h, hub := setup(t)
	w := post(h, "localhost:7777", "/projects", url.Values{"token": {s.token}, "dir": {"/nope/missing"}})
	if !strings.Contains(w.Header().Get("Location"), "error=") {
		t.Fatalf("want error, got %s", w.Header().Get("Location"))
	}
	other := filepath.Join(t.TempDir(), "shop")
	os.MkdirAll(config.SMCDir(other), 0o755)
	os.WriteFile(filepath.Join(config.SMCDir(other), "project.yaml"), []byte("repos: {}\n"), 0o644)
	sub, stop := hub.Signals.Subscribe()
	defer stop()
	w = post(h, "localhost:7777", "/projects", url.Values{"token": {s.token}, "dir": {other}})
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, "/p/shop-2") {
		t.Fatalf("want redirect to the new project, got %s", loc)
	}
	for timeout, told := time.After(10*time.Second), false; !told; {
		select {
		case <-sub.C:
			told = slices.Contains(sub.Take(), "shop-2")
		case <-timeout:
			t.Fatal("no signal for the new project")
		}
	}
	_, body := get(t, h, "/p/shop-2")
	if !strings.Contains(body, `id="gantt-empty">No tasks.`) || !strings.Contains(body, `<section id="gantt" hidden>`) || len(ganttOn(t, body)) != 0 {
		t.Fatalf("a project without tasks shows the hint:\n%s", body)
	}
	g, _ := config.LoadGlobal(hub.GlobalPath)
	if len(g.Projects) != 1 || g.Projects[0] != other {
		t.Fatalf("not saved to global config: %+v", g.Projects)
	}
}
