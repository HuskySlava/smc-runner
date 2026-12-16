package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/github"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// fakeClaude answers by step name (taken from the log file name).
type fakeClaude struct {
	t      *testing.T
	calls  []claude.Step
	byStep map[string]func(st claude.Step, n int) *claude.Result
	count  map[string]int
}

func (f *fakeClaude) Run(_ context.Context, st claude.Step) (*claude.Result, error) {
	f.calls = append(f.calls, st)
	base := filepath.Base(st.LogPath)
	step := strings.TrimSuffix(base[strings.Index(base, "-")+1:], ".jsonl")
	f.count[step]++
	h, ok := f.byStep[step]
	if !ok {
		f.t.Fatalf("unexpected step %s", step)
	}
	r := h(st, f.count[step])
	if r.SessionID == "" {
		r.SessionID = step + "-session"
	}
	if r.Subtype == "" {
		r.Subtype = "success"
	}
	return r, nil
}

func structured(v any) *claude.Result {
	b, _ := json.Marshal(v)
	return &claude.Result{Structured: b}
}

func approve() *claude.Result {
	return structured(verdict{Verdict: "approve", Summary: "fine"})
}

func decline(c string) *claude.Result {
	return structured(verdict{Verdict: "decline", Summary: "no", Comments: []string{c}})
}

type fakeHost struct {
	created, readied, merged int
	comments                 []string
	subject                  string
	human                    []github.Comment
}

func (h *fakeHost) CreateDraftPR(_, _, _, _, _ string) (int, string, bool, error) {
	h.created++
	return 1, "https://github.com/me/repo/pull/1", true, nil
}
func (h *fakeHost) Comment(_ string, _ int, body string) error {
	h.comments = append(h.comments, body)
	return nil
}
func (h *fakeHost) MarkReady(string, int) error { h.readied++; return nil }
func (h *fakeHost) HumanComments(string, int, time.Time) ([]github.Comment, error) {
	return h.human, nil
}
func (h *fakeHost) Mergeable(string, int) (bool, string, error) {
	return true, "OPEN/MERGEABLE/CLEAN", nil
}
func (h *fakeHost) SquashMerge(_ string, _ int, subject, _ string) error {
	h.merged++
	h.subject = subject
	return nil
}

type env struct {
	e    *Engine
	t    *task.Task
	fc   *fakeClaude
	host *fakeHost
}

