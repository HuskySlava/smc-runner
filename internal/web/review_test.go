package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// heldReview keeps a review step running until the test ended the review in
// the store itself, with findings a real step could not give.
type heldReview struct {
	stubClaude
	started, release chan struct{}
}

func (c *heldReview) Run(ctx context.Context, st claude.Step) (*claude.Result, error) {
	if !strings.HasSuffix(st.LogPath, "-project_review.jsonl") {
		return c.stubClaude.Run(ctx, st)
	}
	c.started <- struct{}{}
	select {
	case <-c.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.stubClaude.Run(ctx, st)
}

type reviewSite struct {
	t    *testing.T
	s    *Server
	h    http.Handler
	p    *scheduler.Project
	held *heldReview
}

// newReviewSite has a project that waits for Start, so only reviews run.
func newReviewSite(t *testing.T) *reviewSite {
	t.Helper()
	held := &heldReview{started: make(chan struct{}, 10), release: make(chan struct{}, 10)}
	s, h, hub := setupProject(t, held, func(context.Context, time.Duration) error { return nil }, false)
	return &reviewSite{t, s, h, hub.Project("shop"), held}
}

// post sends a form with the token and returns where it leads.
func (r *reviewSite) post(path string, form url.Values) string {
	r.t.Helper()
	if w := post(r.h, "127.0.0.1:7777", path, form); w.Code != http.StatusForbidden {
		r.t.Fatalf("%s without a token: %d", path, w.Code)
	}
	with := url.Values{"token": {r.s.token}}
	for k, v := range form {
		with[k] = v
	}
	w := post(r.h, "127.0.0.1:7777", path, with)
	if w.Code != http.StatusSeeOther {
		r.t.Fatalf("%s: %d", path, w.Code)
	}
	loc, err := url.QueryUnescape(w.Header().Get("Location"))
	if err != nil {
		r.t.Fatal(err)
	}
	return loc
}

func (r *reviewSite) get(path string) string {
	r.t.Helper()
	code, body := get(r.t, r.h, path)
	if code != http.StatusOK {
		r.t.Fatalf("%s: %d", path, code)
	}
	return body
}

// ask presses the button and waits until the step runs.
func (r *reviewSite) ask() {
	r.t.Helper()
	if loc := r.post("/p/shop/reviews", nil); loc != "/p/shop" {
		r.t.Fatalf("leads to %s", loc)
	}
	select {
	case <-r.held.started:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the review never started")
	}
}

// end ends the running review n.
func (r *reviewSite) end(n int, status, reason, summary string, fs ...state.Finding) {
	r.t.Helper()
	if err := r.p.Store.FinishReview(n, status, reason, summary, fs, time.Now()); err != nil {
		r.t.Fatal(err)
	}
	r.held.release <- struct{}{}
}

func notIn(t *testing.T, text string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(text, b) {
			t.Fatalf("unexpected %q:\n%s", b, text)
		}
	}
}

