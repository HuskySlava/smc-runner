package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// reviewEnv is newEnv with a second repo, web, whose base branch is dev, and a
// review that finds nothing.
func reviewEnv(t *testing.T) *env {
	t.Helper()
	v := newEnv(t, nil)
	repo := filepath.Join(v.e.Proj.Dir, "web")
	origin := filepath.Join(t.TempDir(), "web.git")
	gitRun(t, v.e.Proj.Dir, "init", "-q", "--bare", "-b", "main", origin)
	gitRun(t, v.e.Proj.Dir, "clone", "-q", origin, repo)
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	gitRun(t, repo, "push", "-q", "origin", "HEAD:main")
	if err := os.WriteFile(filepath.Join(repo, "page.js"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "page")
	gitRun(t, repo, "push", "-q", "origin", "HEAD:dev")
	v.e.Proj.Repos["web"] = config.Repo{Host: "github", BaseBranch: "dev"}
	v.fc.byStep["project_review"] = func(claude.Step, int) *claude.Result { return found() }
	return v
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git.Run(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func found(fs ...state.Finding) *claude.Result {
	return structured(reviewAnswer{Summary: "Looked at all.", Findings: fs})
}

func finding(title, repo, severity string, paths ...string) state.Finding {
	f := state.Finding{Title: title, Repo: repo, Severity: severity, Tasks: []string{"SA-1"}, Problem: "p", Fix: "f"}
	for _, p := range paths {
		f.Files = append(f.Files, state.FindingFile{Path: p, Line: 1})
	}
	return f
}

// runReview asks for a review, runs it and returns it as saved.
func (v *env) runReview(t *testing.T, tasks ...*task.Task) *state.Review {
	t.Helper()
	n, err := v.e.Store.AskReview(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := v.e.Review(context.Background(), n, tasks); err != nil {
		t.Fatal(err)
	}
	r, err := v.e.Store.Review(n)
	if err != nil || r == nil {
		t.Fatalf("review %d: %+v %v", n, r, err)
	}
	return r
}

// noWorkspace wants nothing left of any review, also in the repos' own list.
func (v *env) noWorkspace(t *testing.T) {
	t.Helper()
	if left, _ := os.ReadDir(v.e.reviewsDir()); len(left) != 0 {
		t.Errorf("workspaces left: %v", left)
	}
	for _, name := range v.e.repoNames() {
		if out := gitRun(t, filepath.Join(v.e.Proj.Dir, name), "worktree", "list"); strings.Contains(out, "\n") {
			t.Errorf("%s still knows a worktree:\n%s", name, out)
		}
	}
}

func TestReviewWorkspace(t *testing.T) {
	for _, ok := range []bool{true, false} {
		v := reviewEnv(t)
		web := filepath.Join(v.e.Proj.Dir, "web")
		dev := gitRun(t, web, "rev-parse", "origin/dev")
		gitRun(t, web, "update-ref", "refs/remotes/origin/dev", "origin/main") // out of date: it must fetch
		r := v.e.Proj.Repos["web"]
		r.SkipClaudeMD = true
		v.e.Proj.Repos["web"] = r
		v.fc.byStep["project_review"] = func(st claude.Step, _ int) *claude.Result {
			for name, want := range map[string]string{"web": dev, "app": gitRun(t, filepath.Join(v.e.Proj.Dir, "app"), "rev-parse", "origin/main")} {
				if got := gitRun(t, filepath.Join(st.Dir, name), "rev-parse", "HEAD"); got != want {
					t.Errorf("%s is at %s, want %s", name, got, want)
				}
			}
			res := found()
			res.CostUSD, res.IsError, res.Text = 1.5, !ok, "boom"
			return res
		}
		rv := v.runReview(t)
		want := state.ReviewDone
		if !ok {
			want = state.ReviewFailed
		}
		if rv.Status != want || rv.Model != "fable" || rv.CostUSD != 1.5 || rv.Started.IsZero() || rv.Ended.IsZero() || strings.Contains(rv.Reason, "boom") == ok {
			t.Fatalf("ok %v: %+v", ok, rv)
		}
		v.noWorkspace(t)

		smc := config.SMCDir(v.e.Proj.Dir)
		st := v.fc.calls[0]
		if st.Dir != filepath.Join(smc, "review", "1") || st.LogPath != filepath.Join(smc, "logs", "_review", "1", "01-project_review.jsonl") {
			t.Errorf("dir %s, log %s", st.Dir, st.LogPath)
		}
		if st.PermissionMode != "dontAsk" || !slices.Equal(st.Tools, []string{"Read", "Grep", "Glob", "Bash"}) || st.MaxTurns != 60 || st.MaxBudgetUSD != 10 ||
			st.JSONSchema != reviewSchema || !strings.HasPrefix(st.SystemPrompt, "You are the PROJECT REVIEW step") {
			t.Errorf("step: %+v", st)
		}
		for _, rule := range st.AllowedTools {
			if !strings.HasPrefix(rule, "Bash(git ") {
				t.Errorf("allows %s", rule)
			}
		}
		if len(st.AllowedTools) != 9 || !slices.Contains(st.AllowedTools, "Bash(git -C web show *)") || !slices.Contains(st.AllowedTools, "Bash(git log *)") {
			t.Errorf("allowed: %v", st.AllowedTools)
		}
		if !slices.Equal(st.SkipInstructions, []string{filepath.Join(st.Dir, "web", "**")}) {
			t.Errorf("skips %v", st.SkipInstructions)
		}
	}
}

func TestReviewCheckoutFails(t *testing.T) {
	v := reviewEnv(t)
	v.e.Proj.Repos["web"] = config.Repo{Host: "github", BaseBranch: "nope"}
	if r := v.runReview(t); r.Status != state.ReviewFailed || !strings.Contains(r.Reason, "repo web") || len(v.fc.calls) != 0 {
		t.Fatalf("%+v, %d calls", r, len(v.fc.calls))
	}
	v.noWorkspace(t)

	// A repo outside the project folder: the cleanup must not touch it either.
	outside := filepath.Join(filepath.Dir(v.e.Proj.Dir), "keep")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	v.e.Proj.Repos = map[string]config.Repo{"../../../../keep": {}}
	if r := v.runReview(t); r.Status != state.ReviewFailed || !strings.Contains(r.Reason, "outside the project folder") {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}

	v.e.Proj.Repos = nil
	if r := v.runReview(t); r.Status != state.ReviewFailed || !strings.Contains(r.Reason, "no repos") {
		t.Fatalf("%+v", r)
	}
}

func TestCleanReviews(t *testing.T) {
	v := reviewEnv(t)
	v.e.CleanReviews() // nothing there yet
	for _, name := range []string{"app", "web"} {
		if err := git.AddDetached(filepath.Join(v.e.Proj.Dir, name), filepath.Join(v.e.reviewsDir(), "7", name), "main"); err != nil {
			t.Fatal(err)
		}
	}
	v.e.CleanReviews()
	v.noWorkspace(t)
}

func TestReviewPromptFromProject(t *testing.T) {
	v := reviewEnv(t)
	old := &task.Task{ID: "A", Title: "Login", Repo: "app", Body: "Build the login."}
	fresh := &task.Task{ID: "B", Title: "Form", Repo: "web", Body: strings.Repeat("é", 2500), DependsOn: []string{"A"}}
	human := &task.Task{ID: "H", Title: "Migrate", Human: true, Body: "Run it."}
	todo := &task.Task{ID: "Z", Title: "Later", Repo: "web", Body: "Not yet."}
	tasks := []*task.Task{old, fresh, human, todo}
	merge := func(id string) {
		if err := errors.Join(v.e.Store.Put(&state.Task{ID: id, State: state.Done}), v.e.Store.Event(id, "state", state.Done)); err != nil {
			t.Fatal(err)
		}
	}
	section := func(prompt, id string) string {
		_, rest, ok := strings.Cut(prompt, "\n### "+id+": ")
		if !ok {
			t.Fatalf("no task %s in:\n%s", id, prompt)
		}
		rest, _, _ = strings.Cut(rest, "\n##")
		return rest
	}
	const isFresh, isOld = "merged since the last finished review: yes", "merged since the last finished review: no"

	merge("A")
	v.fc.byStep["project_review"] = func(claude.Step, int) *claude.Result { return found(finding("Token name", "app", "high", "main.go")) }
	v.runReview(t, tasks...)
	first := v.fc.calls[0].Prompt
	for _, want := range []string{"- app (branch main)", "- web (branch dev)", "The project has no spec.", "There are none."} {
		if !strings.Contains(first, want) {
			t.Errorf("missing %q in:\n%s", want, first)
		}
	}
	if !strings.Contains(section(first, "A"), isFresh) {
		t.Errorf("no review before, so A is new:\n%s", section(first, "A"))
	}

	// A failed review doesn't count as the last finished one.
	merge("B")
	merge("H")
	v.fc.byStep["project_review"] = func(claude.Step, int) *claude.Result { return &claude.Result{IsError: true} }
	v.runReview(t, tasks...)
	if err := os.WriteFile(config.SpecPath(v.e.Proj.Dir), []byte("# Shop\nSells things.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v.runReview(t, tasks...)
	p := v.fc.calls[2].Prompt
	if !strings.Contains(p, "<spec>\n# Shop\nSells things.\n</spec>") || strings.Contains(p, "has no spec") {
		t.Errorf("spec:\n%s", p)
	}
	if !strings.Contains(p, "- Token name (repo app, open): main.go:1\n") {
		t.Errorf("known finding:\n%s", p)
	}
	if a := section(p, "A"); !strings.Contains(a, isOld) || !strings.Contains(a, "Build the login.") || !strings.Contains(a, "- repo: app\n- state: done\n") {
		t.Errorf("A:\n%s", a)
	}
	if b := section(p, "B"); !strings.Contains(b, isFresh) || !strings.Contains(b, "- depends_on: A\n") || strings.Count(b, "é") != 2000 || !strings.Contains(b, "(cut)") {
		t.Errorf("B:\n%s", b)
	}
	if h := section(p, "H"); !strings.Contains(h, "a human task") || strings.Contains(h, "merged") {
		t.Errorf("H:\n%s", h)
	}
	if z := section(p, "Z"); !strings.Contains(z, "- state: new\n") || strings.Contains(z, "merged") {
		t.Errorf("Z:\n%s", z)
	}
	if strings.Contains(p, "Left out below") {
		t.Errorf("nothing should be left out:\n%s", p)
	}
}

func TestReviewPromptOverride(t *testing.T) {
	v := reviewEnv(t)
	dir := filepath.Join(config.SMCDir(v.e.Proj.Dir), "prompts")
	if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "project-review.md"), []byte("MINE"), 0o644)); err != nil {
		t.Fatal(err)
	}
	v.runReview(t)
	if got := v.fc.calls[0].SystemPrompt; got != "MINE" {
		t.Fatalf("system prompt %q", got)
	}
}

func TestReviewPromptKnownFindings(t *testing.T) {
	in := &reviewInput{}
	for _, f := range []struct{ title, status, taskID string }{
		{"One", state.FindingOpen, ""}, {"Two", state.FindingTask, "SA-9"}, {"Three", state.FindingDismissed, ""},
	} {
		k := finding(f.title, "app", "low", "a.go", "b.go")
		k.Status, k.TaskID = f.status, f.taskID
		in.known = append(in.known, k)
	}
	p, err := in.prompt(maxReviewPrompt)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"- One (repo app, open): a.go:1, b.go:1\n", "- Two (repo app, made into task SA-9): ", "- Three (repo app, dismissed): ",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("missing %q in:\n%s", want, p)
		}
	}
}

func TestReviewPromptSizeCap(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	in := &reviewInput{spec: "The spec."}
	for i := range 200 {
		rt := reviewTask{Task: &task.Task{ID: fmt.Sprintf("T%03d", i), Title: "T", Repo: "app", Body: fmt.Sprintf("body%03d ", i) + strings.Repeat("x", 1900)}, state: state.New}
		if i < 150 { // the higher the id, the earlier it merged
			rt.state, rt.merged, rt.mergedAt = state.Done, true, at.Add(-time.Duration(i)*time.Hour)
		}
		in.tasks = append(in.tasks, rt)
	}
	p, err := in.prompt(maxReviewPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if len(p) >= maxReviewPrompt || len(p) < maxReviewPrompt-5000 {
		t.Fatalf("%d bytes: want just under %d", len(p), maxReviewPrompt)
	}
	cut := strings.Count(p, "- text: left out\n")
	if cut == 0 || !strings.Contains(p, fmt.Sprintf("Left out below, because the project is too large for one prompt: the texts of the %d oldest tasks.", cut)) {
		t.Fatalf("%d texts left out, not said:\n%.500s", cut, p)
	}
	for i := range 200 {
		gone := i < 150 && i >= 150-cut
		if strings.Contains(p, fmt.Sprintf("body%03d ", i)) == gone {
			t.Errorf("T%03d: left out should be %v (%d cut)", i, gone, cut)
		}
		if !strings.Contains(p, fmt.Sprintf("### T%03d: T\n", i)) {
			t.Errorf("T%03d itself must stay", i)
		}
	}

	// Then the oldest known findings, and at last the end of the spec.
	in.tasks = in.tasks[:3]
	for i := range 3000 {
		in.known = append(in.known, finding(fmt.Sprintf("K%04d", i), "app", "low", strings.Repeat("d/", 50)+"a.go"))
	}
	p, err = in.prompt(maxReviewPrompt)
	if err != nil || len(p) >= maxReviewPrompt || !strings.Contains(p, "oldest known findings.") || strings.Contains(p, "K0000 ") || !strings.Contains(p, "K2999 ") || !strings.Contains(p, "The spec.\n") {
		t.Fatalf("findings: %d bytes, %v:\n%.500s", len(p), err, p)
	}
	in.spec = strings.Repeat("é", maxReviewPrompt)
	p, err = in.prompt(maxReviewPrompt)
	if err != nil || len(p) >= maxReviewPrompt || len(p) < maxReviewPrompt-10 || !strings.Contains(p, "the end of the spec.") || !utf8.ValidString(p) {
		t.Fatalf("spec: %d bytes, %v:\n%.500s", len(p), err, p)
	}

	if _, err := in.prompt(100); err == nil {
		t.Fatal("want an error when the task list alone is too long")
	}
}

func TestReviewChecksAnswer(t *testing.T) {
	v := reviewEnv(t)
	var said strings.Builder
	v.e.Out = &said
	v.fc.byStep["project_review"] = func(st claude.Step, _ int) *claude.Result {
		return found(
			finding("Low one", "web", "low", "page.js"),
			finding("No repo", "nope", "high", "main.go"),
			finding("No files", "app", "high", "gone.go", "../web/page.js", "../../../project.yaml", "/etc/hosts", ""),
			finding("Odd", "app", "critical", "main.go"),
			finding("Token  name\n", "app", "high", "gone.go", "app/main.go", filepath.Join(st.Dir, "app", "main.go")),
		)
	}
	r := v.runReview(t)
	fs, err := v.e.Store.Findings(r.Number)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fs {
		got = append(got, fmt.Sprint(f.Severity, " ", f.Title, " ", f.Files))
		if f.Key == "" || f.Status != state.FindingOpen || f.Problem != "p" || f.Fix != "f" || !slices.Equal(f.Tasks, []string{"SA-1"}) {
			t.Errorf("saved %+v", f)
		}
	}
	if want := []string{"high Token name [main.go:1 main.go:1]", "low Low one [page.js:1]", "low Odd [main.go:1]"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if r.Summary != "Looked at all." {
		t.Errorf("summary %q", r.Summary)
	}
	for _, want := range []string{`dropped finding "No repo"`, `dropped finding "No files"`, `finding "Token name": dropped file "gone.go"`} {
		if !strings.Contains(said.String(), want) {
			t.Errorf("not logged: %s in\n%s", want, said.String())
		}
	}
}

func TestReviewKeepsTheWorst20(t *testing.T) {
	v := reviewEnv(t)
	var said strings.Builder
	v.e.Out = &said
	var fs []state.Finding
	for i := range 25 {
		fs = append(fs, finding(fmt.Sprintf("F%02d", i), "app", []string{"low", "medium", "high"}[min(i/8, 2)], "main.go"))
	}
	v.fc.byStep["project_review"] = func(claude.Step, int) *claude.Result { return found(fs...) }
	r := v.runReview(t)
	got, err := v.e.Store.Findings(r.Number)
	if err != nil || len(got) != 20 {
		t.Fatalf("%d findings, %v", len(got), err)
	}
	// 9 high, 8 medium, and the first 3 of 8 low.
	if got[0].Title != "F16" || got[9].Title != "F08" || got[17].Title != "F00" || got[19].Title != "F02" {
		t.Fatalf("order: %+v", got)
	}
	if n := strings.Count(said.String(), "over the limit of 20"); n != 5 {
		t.Fatalf("%d drops logged:\n%s", n, said.String())
	}
}

func TestReviewStepFails(t *testing.T) {
	const hint = "set steps.project_review.model in project.yaml"
	for _, c := range []struct {
		name string
		res  claude.Result
		want string
		hint bool
	}{
		{"no model", claude.Result{IsError: true, Text: "There's an issue with the selected model (fable). It may not exist or you may not have access to it."}, "selected model", true},
		{"turns", claude.Result{IsError: true, Subtype: "error_max_turns"}, "error_max_turns", false},
		{"other", claude.Result{IsError: true, Text: "file not found"}, "file not found", false},
		{"no answer", claude.Result{Text: "hi"}, "no usable answer", false},
		{"credits", claude.Result{KilledForOverage: true, RateLimit: &claude.RateLimitInfo{IsUsingOverage: true}}, "usage credits", false},
	} {
		v := reviewEnv(t)
		v.fc.byStep["project_review"] = func(claude.Step, int) *claude.Result { r := c.res; return &r }
		r := v.runReview(t)
		if r.Status != state.ReviewFailed || !strings.Contains(r.Reason, c.want) || strings.Contains(r.Reason, hint) != c.hint || len(v.fc.calls) != 1 {
			t.Errorf("%s: %+v after %d calls", c.name, r, len(v.fc.calls))
		}
		v.noWorkspace(t)
	}
}

// It waits for usage before it starts, so it is still only asked for then. My
// pause doesn't hold it.
func TestReviewWaitsForUsageNotForMe(t *testing.T) {
	v := reviewEnv(t)
	v.pause(t)
	v.e.Usage = &Usage{PauseAt: 0.6}
	v.e.Usage.update(&claude.RateLimitInfo{Windows: map[string]claude.Window{
		"five_hour": {Utilization: 0.7, ResetsAt: time.Now().Add(time.Hour).Unix()},
	}}, time.Now())
	slept := 0
	v.e.Sleep = func(ctx context.Context, _ time.Duration) error {
		slept++
		if n, err := v.e.Store.AskedReview(); n != 1 || err != nil || len(v.fc.calls) != 0 {
			t.Errorf("while waiting: asked %d %v, %d calls", n, err, len(v.fc.calls))
		}
		return ctx.Err()
	}
	if r := v.runReview(t); r.Status != state.ReviewDone || slept != 1 {
		t.Fatalf("%+v, slept %d times", r, slept)
	}

	// Stopped while it waits: it stays asked for.
	v.e.Usage.update(&claude.RateLimitInfo{Windows: map[string]claude.Window{
		"five_hour": {Utilization: 0.7, ResetsAt: time.Now().Add(time.Hour).Unix()},
	}}, time.Now())
	n, err := v.e.Store.AskReview(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.e.Sleep = func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() }
	if err := v.e.Review(ctx, n, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if got, _ := v.e.Store.AskedReview(); got != n {
		t.Fatalf("asked for: %d, want %d", got, n)
	}
}