// newEnv builds a project folder with one repo (cloned from a bare origin).
func newEnv(t *testing.T, checks []string) *env {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	proj := filepath.Join(root, "proj")
	repo := filepath.Join(proj, "app")
	run := func(dir string, args ...string) {
		if _, err := git.Run(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	os.MkdirAll(proj, 0o755)
	run(root, "init", "-q", "--bare", "-b", "main", origin)
	run(proj, "clone", "-q", origin, repo)
	run(repo, "config", "user.email", "t@example.com")
	run(repo, "config", "user.name", "T")
	os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n"), 0o644)
	run(repo, "add", ".")
	run(repo, "commit", "-q", "-m", "init")
	run(repo, "push", "-q", "origin", "main")

	os.MkdirAll(config.SMCDir(proj), 0o755)
	cfg := "repos:\n  app:\n    checks: [" + strings.Join(checks, ", ") + "]\n"
	os.WriteFile(filepath.Join(config.SMCDir(proj), "project.yaml"), []byte(cfg), 0o644)
	p, err := config.LoadProject(proj)
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(filepath.Join(config.SMCDir(proj), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	// Commits need an identity even on machines with no global git config.
	t.Setenv("GIT_AUTHOR_NAME", "T")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "T")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")

	fc := &fakeClaude{t: t, count: map[string]int{}, byStep: map[string]func(claude.Step, int) *claude.Result{
		"plan":        func(claude.Step, int) *claude.Result { return &claude.Result{Text: "## Goal\nDo it"} },
		"plan_review": func(claude.Step, int) *claude.Result { return approve() },
		"code": func(st claude.Step, n int) *claude.Result {
			os.WriteFile(filepath.Join(st.Dir, "feature.go"), []byte("package main\n// v"+string(rune('0'+n))+"\n"), 0o644)
			return &claude.Result{Text: "done"}
		},
		"code_review": func(claude.Step, int) *claude.Result { return approve() },
		"commit_message": func(claude.Step, int) *claude.Result {
			return structured(map[string]string{"summary": "Added the flag."})
		},
	}}
	host := &fakeHost{}
	e := &Engine{Proj: p, Store: st, Claude: fc, Host: host, Sleep: func(context.Context, time.Duration) error { return nil }}
	tk := &task.Task{ID: "SA-1", Title: "CLI", Repo: "app", Body: "Add a flag."}
	return &env{e: e, t: tk, fc: fc, host: host}
}

func (v *env) advance(t *testing.T, want string) *state.Task {
	t.Helper()
	s, err := v.e.Advance(context.Background(), v.t)
	if err != nil {
		t.Fatal(err)
	}
	if s.State != want {
		t.Fatalf("state = %s (%s), want %s", s.State, s.Reason, want)
	}
	return s
}

func (v *env) decide(gate string, ok bool, msg string) {
	v.e.Store.Decide(state.Decision{TaskID: v.t.ID, Gate: gate, Approve: ok, Message: msg})
}

func TestHappyPath(t *testing.T) {
	v := newEnv(t, []string{"test -f feature.go"})
	v.advance(t, state.PlanApproval)
	v.advance(t, state.PlanApproval) // still waiting, nothing ran
	if len(v.fc.calls) != 2 {
		t.Fatalf("calls = %d, want plan + review", len(v.fc.calls))
	}
	v.decide(state.PlanApproval, true, "")
	s := v.advance(t, state.CodeApproval)
	if v.host.created != 1 || v.host.readied != 1 || len(v.host.comments) != 1 {
		t.Fatalf("host: %+v", v.host)
	}
	if _, err := os.Stat(s.Worktree); err != nil {
		t.Fatalf("worktree should exist while open: %v", err)
	}
	v.decide(state.CodeApproval, true, "")
	s = v.advance(t, state.Done)
	if v.host.subject != "SA-1 - CLI - Added the flag" {
		t.Fatalf("subject = %q", v.host.subject)
	}
	if _, err := os.Stat(s.Worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree should be removed after merge")
	}
	runs, _ := v.e.Store.Runs("SA-1")
	if len(runs) != 5 {
		t.Fatalf("runs = %d, want 5", len(runs))
	}
	// Read-only steps never get edit tools; the code step edits only via acceptEdits.
	for _, c := range v.fc.calls {
		step := filepath.Base(c.LogPath)
		if strings.Contains(step, "plan") && strings.Contains(strings.Join(c.Tools, ","), "Edit") {
			t.Fatalf("%s got edit tools", step)
		}
		if strings.HasSuffix(step, "-code.jsonl") && c.PermissionMode != "acceptEdits" {
			t.Fatalf("code step mode = %q", c.PermissionMode)
		}
	}
}

func TestPlanReviewCapGoesToMe(t *testing.T) {
	v := newEnv(t, nil)
	v.fc.byStep["plan_review"] = func(claude.Step, int) *claude.Result { return decline("too vague") }
	s := v.advance(t, state.NeedsMe)
	if s.StuckFrom != state.Planning || s.PlanRounds != 3 || !strings.Contains(s.Reason, "declined 3 times") {
		t.Fatalf("got %+v", s)
	}
	// Fixes resume the planning session and carry the feedback.
	var plans []claude.Step
	for _, c := range v.fc.calls {
		if strings.HasSuffix(c.LogPath, "-plan.jsonl") {
			plans = append(plans, c)
		}
	}
	if len(plans) != 3 || plans[0].Resume != "" || plans[1].Resume != "plan-session" || !strings.Contains(plans[1].Prompt, "too vague") {
		t.Fatalf("plan calls: %+v", plans)
	}
}

func TestChecksFailThenFix(t *testing.T) {
	v := newEnv(t, []string{"grep -q v2 feature.go"})
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	v.advance(t, state.Done)
	if v.fc.count["code"] != 2 || v.fc.count["code_review"] != 1 {
		t.Fatalf("counts: %v", v.fc.count)
	}
	for _, c := range v.fc.calls {
		if strings.HasSuffix(c.LogPath, "-code.jsonl") && c.Resume != "" && !strings.Contains(c.Prompt, "Check failed") {
			t.Fatalf("fix prompt should carry check output: %q", c.Prompt)
		}
	}
}

func TestHumanCodeDeclineUsesPRComments(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan = "auto"
	v.advance(t, state.CodeApproval)
	v.host.human = []github.Comment{{Body: "rename x", Path: "feature.go", Line: 2}}
	v.decide(state.CodeApproval, false, "see comments")
	v.advance(t, state.CodeApproval)
	var fix *claude.Step
	for i, c := range v.fc.calls {
		if strings.HasSuffix(c.LogPath, "-code.jsonl") && c.Resume != "" {
			fix = &v.fc.calls[i]
		}
	}
	if fix == nil || !strings.Contains(fix.Prompt, "see comments") || !strings.Contains(fix.Prompt, "feature.go:2: rename x") {
		t.Fatalf("fix call: %+v", fix)
	}
	if v.host.created != 1 || v.host.readied != 1 {
		t.Fatalf("PR should be reused and readied once: %+v", v.host)
	}
}

func TestUsagePause(t *testing.T) {
	v := newEnv(t, nil)
	v.e.UsagePauseAt = 0.6
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	v.e.Now = func() time.Time { return now }
	var slept []time.Duration
	v.e.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	v.fc.byStep["plan"] = func(claude.Step, int) *claude.Result {
		r := &claude.Result{Text: "plan"}
		r.RateLimit = &claude.RateLimitInfo{Status: "allowed", Windows: map[string]claude.Window{
			"five_hour": {Utilization: 0.7, ResetsAt: now.Add(time.Hour).Unix()},
		}}
		return r
	}
	v.advance(t, state.PlanApproval)
	if len(slept) != 1 || slept[0] != time.Hour+time.Minute {
		t.Fatalf("slept %v, want one pause of 1h1m before the review", slept)
	}
}

func TestCommitSubject(t *testing.T) {
	tk := &task.Task{ID: "CT-1738", Title: "Security"}
	if got := CommitSubject("{id} - {title} - {summary}", tk, " Added rate limit. "); got != "CT-1738 - Security - Added rate limit" {
		t.Fatalf("got %q", got)
	}
}