func TestReviewButton(t *testing.T) {
	r := newReviewSite(t)
	const form, button = `action="/p/shop/reviews"`, ">Review project</button>"
	const hint = `<span title="Reads the whole project and reports what the per-task reviews missed (fable)">`
	const noSpec = "No .smc/SPEC.md: the review works better with one."

	// The project is paused.
	body := r.get("/p/shop")
	wantIn(t, body, form, button, hint, noSpec, `<a href="/p/shop/reviews">reviews</a>`)
	r.ask()
	body = r.get("/p/shop")
	wantIn(t, body, hint, "<button disabled>Reviewing… &lt;1m</button>")
	notIn(t, body, form, button)
	if loc := r.post("/p/shop/reviews", nil); !strings.Contains(loc, "error=review 1 is already running") {
		t.Fatalf("a second press leads to %s", loc)
	}
	r.end(1, state.ReviewDone, "", "")
	wantIn(t, r.get("/p/shop"), form, button)

	if err := os.WriteFile(config.SpecPath(r.p.Dir()), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	notIn(t, r.get("/p/shop"), noSpec)

	// The gantt is finished.
	for _, id := range []string{"A", "B"} {
		if err := r.p.Store.Put(&state.Task{ID: id, State: state.Done}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.p.Resume(); err != nil {
		t.Fatal(err)
	}
	wantIn(t, r.get("/p/shop"), "2 of 2 merged", form, button)
	r.ask()
	if rs, _ := r.p.Store.Reviews(); len(rs) != 2 {
		t.Fatalf("got %+v", rs)
	}
}

func TestReviewButtonText(t *testing.T) {
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.Local)
	asked := &state.Review{Number: 1, Status: state.ReviewAsked, Asked: now.Add(-90 * time.Second)}
	running := &state.Review{Number: 1, Status: state.ReviewRunning, Asked: now.Add(-time.Hour), Started: now.Add(-3*time.Minute - 50*time.Second)}
	for _, tt := range []struct {
		view scheduler.ReviewView
		want string
	}{
		{scheduler.ReviewView{}, "Review project"},
		{scheduler.ReviewView{Last: running}, "Review project"},
		{scheduler.ReviewView{Open: asked}, "Reviewing… 1m"},
		{scheduler.ReviewView{Open: running}, "Reviewing… 3m"},
		{scheduler.ReviewView{Open: asked, Wait: &pipeline.Waiting{Until: now.Add(45 * time.Minute)}}, "Review waits: Claude limit, until 15:45"},
		{scheduler.ReviewView{Open: running, Wait: &pipeline.Waiting{}}, "Review waits: waiting for a free slot"},
	} {
		b := newReviewButton(tt.view, "opus", now)
		if b.Text != tt.want || b.Busy != (tt.view.Open != nil) || !strings.HasSuffix(b.Hint, "(opus)") {
			t.Errorf("got %+v, want %q", b, tt.want)
		}
	}
}

func TestReviewBanner(t *testing.T) {
	r := newReviewSite(t)
	banners := func() string { t.Helper(); return section(t, r.get("/p/shop"), "banners") }
	notIn(t, banners(), "Review")
	for i, tt := range []struct {
		status, reason string
		found          int
		want           string
	}{
		{state.ReviewDone, "", 5, `<p class="banner you">Review 1 found 5 things · <a href="/p/shop/reviews/1">`},
		{state.ReviewDone, "", 1, `<p class="banner you">Review 2 found 1 thing · `},
		{state.ReviewDone, "", 0, `<p class="banner ok">Review 3 found nothing · `},
		{state.ReviewFailed, "no <b>\nanswer", 0, `<p class="banner bad">Review 4 failed: no &lt;b&gt; answer · `},
	} {
		n := i + 1
		r.ask()
		open := fmt.Sprintf("/p/shop/reviews/%d", n)
		r.get(open) // opening it while it runs doesn't count
		r.end(n, tt.status, tt.reason, "", make([]state.Finding, tt.found)...)
		wantIn(t, banners(), tt.want)
		r.get("/p/shop/reviews") // nor does the list
		wantIn(t, banners(), tt.want)
		r.get(open)
		notIn(t, banners(), "Review")
	}
}

func TestReviewPage(t *testing.T) {
	r := newReviewSite(t)
	r.ask()
	body := r.get("/p/shop/reviews/1")
	wantIn(t, body, `data-gate="running"`, "&lt;1m", "fable")
	notIn(t, body, "It found nothing")

	evil := state.Finding{Title: evilTitle, Repo: evilTitle, Severity: evilTitle, Problem: evilTitle, Fix: evilTitle,
		Files: []state.FindingFile{{Path: evilTitle, Line: 7}}, Tasks: []string{evilTitle}}
	one := func(title, severity string) state.Finding {
		return state.Finding{Title: title, Repo: "app", Severity: severity, Problem: "p", Fix: "f",
			Files: []state.FindingFile{{Path: "a.go", Line: 3}}, Tasks: []string{"A", "GONE-1"}}
	}
	r.end(1, state.ReviewDone, "", "All in all "+evilTitle, evil, one("Lowest", "low"), one("Highest", "high"), one("Middle", "medium"))

	body = r.get("/p/shop/reviews/1")
	notIn(t, body, "<img", evilTitle)
	wantIn(t, body, `data-gate="done"`, "All in all &lt;/script&gt;", "<code>a.go:3</code>", "onerror=alert(1)&gt;:7</code>",
		`tasks: <a href="/p/shop/t/A">A</a>, GONE-1`, `value="TASK-R1-2"`, `<option selected>app</option>`)
	last := -1
	for _, want := range []string{`<h2 class="severity">high</h2>`, "Highest", `<h2 class="severity">medium</h2>`, "Middle",
		`<h2 class="severity">low</h2>`, "Lowest", `<h2 class="severity">&lt;/script&gt;`} {
		at := strings.Index(body, want)
		if at <= last {
			t.Fatalf("%q is missing or out of order:\n%s", want, body)
		}
		last = at
	}

	for _, path := range []string{"/p/shop/reviews/2", "/p/shop/reviews/x", "/p/shop/reviews/1%2F..", "/p/nope/reviews/1", "/p/nope/reviews"} {
		if code, _ := get(t, r.h, path); code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, code)
		}
	}
}

