package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/secret"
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
	if r.KilledForOverage { // as the real runner does
		return r, errors.New("stopped: run started using usage credits")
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
	human                    []codehost.Comment
	byHand                   bool  // the PR was merged outside the tool
	mergeableErr             error // Mergeable fails with it
	base                     string
}

func (h *fakeHost) Check() error { return nil }
func (h *fakeHost) CreateDraftPR(_, base, _, _, _ string) (int, string, bool, error) {
	h.created++
	h.base = base
	return 1, "https://github.com/me/repo/pull/1", true, nil
}
func (h *fakeHost) Comment(_ string, _ int, body string) error {
	h.comments = append(h.comments, body)
	return nil
}
func (h *fakeHost) MarkReady(string, int) error { h.readied++; return nil }
func (h *fakeHost) HumanComments(string, int, time.Time) ([]codehost.Comment, error) {
	return h.human, nil
}
func (h *fakeHost) Mergeable(string, int) (bool, string, error) {
	if h.mergeableErr != nil {
		return false, "", h.mergeableErr
	}
	if h.merged > 0 || h.byHand {
		return false, "MERGED/UNKNOWN/UNKNOWN", nil
	}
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
	cfg := "repos:\n  app:\n    host: github\n    checks: [" + strings.Join(checks, ", ") + "]\n"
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
	if err := st.Resume(time.Now()); err != nil { // a new project starts paused
		t.Fatal(err)
	}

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
	e := &Engine{Proj: p, Store: st, Claude: fc, Hosts: codehost.Hosts{codehost.GitHub: host}, Sleep: func(context.Context, time.Duration) error { return nil }}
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

// A repo with its own base_branch is branched from it and its PR targets it.
func TestRepoBaseBranch(t *testing.T) {
	v := newEnv(t, []string{"test -f dev.txt"})
	repo := filepath.Join(v.e.Proj.Dir, "app")
	for _, args := range [][]string{{"checkout", "-q", "-b", "dev"}, {"commit", "-q", "--allow-empty", "-m", "x"}} {
		if _, err := git.Run(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(repo, "dev.txt"), []byte("dev\n"), 0o644)
	for _, args := range [][]string{{"add", "."}, {"commit", "-q", "-m", "dev"}, {"push", "-q", "origin", "dev"}, {"checkout", "-q", "main"}} {
		if _, err := git.Run(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	r := v.e.Proj.Repos["app"]
	r.BaseBranch = "dev"
	v.e.Proj.Repos["app"] = r

	v.advance(t, state.PlanApproval)
	v.decide(state.PlanApproval, true, "")
	v.advance(t, state.CodeApproval) // the check passes only on a branch made from dev
	if v.host.base != "dev" {
		t.Fatalf("PR base = %q, want dev", v.host.base)
	}
}

// skip_claude_md keeps every step from loading the instruction files inside
// the task's worktree, and nothing else.
func TestSkipClaudeMD(t *testing.T) {
	v := newEnv(t, nil)
	v.advance(t, state.PlanApproval)
	for _, c := range v.fc.calls {
		if c.SkipInstructions != nil {
			t.Fatalf("nothing is skipped by default: %v", c.SkipInstructions)
		}
	}
	r := v.e.Proj.Repos["app"]
	r.SkipClaudeMD = true
	v.e.Proj.Repos["app"] = r
	n := len(v.fc.calls)
	v.decide(state.PlanApproval, true, "")
	s := v.advance(t, state.CodeApproval)
	for _, c := range v.fc.calls[n:] {
		if !slices.Equal(c.SkipInstructions, []string{filepath.Join(s.Worktree, "**")}) {
			t.Fatalf("%s skips %v", filepath.Base(c.LogPath), c.SkipInstructions)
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

// `smc cancel` in a terminal, while another smc runs a step of the task.
func TestCancelFromAnotherProcessWins(t *testing.T) {
	v := newEnv(t, nil)
	v.fc.byStep["plan"] = func(claude.Step, int) *claude.Result {
		s, _ := v.e.Store.Get(v.t.ID)
		s.State = state.Cancelled
		if err := v.e.Store.Put(s); err != nil {
			t.Error(err)
		}
		return &claude.Result{Text: "## Goal\nDo it"}
	}
	v.advance(t, state.Cancelled)
	if s, _ := v.e.Store.Get(v.t.ID); s.State != state.Cancelled || v.fc.count["plan_review"] != 0 {
		t.Fatalf("state %s, steps %v", s.State, v.fc.count)
	}
	v.advance(t, state.Cancelled) // and it stays so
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

// A cancelled task (or smc shutting down) stops a running check at once, with
// what it started, and it is not taken for a failed check.
func TestCancelStopsChecks(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "survived")
	v := newEnv(t, nil)
	v.e.Proj.Repos["app"] = config.Repo{Host: "github", Checks: []string{"sh -c 'sleep 3; touch " + marker + "' & wait"}}
	v.e.Proj.Approvals.Plan = "auto"
	ctx, cancel := context.WithCancel(context.Background())
	v.fc.byStep["code_review"] = func(claude.Step, int) *claude.Result { t.Error("the review ran"); return approve() }
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	s, err := v.e.Advance(ctx, v.t)
	if !errors.Is(err, context.Canceled) || time.Since(start) > 2500*time.Millisecond {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
	if s.State != state.Checks || s.CodeRounds != 0 || v.host.created != 0 {
		t.Fatalf("state %s, fix rounds %d, %d PRs", s.State, s.CodeRounds, v.host.created)
	}
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the check's child process went on after the cancel")
	}
}

func TestChecksDontGetSecrets(t *testing.T) {
	v := newEnv(t, nil)
	t.Setenv(secret.JiraToken, "tok-should-not-leak")
	t.Setenv(secret.BitbucketToken, "tok-should-not-leak")
	t.Setenv("SMC_TEST_PLAIN", "still-here")
	var said strings.Builder
	v.e.Out, v.e.Now = &said, time.Now
	dir := t.TempDir()
	out, err := v.e.runCheck(context.Background(), "SA-1", dir, "env")
	if err != nil {
		t.Fatal(err)
	}
	logs, _ := filepath.Glob(filepath.Join(v.e.taskDir("logs", "SA-1"), "*-check.log"))
	if len(logs) != 1 {
		t.Fatalf("logs = %v", logs)
	}
	log, _ := os.ReadFile(logs[0])
	for _, s := range []string{out, string(log)} {
		for _, bad := range []string{secret.JiraToken, secret.BitbucketToken, "tok-should-not-leak"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s reached the check:\n%s", bad, s)
			}
		}
		if !strings.Contains(s, "SMC_TEST_PLAIN=still-here") || !strings.Contains(s, "PWD="+dir) {
			t.Errorf("the rest of the environment should stay:\n%s", s)
		}
	}
	if strings.Contains(said.String(), "tok-should-not-leak") {
		t.Errorf("token in the progress lines:\n%s", said.String())
	}
}

func TestHumanCodeDeclineUsesPRComments(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan = "auto"
	v.advance(t, state.CodeApproval)
	v.host.human = []codehost.Comment{{Body: "rename x", Path: "feature.go", Line: 2}}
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

// A run stopped for using credits waits for the limit's reset and goes on. If
// the reset isn't known, the task comes to me instead of trying again.
func TestOverageWaitsForReset(t *testing.T) {
	for _, known := range []bool{true, false} {
		v := newEnv(t, nil)
		var slept []time.Duration
		v.e.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
		v.fc.byStep["plan"] = func(_ claude.Step, n int) *claude.Result {
			if n > 1 {
				return &claude.Result{Text: "## Goal\nDo it"}
			}
			rl := &claude.RateLimitInfo{IsUsingOverage: true}
			if known {
				rl.ResetsAt = time.Now().Add(time.Hour).Unix()
			}
			return &claude.Result{KilledForOverage: true, RateLimit: rl}
		}
		if !known {
			s := v.advance(t, state.NeedsMe)
			if !strings.Contains(s.Reason, "usage credits") || len(slept) != 0 || v.fc.count["plan"] != 1 {
				t.Fatalf("reset unknown: %q, slept %v, %v", s.Reason, slept, v.fc.count)
			}
			continue
		}
		v.advance(t, state.PlanApproval)
		if v.fc.count["plan"] != 2 || len(slept) != 1 || slept[0] < 59*time.Minute || slept[0] > 62*time.Minute {
			t.Fatalf("reset known: plans %d, slept %v", v.fc.count["plan"], slept)
		}
	}
}

func TestUsagePause(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Usage = &Usage{PauseAt: 0.6}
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
	if _, hits, _ := v.e.Usage.Snapshot(); len(hits) != 1 || hits[0].Why != "5-hour limit over pause level" {
		t.Fatalf("hits: %+v", hits)
	}
}

func TestWindowName(t *testing.T) {
	for key, want := range map[string]string{
		"five_hour": "5-hour limit", "seven_day": "Weekly", "seven_day_opus": "seven day opus",
	} {
		if got := WindowName(key); got != want {
			t.Errorf("%s: %q, want %q", key, got, want)
		}
	}
}

// recordPauses counts pauses and resumes in order, e.g. "pause 13:01".
func recordPauses(u *Usage) func() string {
	var mu sync.Mutex
	var got []string
	add := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, s)
	}
	u.OnPause = func(until time.Time) { add("pause " + until.UTC().Format("15:04")) }
	u.OnResume = func() { add("resume") }
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(got, ", ")
	}
}

func TestOnePausePerLimit(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Usage = &Usage{PauseAt: 0.6}
	got := recordPauses(v.e.Usage)
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var later atomic.Bool
	v.e.Now = func() time.Time {
		if later.Load() {
			return start.Add(2 * time.Hour)
		}
		return start
	}
	asleep, wake := make(chan struct{}, 2), make(chan struct{})
	v.e.Sleep = func(ctx context.Context, _ time.Duration) error {
		asleep <- struct{}{}
		select {
		case <-wake:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	reset := start.Add(time.Hour).Unix()
	v.fc.byStep["plan"] = func(_ claude.Step, n int) *claude.Result {
		r := &claude.Result{Text: "plan"}
		if n == 1 {
			r.RateLimit = &claude.RateLimitInfo{Status: "rejected", ResetsAt: reset, Windows: map[string]claude.Window{
				"five_hour": {Utilization: 1, ResetsAt: reset},
			}}
		}
		return r
	}

	ctx := context.Background()
	errs := make(chan error, 2)
	go func() { // hits the limit
		_, err := v.e.run(ctx, "SA-1", "plan", claude.Step{})
		errs <- err
	}()
	<-asleep
	go func() { errs <- v.e.waitForUsage(ctx, "SA-2") }() // sees it before starting
	<-asleep
	if got() != "pause 13:01" {
		t.Fatalf("while waiting: %s", got())
	}
	later.Store(true)
	close(wake)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got() != "pause 13:01, resume" {
		t.Fatalf("got %s", got())
	}
}

func TestCancelledPauseDoesNotResume(t *testing.T) {
	u := &Usage{}
	got := recordPauses(u)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	e := newEnv(t, nil).e
	e.Usage, e.Now, e.Sleep = u, func() time.Time { return now }, sleepCtx
	if err := e.pause(ctx, "SA-1", now.Add(time.Hour), "limit hit"); err == nil {
		t.Fatal("want the ctx error")
	}
	if got() != "pause 13:01" {
		t.Fatalf("got %s", got())
	}
	e.Usage = nil // no shared usage: must not crash
	e.pause(ctx, "SA-1", now, "limit hit")
}

func TestPauseAnnouncedAgainWhenMuchLater(t *testing.T) {
	u := &Usage{}
	got := recordPauses(u)
	at := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	u.enter(at)
	u.enter(at.Add(10 * time.Minute))
	u.enter(at.Add(5 * time.Hour))
	u.enter(at)
	for range 4 {
		u.leave(true)
	}
	u.enter(at) // a new pause
	if got() != "pause 13:00, pause 18:00, resume, pause 13:00" {
		t.Fatalf("got %s", got())
	}
}

func TestUsageOnChange(t *testing.T) {
	u := &Usage{}
	n := 0
	u.OnChange = func() {
		u.Snapshot() // must not deadlock
		n++
	}
	for i, change := range []func(){
		func() { u.update(&claude.RateLimitInfo{}, time.Now()) },
		func() { u.recordHit(LimitHit{Why: "limit hit"}) },
		u.clear,
	} {
		if change(); n != i+1 {
			t.Fatalf("change %d: %d calls", i, n)
		}
	}
}

func TestNeedsMeAt(t *testing.T) {
	v := newEnv(t, nil)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	v.e.Now = func() time.Time { return now }
	check := func(s *state.Task, want time.Time) {
		t.Helper()
		saved, _ := v.e.Store.Get(s.ID)
		if !s.NeedsMeAt.Equal(want) || !saved.NeedsMeAt.Equal(want) {
			t.Fatalf("NeedsMeAt = %s (saved %s), want %s", s.NeedsMeAt, saved.NeedsMeAt, want)
		}
	}
	first := now
	check(v.advance(t, state.PlanApproval), first)
	now = now.Add(time.Hour)
	check(v.advance(t, state.PlanApproval), first) // still the same wait
	v.decide(state.PlanApproval, false, "shorter")
	check(v.advance(t, state.PlanApproval), now) // back after a decline

	now = now.Add(time.Hour)
	v.decide(state.PlanApproval, true, "")
	check(v.advance(t, state.CodeApproval), now)

	// Stuck, and stuck again after a retry.
	v.fc.byStep["code_review"] = func(claude.Step, int) *claude.Result { return &claude.Result{Text: "no verdict"} }
	for range 2 {
		now = now.Add(time.Hour)
		s, _ := v.e.Store.Get("SA-1")
		s.State = state.CodeReview
		v.e.Store.Put(s)
		check(v.advance(t, state.NeedsMe), now)
	}
}

// A retry at a limit must continue, in the timeline, from where the engine does.
func TestTimelineKnowsRetryLimits(t *testing.T) {
	for _, tt := range []struct {
		name, checks, declines, stuckFrom, kind string
	}{
		{"checks", "test -f nope", "", state.Coding, KindCode},
		{"code review", "", "code_review", state.Coding, KindCode},
		{"plan review", "", "plan_review", state.Planning, KindPlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var checks []string
			if tt.checks != "" {
				checks = []string{tt.checks}
			}
			v := newEnv(t, checks)
			v.e.Proj.Approvals.Plan = "auto"
			if tt.declines != "" {
				v.fc.byStep[tt.declines] = func(claude.Step, int) *claude.Result { return decline("no good") }
			}
			s := v.advance(t, state.NeedsMe)
			if s.StuckFrom != tt.stuckFrom {
				t.Fatalf("stuck from %s, want %s", s.StuckFrom, tt.stuckFrom)
			}
			v.e.Store.Event("SA-1", "retry", "")
			ev, err := v.e.Store.AllEvents("SA-1")
			if err != nil {
				t.Fatal(err)
			}
			ph := Phases(ev, nil, nil, nil, v.e.Proj.Retries.CodeFix, time.Now())
			if len(ph) < 3 {
				t.Fatalf("phases: %+v", ph)
			}
			failed, bad, last := ph[len(ph)-3], ph[len(ph)-2], ph[len(ph)-1]
			if bad.Kind != KindBad || bad.Note != s.Reason {
				t.Fatalf("stuck phase: %+v", bad)
			}
			if last.Kind != tt.kind || last.Note != "" || !last.End.IsZero() {
				t.Fatalf("after the retry: %+v, want an open %s phase", last, tt.kind)
			}
			if tt.checks != "" && (failed.Kind != KindTests || failed.Note != "failed") {
				t.Fatalf("failed checks: %+v", failed)
			}
		})
	}
}

func TestUsageWaitsAreSaved(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Usage = &Usage{PauseAt: 0.6}
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	now := start
	v.e.Now = func() time.Time { return now }
	var untils []time.Time
	v.e.Sleep = func(_ context.Context, d time.Duration) error {
		if w := v.e.Waiting("SA-1"); w != nil {
			untils = append(untils, w.Until)
		}
		now = now.Add(d)
		return nil
	}
	v.fc.byStep["plan"] = func(_ claude.Step, n int) *claude.Result {
		if n == 1 { // limit hit, reset unknown: 15m + 1m
			return &claude.Result{IsError: true, Text: "You've hit your limit"}
		}
		r := &claude.Result{Text: "plan"} // over the pause level: 1h + 1m
		r.RateLimit = &claude.RateLimitInfo{Status: "allowed", Windows: map[string]claude.Window{
			"five_hour": {Utilization: 0.7, ResetsAt: now.Add(time.Hour).Unix()},
		}}
		return r
	}
	v.advance(t, state.PlanApproval)
	ws, err := v.e.Store.Waits("SA-1")
	if err != nil || len(ws) != 2 {
		t.Fatalf("waits: %+v %v, want the limit hit and the pause", ws, err)
	}
	mid := start.Add(16 * time.Minute)
	if len(untils) != 2 || !untils[0].Equal(start.Add(15*time.Minute)) || !untils[1].Equal(mid.Add(time.Hour)) {
		t.Fatalf("waiting until %v", untils)
	}
	if w := v.e.Waiting("SA-1"); w != nil {
		t.Fatalf("still waiting: %+v", w)
	}
	for i, want := range []state.Wait{
		{Why: "Claude usage limit", Start: start, End: mid},
		{Why: "Claude usage limit", Start: mid, End: mid.Add(61 * time.Minute)},
	} {
		if ws[i] != want {
			t.Fatalf("wait %d: %+v, want %+v", i, ws[i], want)
		}
	}
}

func TestCurrentStep(t *testing.T) {
	v := newEnv(t, nil)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	v.e.Now = func() time.Time { return now }
	var seen []string // the current log at each OnStep, "." for none
	v.e.OnStep = func() {
		c, _ := v.e.Current("SA-1")
		seen = append(seen, strings.TrimSuffix(filepath.Base(c.LogPath), ".jsonl"))
	}
	slept := 0
	v.e.Sleep = func(context.Context, time.Duration) error {
		slept++
		if c, ok := v.e.Current("SA-1"); ok {
			t.Errorf("current while waiting for usage: %+v", c)
		}
		return nil
	}
	check := func(st claude.Step, step string) {
		t.Helper()
		want := Current{Step: step, LogPath: st.LogPath, Dir: st.Dir, Start: now}
		if c, ok := v.e.Current("SA-1"); !ok || c != want || c.Dir == "" {
			t.Errorf("current = %+v %v, want %+v", c, ok, want)
		}
		os.WriteFile(st.LogPath, nil, 0o644) // as the real one: the next run gets a new name
	}
	v.fc.byStep["plan"] = func(st claude.Step, n int) *claude.Result {
		check(st, "plan")
		if n == 1 {
			return &claude.Result{IsError: true, Text: "You've hit your limit"}
		}
		return &claude.Result{Text: "plan"}
	}
	v.fc.byStep["plan_review"] = func(st claude.Step, _ int) *claude.Result {
		check(st, "plan_review")
		return approve()
	}
	v.advance(t, state.PlanApproval)
	if c, ok := v.e.Current("SA-1"); ok || slept != 1 {
		t.Fatalf("at the gate: %+v, slept %d times", c, slept)
	}
	if got := strings.Join(seen, " "); got != "01-plan . 02-plan . 03-plan_review ." {
		t.Fatalf("OnStep: %s", got)
	}
}

func TestInterruptedWaitIsClosed(t *testing.T) {
	v := newEnv(t, nil)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	v.e.Now = func() time.Time { return now }
	v.e.Sleep = func(context.Context, time.Duration) error {
		now = now.Add(5 * time.Minute)
		return context.Canceled
	}
	v.fc.byStep["plan"] = func(claude.Step, int) *claude.Result {
		return &claude.Result{IsError: true, Text: "You've hit your limit"}
	}
	if _, err := v.e.Advance(context.Background(), v.t); err == nil {
		t.Fatal("want the sleep's error")
	}
	ws, _ := v.e.Store.Waits("SA-1")
	if len(ws) != 1 || ws[0].End.Sub(ws[0].Start) != 5*time.Minute {
		t.Fatalf("waits: %+v", ws)
	}
}

func TestCancelledSlotWaitEnds(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Now, v.e.Slots = time.Now, []Limiter{NewLimiter(1)}
	if err := v.e.acquire(context.Background(), "SA-0"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := v.e.acquire(ctx, "SA-1"); err == nil {
		t.Fatal("want the ctx error")
	}
	if w := v.e.Waiting("SA-1"); w != nil {
		t.Fatalf("still waiting: %+v", w)
	}
}

func TestSlotWaitIsSaved(t *testing.T) {
	v := newEnv(t, nil)
	slot := NewLimiter(1)
	v.e.Slots = []Limiter{slot}
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var offset atomic.Int64
	v.e.Now = func() time.Time { return start.Add(time.Duration(offset.Load())) }
	if err := slot.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The store signals the start and the end of the wait themselves, not just
	// the changes after them.
	var started, ended, endedInTime atomic.Bool
	v.e.Store.OnChange = func() {
		if ws, _ := v.e.Store.Waits("SA-1"); len(ws) > 0 {
			started.Store(true)
			ended.Store(!ws[0].End.IsZero())
		}
	}
	v.fc.byStep["plan"] = func(claude.Step, int) *claude.Result {
		endedInTime.Store(ended.Load())
		return &claude.Result{Text: "plan"}
	}
	done := make(chan error, 1)
	go func() {
		_, err := v.e.Advance(context.Background(), v.t)
		done <- err
	}()

	for deadline := time.Now().Add(10 * time.Second); !started.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no wait signalled while the slot is taken")
		}
	}
	ws, _ := v.e.Store.Waits("SA-1")
	if ws[0].Why != "for a free slot" || !ws[0].End.IsZero() {
		t.Fatalf("want an open wait, got %+v", ws[0])
	}
	if w := v.e.Waiting("SA-1"); w == nil || !w.Until.IsZero() {
		t.Fatalf("waiting: %+v, want one for a slot", w)
	}
	offset.Store(int64(10 * time.Minute))
	slot.release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !endedInTime.Load() {
		t.Fatal("the end of the wait was not signalled")
	}
	if w := v.e.Waiting("SA-1"); w != nil {
		t.Fatalf("still waiting: %+v", w)
	}
	ws, _ = v.e.Store.Waits("SA-1") // the review got its slot at once: nothing saved
	if len(ws) != 1 || ws[0].End.Sub(ws[0].Start) != 10*time.Minute {
		t.Fatalf("waits: %+v", ws)
	}
}

func TestCommitSubject(t *testing.T) {
	tk := &task.Task{ID: "CT-1738", Title: "Security"}
	if got := CommitSubject("{id} - {title} - {summary}", tk, " Added rate limit. "); got != "CT-1738 - Security - Added rate limit" {
		t.Fatalf("got %q", got)
	}
}

func TestDependencies(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	blocker := &task.Task{ID: "SA-0", Title: "Base", Repo: "app", Body: "Do the base."}
	v.t.DependsOn = []string{"SA-0"}
	tasks := map[string]*task.Task{"SA-0": blocker, "SA-1": v.t}
	v.e.Lookup = func(id string) *task.Task { return tasks[id] }

	// The blocker's plan isn't approved yet: SA-1 must not even start.
	v.advance(t, state.New)
	if len(v.fc.calls) != 0 {
		t.Fatalf("nothing should run yet")
	}

	// Blocker's plan approved (it waits on nothing): SA-1 plans, with the blocker plan as context.
	b, _ := v.e.Store.Get("SA-0")
	b.State, b.PlanVersion = state.PlanApproved, 1
	v.e.Store.Put(b)
	os.MkdirAll(v.e.taskDir("plans", "SA-0"), 0o755)
	os.WriteFile(v.e.planPath("SA-0"), []byte("BLOCKER PLAN"), 0o644)
	s := v.advance(t, state.PlanApproved)
	if !strings.Contains(v.fc.calls[0].Prompt, "BLOCKER PLAN") || s.BlockerPlans["SA-0"] != 1 {
		t.Fatalf("plan prompt should carry the blocker plan; snapshot %v", s.BlockerPlans)
	}
	if v.fc.count["code"] != 0 {
		t.Fatalf("must not code before the blocker merges")
	}

	// Blocker merged: SA-1 codes and finishes.
	b.State = state.Done
	v.e.Store.Put(b)
	v.advance(t, state.Done)
}

// The planner is told what a human blocker did: it may not be in the repo.
func TestHumanBlockerReachesThePlan(t *testing.T) {
	v := newEnv(t, nil)
	human := &task.Task{ID: "H-1", Title: "Apply", Human: true, Body: "Apply the migration to the database."}
	v.t.DependsOn = []string{"H-1"}
	tasks := map[string]*task.Task{"H-1": human, "SA-1": v.t}
	v.e.Lookup = func(id string) *task.Task { return tasks[id] }

	hv := &env{e: v.e, t: human, fc: v.fc, host: v.host}
	hv.advance(t, state.Human)
	hv.advance(t, state.Human) // still waiting for me
	v.advance(t, state.New)
	if len(v.fc.calls) != 0 {
		t.Fatalf("nothing should run before the human task is done")
	}
	hv.decide(state.Human, true, "")
	hv.advance(t, state.Done)
	v.advance(t, state.PlanApproval)
	if !strings.Contains(v.fc.calls[0].Prompt, "Apply the migration to the database.") {
		t.Fatalf("plan prompt should say what the human did:\n%s", v.fc.calls[0].Prompt)
	}
}

// An AI task that was already planned can't quietly become a human task: the
// AI would go on and do the human's instructions.
func TestHumanAfterAIStarted(t *testing.T) {
	v := newEnv(t, nil)
	v.advance(t, state.PlanApproval)
	n := len(v.fc.calls)
	v.t.Human = true
	v.decide(state.PlanApproval, true, "")
	s := v.advance(t, state.NeedsMe)
	if len(v.fc.calls) != n || !strings.Contains(s.Reason, "human: true") {
		t.Fatalf("calls %d → %d, reason %q", n, len(v.fc.calls), s.Reason)
	}
}

func TestUnknownDependency(t *testing.T) {
	v := newEnv(t, nil)
	v.t.DependsOn = []string{"NOPE"}
	v.e.Lookup = func(id string) *task.Task { return nil }
	s := v.advance(t, state.NeedsMe)
	if !strings.Contains(s.Reason, "unknown task NOPE") {
		t.Fatalf("reason: %s", s.Reason)
	}
}

func TestUnsupportedHostGoesToMe(t *testing.T) {
	for _, c := range []struct{ origin, from, want string }{
		{"https://bitbucket.org/me/repo.git", state.New, "bitbucket is not supported yet"},
		{"git@work-github:me/repo.git", state.New, `unknown code host "work-github"`},
		{"https://bitbucket.org/me/repo.git", state.Planning, "bitbucket is not supported yet"}, // a re-plan skips setup
	} {
		v := newEnv(t, nil)
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull) // no insteadOf rewrites
		v.e.Proj.Repos["app"] = config.Repo{}
		repo := v.e.repoDir(v.t)
		if _, err := git.Run(repo, "remote", "set-url", "origin", c.origin); err != nil {
			t.Fatal(err)
		}
		s, err := v.e.Store.Get(v.t.ID)
		if err != nil {
			t.Fatal(err)
		}
		s.State, s.Worktree = c.from, repo
		if err := v.e.Store.Put(s); err != nil {
			t.Fatal(err)
		}
		s = v.advance(t, state.NeedsMe)
		if s.StuckFrom != c.from || !strings.Contains(s.Reason, "repo app: "+c.want) {
			t.Fatalf("%s: from %s, reason %q", c.origin, s.StuckFrom, s.Reason)
		}
		if len(v.fc.calls) != 0 {
			t.Fatalf("%s: no AI step should run, got %d", c.origin, len(v.fc.calls))
		}
	}
}

// pushToMain commits a change to the origin main from a separate clone.
func pushToMain(t *testing.T, v *env, file, content string) {
	t.Helper()
	repo := v.e.repoDir(v.t)
	other := filepath.Join(t.TempDir(), "other")
	origin, _ := git.Run(repo, "remote", "get-url", "origin")
	for _, args := range [][]string{{"clone", "-q", origin, other}} {
		if _, err := git.Run(t.TempDir(), args...); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(other, file), []byte(content), 0o644)
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "other task"}, {"push", "-q", "origin", "main"}} {
		if _, err := git.Run(other, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCleanCatchUpKeepsApproval(t *testing.T) {
	v := newEnv(t, []string{"test -f other.go"})
	v.e.Proj.Approvals.Plan = "auto"
	v.fc.byStep["code"] = func(st claude.Step, n int) *claude.Result {
		os.WriteFile(filepath.Join(st.Dir, "feature.go"), []byte("package main\n"), 0o644)
		os.WriteFile(filepath.Join(st.Dir, "other.go"), []byte("package main\n"), 0o644)
		return &claude.Result{Text: "done"}
	}
	v.advance(t, state.CodeApproval)
	pushToMain(t, v, "unrelated.txt", "x\n")
	v.decide(state.CodeApproval, true, "")
	v.advance(t, state.Done)
	if v.fc.count["code_review"] != 1 || v.fc.count["resolve"] != 0 {
		t.Fatalf("clean catch-up must not re-review or resolve: %v", v.fc.count)
	}
}

// smc can die after main was merged into the branch and before the checks ran:
// the restart must not merge the PR without them.
func TestCatchUpChecksSurviveRestart(t *testing.T) {
	v := newEnv(t, []string{"test ! -f breaks.txt"})
	v.e.Proj.Approvals.Plan = "auto"
	v.advance(t, state.CodeApproval)
	pushToMain(t, v, "breaks.txt", "x\n")

	// I approved, and smc died where the catch-up had just merged main in.
	s, _ := v.e.Store.Get(v.t.ID)
	s.State = state.Merging
	if err := v.e.catchUpForTest(s); err != nil {
		t.Fatal(err)
	}
	saved, _ := v.e.Store.Get(v.t.ID)
	if up, _ := git.IsAncestor(saved.Worktree, "main"); !up || !saved.CatchUpChecks {
		t.Fatalf("after the crash: up to date %v, checks owed %v", up, saved.CatchUpChecks)
	}

	got := v.advance(t, state.NeedsMe)
	if v.host.merged != 0 || !strings.HasPrefix(got.Reason, "checks failed") || got.CatchUpChecks {
		t.Fatalf("merged %d times, reason %q, checks still owed %v", v.host.merged, got.Reason, got.CatchUpChecks)
	}
}

// catchUpForTest does the part of a catch-up that is done when smc dies right
// after merging main into the branch: the marker is saved, nothing else is.
func (e *Engine) catchUpForTest(s *state.Task) error {
	if err := git.Fetch(s.Worktree); err != nil {
		return err
	}
	s.CatchUpChecks = true
	if err := e.Store.Put(s); err != nil {
		return err
	}
	_, err := git.MergeBase(s.Worktree, e.Proj.BaseBranch)
	return err
}

func TestConflictResolvedNeedsApprovalAgain(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan = "auto"
	v.e.Proj.Retries.Conflicts = 1
	v.advance(t, state.CodeApproval)
	pushToMain(t, v, "feature.go", "package main\n// theirs\n")
	v.fc.byStep["resolve"] = func(st claude.Step, n int) *claude.Result {
		if st.Resume != "code-session" {
			t.Errorf("resolve should resume the code session")
		}
		return resolveBoth(st, n)
	}
	v.decide(state.CodeApproval, true, "")
	s := v.advance(t, state.CodeApproval) // back to me after AI resolution
	if v.fc.count["resolve"] != 1 || v.fc.count["code_review"] != 2 || s.ConflictTries != 1 {
		t.Fatalf("counts %v tries %d", v.fc.count, s.ConflictTries)
	}
	// My approval resets the count, so the limit of 1 allows another one.
	pushToMain(t, v, "feature.go", "package main\n// theirs 2\n")
	v.decide(state.CodeApproval, true, "")
	s = v.advance(t, state.CodeApproval)
	if v.fc.count["resolve"] != 2 || v.fc.count["code_review"] != 3 || s.ConflictTries != 1 {
		t.Fatalf("counts %v tries %d", v.fc.count, s.ConflictTries)
	}
	v.decide(state.CodeApproval, true, "")
	v.advance(t, state.Done)
}

// resolveBoth is a resolve step that works. Each run writes something else.
func resolveBoth(st claude.Step, n int) *claude.Result {
	os.WriteFile(filepath.Join(st.Dir, "feature.go"), fmt.Appendf(nil, "package main\n// both %d\n", n), 0o644)
	return &claude.Result{Text: "resolved"}
}

// autoConflicts approves everything automatically. Main gets a conflicting
// change during each of the first n code reviews, and the AI resolves them.
func (v *env) autoConflicts(t *testing.T, n int) {
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	v.fc.byStep["code_review"] = func(_ claude.Step, i int) *claude.Result {
		if i <= n {
			pushToMain(t, v, "feature.go", fmt.Sprintf("package main\n// theirs %d\n", i))
		}
		return approve()
	}
	v.fc.byStep["resolve"] = resolveBoth
}

// prompts returns the prompt of every run of the step.
func (v *env) prompts(step string) []string {
	var out []string
	for _, c := range v.fc.calls {
		if strings.HasSuffix(c.LogPath, "-"+step+".jsonl") {
			out = append(out, c.Prompt)
		}
	}
	return out
}

// retry does what the scheduler's Retry does: this package can't import it.
func (v *env) retry(t *testing.T, hint string) {
	t.Helper()
	s, err := v.e.Store.Get(v.t.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.State, s.Reason, s.CodeRounds, s.ConflictTries = s.StuckFrom, "", 0, 0
	s.Feedback, s.FeedbackFromHuman = hint, true
	if err := v.e.Store.Put(s); err != nil {
		t.Fatal(err)
	}
}

// retriedMerge brings the task to its merge, as after a retry with a hint.
func (v *env) retriedMerge(t *testing.T, hint string) {
	t.Helper()
	v.e.Proj.Approvals.Plan = "auto"
	s := v.advance(t, state.CodeApproval)
	v.e.Proj.Approvals.Code = "auto"
	s.StuckFrom = state.Merging
	if err := v.e.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	v.retry(t, hint)
}

func TestConflictsResolvedUpToLimit(t *testing.T) {
	v := newEnv(t, nil)
	v.autoConflicts(t, 3)
	s := v.advance(t, state.Done)
	if v.fc.count["resolve"] != 3 || v.fc.count["code_review"] != 4 || s.ConflictTries != 3 {
		t.Fatalf("counts %v tries %d", v.fc.count, s.ConflictTries)
	}
}

func TestConflictLimitGoesToMe(t *testing.T) {
	for _, limit := range []int{3, 1} { // the default and a custom one
		v := newEnv(t, nil)
		if limit != 3 {
			v.e.Proj.Retries.Conflicts = limit
		}
		v.autoConflicts(t, limit+1)
		s := v.advance(t, state.NeedsMe)
		if s.StuckFrom != state.Merging || v.fc.count["resolve"] != limit {
			t.Fatalf("limit %d: from %s, counts %v", limit, s.StuckFrom, v.fc.count)
		}
		for _, want := range []string{"feature.go", fmt.Sprintf("all %d conflict tries", limit), "retries.conflicts"} {
			if !strings.Contains(s.Reason, want) {
				t.Errorf("limit %d: no %q in %q", limit, want, s.Reason)
			}
		}
		if git.MergeInProgress(s.Worktree) {
			t.Errorf("limit %d: the merge should be aborted", limit)
		}
	}
}

func TestRetryAfterConflictLimit(t *testing.T) {
	const hint = "keep both flags"
	v := newEnv(t, nil)
	v.autoConflicts(t, 4)
	v.advance(t, state.NeedsMe)
	v.fc.byStep["code_review"] = func(_ claude.Step, n int) *claude.Result {
		switch n {
		case 5: // right after the retried resolve
			return decline("rename x")
		case 6:
			pushToMain(t, v, "feature.go", "package main\n// theirs again\n")
		}
		return approve()
	}
	v.retry(t, hint)
	s := v.advance(t, state.Done)
	resolves, codes := v.prompts("resolve"), v.prompts("code")
	if len(resolves) != 5 || len(codes) != 2 || s.ConflictTries != 2 {
		t.Fatalf("counts %v tries %d", v.fc.count, s.ConflictTries)
	}
	if p := resolves[3]; !strings.HasPrefix(p, humanOverride) || !strings.Contains(p, hint) || !strings.Contains(p, "Do not run git commands") {
		t.Errorf("the resolve after the retry should have the hint:\n%s", p)
	}
	if !strings.Contains(codes[1], "rename x") {
		t.Errorf("fix prompt:\n%s", codes[1])
	}
	for _, p := range []string{resolves[0], codes[1], resolves[4]} {
		if strings.Contains(p, hint) || strings.Contains(p, humanOverride) {
			t.Errorf("the hint should be used once:\n%s", p)
		}
	}
}

func TestHintDroppedWhenConflictIsGone(t *testing.T) {
	const hint = "keep both flags"
	for _, tt := range []struct {
		name, push string // push: a file that main gets
		codes      int
	}{
		{"up to date", "", 1},
		{"clean catch-up", "unrelated.txt", 1},
		{"clean catch-up, checks fail", "broken.txt", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := newEnv(t, []string{"test ! -f broken.txt || grep -q v2 feature.go"})
			v.retriedMerge(t, hint)
			if tt.push != "" {
				pushToMain(t, v, tt.push, "x\n")
			}
			s := v.advance(t, state.Done)
			codes := v.prompts("code")
			if v.fc.count["resolve"] != 0 || len(codes) != tt.codes || s.Feedback != "" {
				t.Fatalf("counts %v, feedback %q", v.fc.count, s.Feedback)
			}
			if tt.codes == 2 && (!strings.Contains(codes[1], "Check failed") || strings.Contains(codes[1], hint)) {
				t.Fatalf("fix prompt:\n%s", codes[1])
			}
		})
	}
}

func TestInterruptedResolveKeepsHint(t *testing.T) {
	const hint = "keep both flags"
	v := newEnv(t, nil)
	v.retriedMerge(t, hint)
	pushToMain(t, v, "feature.go", "package main\n// theirs\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v.fc.byStep["resolve"] = func(st claude.Step, n int) *claude.Result {
		if n == 1 {
			cancel()
		}
		return resolveBoth(st, n)
	}
	if _, err := v.e.Advance(ctx, v.t); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the ctx error", err)
	}
	s, err := v.e.Store.Get(v.t.ID)
	if err != nil || s.State != state.Merging || s.ConflictTries != 0 || s.Feedback != hint {
		t.Fatalf("saved %+v %v", s, err)
	}
	s = v.advance(t, state.Done)
	if p := v.prompts("resolve"); len(p) != 2 || !strings.Contains(p[1], hint) || s.ConflictTries != 1 {
		t.Fatalf("tries %d, resolve prompts %q", s.ConflictTries, p)
	}
}

func TestHintUsedWhenMarkersAreLeft(t *testing.T) {
	v := newEnv(t, nil)
	v.retriedMerge(t, "keep both flags")
	pushToMain(t, v, "feature.go", "package main\n// theirs\n")
	v.fc.byStep["resolve"] = func(claude.Step, int) *claude.Result { return &claude.Result{Text: "gave up"} }
	s := v.advance(t, state.NeedsMe)
	if !strings.Contains(s.Reason, "conflict markers left") || s.Feedback != "" || s.ConflictTries != 0 {
		t.Fatalf("got %+v", s)
	}
}

func TestConflictLeftOverGoesToMe(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	v.e.Proj.Repos["app"] = config.Repo{Host: "github"}
	// Someone conflicts before the merge: push to main during the review.
	pushed := false
	v.fc.byStep["code_review"] = func(claude.Step, int) *claude.Result {
		if !pushed {
			pushed = true
			pushToMain(t, v, "feature.go", "package main\n// theirs\n")
		}
		return approve()
	}
	v.fc.byStep["resolve"] = func(claude.Step, int) *claude.Result { return &claude.Result{Text: "gave up"} }
	s := v.advance(t, state.NeedsMe)
	if !strings.Contains(s.Reason, "conflict markers left") {
		t.Fatalf("reason: %s", s.Reason)
	}
	if out, _ := git.Run(s.Worktree, "status", "--porcelain"); strings.Contains(out, "UU") {
		t.Fatalf("merge should be aborted, status: %s", out)
	}
}

func TestSlotsLimitConcurrency(t *testing.T) {
	l := NewLimiter(1)
	ctx, cancel := context.WithCancel(context.Background())
	if err := l.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := l.acquire(ctx); err == nil {
		t.Fatal("second acquire should block until cancelled")
	}
	l.release()
	if l.InUse() != 0 {
		t.Fatal("slot should be free")
	}
}

func TestRestartAfterMergeFinishes(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	// Merge goes through on GitHub, but we "crash" before saving Done.
	v.advance(t, state.Done)
	s, _ := v.e.Store.Get("SA-1")
	s.State = state.Merging
	v.e.Store.Put(s)
	before := v.host.merged
	s = v.advance(t, state.Done)
	if v.host.merged != before {
		t.Fatalf("must not merge twice")
	}
}

func TestMergedByHandFinishes(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
	v.fc.byStep["commit_message"] = func(claude.Step, int) *claude.Result {
		v.host.byHand = true
		return structured(map[string]string{"summary": "Added the flag."})
	}
	s := v.advance(t, state.Done)
	if v.host.merged != 0 {
		t.Fatal("must not merge a merged PR")
	}
	if _, err := os.Stat(s.Worktree); !os.IsNotExist(err) {
		t.Fatal("worktree should be removed")
	}
}

func TestUnreadablePRIsNotPushedTo(t *testing.T) {
	v := newEnv(t, nil)
	v.e.Proj.Approvals.Plan = "auto"
	v.advance(t, state.CodeApproval)
	pushToMain(t, v, "unrelated.txt", "x\n") // would be merged in and pushed
	repo := v.e.repoDir(v.t)
	before, err := git.Run(repo, "ls-remote", "origin", "refs/heads/smc/SA-1")
	if err != nil || before == "" {
		t.Fatalf("branch on origin: %q %v", before, err)
	}
	v.host.mergeableErr = errors.New("no network")
	v.decide(state.CodeApproval, true, "")
	s := v.advance(t, state.NeedsMe)
	if s.StuckFrom != state.Merging || !strings.Contains(s.Reason, "check PR: no network") {
		t.Fatalf("from %s, reason %q", s.StuckFrom, s.Reason)
	}
	if after, _ := git.Run(repo, "ls-remote", "origin", "refs/heads/smc/SA-1"); after != before {
		t.Fatalf("pushed: %s → %s", before, after)
	}
}

func TestHumanPlanFeedbackOverridesFormat(t *testing.T) {
	v := newEnv(t, nil)
	v.advance(t, state.PlanApproval)
	v.decide(state.PlanApproval, false, "Make the plan 5 lines long.")
	v.advance(t, state.PlanApproval)
	var fix, review claude.Step
	for _, c := range v.fc.calls {
		if strings.HasSuffix(c.LogPath, "-plan.jsonl") && c.Resume != "" {
			fix = c
		}
		if strings.HasSuffix(c.LogPath, "-plan_review.jsonl") {
			review = c
		}
	}
	if !strings.Contains(fix.Prompt, "override the format") || !strings.Contains(fix.Prompt, "5 lines") || strings.Contains(fix.Prompt, "same format") {
		t.Fatalf("fix prompt must put the human first:\n%s", fix.Prompt)
	}
	if !strings.Contains(review.Prompt, "Instructions from the human") || !strings.Contains(review.Prompt, "5 lines") {
		t.Fatalf("the reviewer must see the human's instructions:\n%s", review.Prompt)
	}
}

func TestCommitSummaryMustBeShort(t *testing.T) {
	report := "SA-1 not implemented in this session. Blocked: the Bash tool is disabled here, so I could not read the worktree or run the checks."
	for name, bad := range map[string]string{"report": report, "two lines": "Added the flag\nand more"} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t, nil)
			v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
			v.fc.byStep["commit_message"] = func(claude.Step, int) *claude.Result {
				return structured(map[string]string{"summary": bad})
			}
			s := v.advance(t, state.NeedsMe)
			if v.host.merged != 0 || v.fc.count["commit_message"] != 2 || !strings.Contains(s.Reason, "summary") {
				t.Fatalf("merged %d, asked %d, note %q", v.host.merged, v.fc.count["commit_message"], s.Reason)
			}
		})
	}
	t.Run("second answer is used", func(t *testing.T) {
		v := newEnv(t, nil)
		v.e.Proj.Approvals.Plan, v.e.Proj.Approvals.Code = "auto", "auto"
		v.fc.byStep["commit_message"] = func(st claude.Step, n int) *claude.Result {
			if n == 1 {
				return structured(map[string]string{"summary": report})
			}
			// The second ask says what was wrong, or the same answer comes back.
			if !strings.Contains(st.Prompt, "not usable") {
				t.Errorf("second ask should say the first answer was not usable:\n%s", st.Prompt)
			}
			return structured(map[string]string{"summary": "Added the flag"})
		}
		v.advance(t, state.Done)
		if v.host.merged != 1 || v.host.subject != "SA-1 - CLI - Added the flag" {
			t.Fatalf("merged %d as %q", v.host.merged, v.host.subject)
		}
	})
}