func TestFindingActions(t *testing.T) {
	r := newReviewSite(t)
	r.ask()
	f := state.Finding{Title: "Lost event", Repo: "app", Severity: "high", Problem: "It is lost.", Fix: "Send it again.",
		Files: []state.FindingFile{{Path: "a.go", Line: 3}}}
	r.end(1, state.ReviewDone, "", "", f, f)
	r.ask()
	r.end(2, state.ReviewDone, "", "")
	fs, err := r.p.Store.Findings(1)
	if err != nil {
		t.Fatal(err)
	}
	at := func(i int, action string) string { return fmt.Sprintf("/p/shop/reviews/1/findings/%d/%s", fs[i].ID, action) }

	form := func(id string) url.Values {
		return url.Values{"id": {id}, "title": {"Lost " + evilTitle}, "repo": {"app"}, "depends_on": {"A"}}
	}
	for id, want := range map[string]string{"A": "already exists", "../x": "can't be a task id"} {
		if loc := r.post(at(0, "task"), form(id)); !strings.HasPrefix(loc, "/p/shop/reviews/1?error=") || !strings.Contains(loc, want) {
			t.Fatalf("%s leads to %s", id, loc)
		}
	}
	if loc := r.post(at(0, "task"), form("TASK-R1-1")); loc != "/p/shop/reviews/1?flash=made task TASK-R1-1" {
		t.Fatalf("leads to %s", loc)
	}
	path := filepath.Join(config.SMCDir(r.p.Dir()), "tasks", "TASK-R1-1.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if tk, err := task.Parse(path, data); err != nil || tk.Title != "Lost "+evilTitle || !strings.HasSuffix(tk.Body, "\nFound by project review 1.") {
		t.Fatalf("got %+v %v", tk, err)
	}
	for deadline := time.Now().Add(10 * time.Second); r.p.Task("TASK-R1-1") == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) { // the loop may just have read the folder before
			t.Fatal("the task never loaded")
		}
	}
	body := r.get("/p/shop/reviews/1")
	wantIn(t, body, `<a href="/p/shop/t/TASK-R1-1">task TASK-R1-1</a>`)
	notIn(t, body, at(0, "task"), at(0, "dismiss"))

	r.post(at(1, "dismiss"), url.Values{"note": {"on <b>purpose"}})
	body = r.get("/p/shop/reviews/1")
	_, bottom, _ := strings.Cut(body, "<h2>Dismissed</h2>")
	wantIn(t, bottom, `class="finding dismissed"`, "on &lt;b&gt;purpose", at(1, "reopen"))
	notIn(t, body, at(1, "dismiss"))
	if loc := r.post(at(1, "dismiss"), nil); !strings.Contains(loc, "error=") {
		t.Fatalf("dismissed twice: %s", loc)
	}
	r.post(at(1, "reopen"), nil)
	body = r.get("/p/shop/reviews/1")
	wantIn(t, body, at(1, "dismiss"), at(1, "task"))
	notIn(t, body, "<h2>Dismissed</h2>")

	token := url.Values{"token": {r.s.token}}
	for _, path := range []string{
		strings.Replace(at(1, "dismiss"), "reviews/1", "reviews/2", 1), // another review's
		at(1, "nope"), "/p/shop/reviews/1/findings/999/dismiss", "/p/shop/reviews/1/findings/x/dismiss",
	} {
		if w := post(r.h, "127.0.0.1:7777", path, token); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, w.Code)
		}
	}
	if f, _ := r.p.Store.Finding(fs[1].ID); f.Status != state.FindingOpen {
		t.Fatalf("got %+v", f)
	}
}

func TestReviewsList(t *testing.T) {
	r := newReviewSite(t)
	wantIn(t, r.get("/p/shop/reviews"), "No reviews yet")
	r.ask()
	r.end(1, state.ReviewDone, "", "", state.Finding{}, state.Finding{})
	r.ask()
	list := section(t, r.get("/p/shop/reviews"), "reviews")
	wantIn(t, list, `<span class="badge ok">done</span>`, "<td>2</td>", `<span class="badge run">running</span>`, "fable")
	newer, older := strings.Index(list, `href="/p/shop/reviews/2"`), strings.Index(list, `href="/p/shop/reviews/1"`)
	if newer < 0 || older < newer {
		t.Fatalf("not newest first:\n%s", list)
	}
}

func TestReviewLog(t *testing.T) {
	r := newReviewSite(t)
	r.ask()
	r.end(1, state.ReviewDone, "", "")
	dir := pipeline.LogDir(r.p.Dir(), state.ReviewID(1))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	log := `{"type":"assistant","message":{"content":[{"type":"text","text":"Looking"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "01-project_review.jsonl"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(r.p.Dir()), "outside.txt"), []byte("OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	const link = "/p/shop/reviews/1/log/01-project_review.jsonl"
	wantIn(t, r.get("/p/shop/reviews/1"), `<a href="`+link+`">`)
	wantIn(t, r.get(link), "Looking", `<a href="/p/shop/reviews/1">review 1</a>`)
	for _, path := range []string{
		"/p/shop/reviews/1/log/..%2F..%2F..%2Fproject.yaml",
		"/p/shop/reviews/1/log/..%2F..%2F..%2F..%2F..%2Foutside.txt",
		"/p/shop/reviews/%2e%2e%2f%2e%2e/log/project.yaml",
		"/p/shop/reviews/x/log/01-project_review.jsonl",
		"/p/shop/reviews/2/log/01-project_review.jsonl",
		"/p/shop/reviews/1/log/nope.jsonl",
		"/p/shop/t/_review%2F1/log/01-project_review.jsonl",
	} {
		if code, body := get(t, r.h, path); code != http.StatusNotFound || strings.Contains(body, "OUTSIDE") {
			t.Errorf("%s: %d, want 404", path, code)
		}
	}
}
