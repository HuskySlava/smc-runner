// Package pipeline moves one task through plan → review → approve → code →
// checks → PR → review → approve → merge. Every transition is saved, so a
// killed run picks up where it stopped.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/github"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
	"smc-runner/prompts"
)

// Claude runs one AI step.
type Claude interface {
	Run(ctx context.Context, s claude.Step) (*claude.Result, error)
}

type Engine struct {
	Proj         *config.Project
	Store        *state.Store
	Claude       Claude
	Host         github.Host
	Out          io.Writer // progress lines
	UsagePauseAt float64   // pause new steps at this utilization (0..1)

	// Overridable in tests.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error

	rate *claude.RateLimitInfo // last usage seen
}

const verdictSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","decline"]},"summary":{"type":"string"},"comments":{"type":"array","items":{"type":"string"}}},"required":["verdict","summary","comments"]}`

const summarySchema = `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`

type verdict struct {
	Verdict  string   `json:"verdict"`
	Summary  string   `json:"summary"`
	Comments []string `json:"comments"`
}

// errStuck marks a failure that should hand the task to me, not crash.
type errStuck struct{ reason string }

func (e errStuck) Error() string { return e.reason }

func stuck(format string, a ...any) error { return errStuck{fmt.Sprintf(format, a...)} }

// Advance runs the task until it waits for me, needs me, or is done, and
// returns its state. An error means the tool itself failed (store, ctx).
func (e *Engine) Advance(ctx context.Context, t *task.Task) (*state.Task, error) {
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Sleep == nil {
		e.Sleep = sleepCtx
	}
	s, err := e.Store.Get(t.ID)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return s, err
		}
		before := s.State
		waiting, err := e.step(ctx, t, s)
		var st errStuck
		switch {
		case errors.As(err, &st):
			s.StuckFrom, s.State, s.Reason = s.State, state.NeedsMe, st.reason
		case err != nil:
			return s, err
		}
		if err := e.Store.Put(s); err != nil {
			return s, err
		}
		if s.State != before {
			detail := s.State
			if s.State == state.NeedsMe {
				detail += ": " + s.Reason
			}
			e.Store.Event(t.ID, "state", detail)
			e.say("%s: %s → %s", t.ID, before, detail)
		}
		if waiting {
			return s, nil
		}
		switch s.State {
		case state.Done, state.NeedsMe, state.Cancelled:
			return s, nil
		}
	}
}

// step does one state's work and moves s on. waiting is true at a gate
// with no decision yet.
func (e *Engine) step(ctx context.Context, t *task.Task, s *state.Task) (waiting bool, err error) {
	switch s.State {
	case state.New:
		return false, e.setup(t, s)
	case state.Planning:
		return false, e.plan(ctx, t, s)
	case state.PlanReview:
		return false, e.planReview(ctx, t, s)
	case state.PlanApproval:
		return e.planApproval(s)
	case state.Coding:
		return false, e.code(ctx, t, s)
	case state.Checks:
		return false, e.checks(t, s)
	case state.CodeReview:
		return false, e.codeReview(ctx, t, s)
	case state.CodeApproval:
		return e.codeApproval(s)
	case state.Merging:
		return false, e.merge(ctx, t, s)
	}
	return false, nil
}

func (e *Engine) repoDir(t *task.Task) string { return filepath.Join(e.Proj.Dir, t.Repo) }

func (e *Engine) taskDir(kind, id string) string {
	return filepath.Join(config.SMCDir(e.Proj.Dir), kind, id)
}

func (e *Engine) planPath(id string) string { return filepath.Join(e.taskDir("plans", id), "plan.md") }

func (e *Engine) setup(t *task.Task, s *state.Task) error {
	repo := e.repoDir(t)
	if _, ok := e.Proj.Repos[t.Repo]; !ok {
		return stuck("repo %q is not in project.yaml", t.Repo)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		return stuck("%s is not a git repo", repo)
	}
	s.Branch = "smc/" + t.ID
	s.Worktree = filepath.Join(config.SMCDir(e.Proj.Dir), "worktrees", t.ID)
	if err := git.Fetch(repo); err != nil {
		return stuck("fetch: %v", err)
	}
	if err := git.AddWorktree(repo, s.Worktree, s.Branch, e.Proj.BaseBranch); err != nil {
		return stuck("worktree: %v", err)
	}
	s.State = state.Planning
	return nil
}

func (e *Engine) plan(ctx context.Context, t *task.Task, s *state.Task) error {
	sp, err := e.stepPrompt(config.StepPlan, "plan.md")
	if err != nil {
		return err
	}
	st := e.stepCfg(config.StepPlan, sp, s.Worktree)
	st.Tools = readOnlyTools
	if s.PlanSession != "" && s.Feedback != "" {
		cur, _ := os.ReadFile(e.planPath(t.ID))
		st.Resume = s.PlanSession
		st.Prompt = "Your plan was declined. Feedback:\n\n" + s.Feedback +
			"\n\nThe current plan file (it may include edits by a human) is:\n\n" + string(cur) +
			"\n\nWrite the full revised plan, same format."
	} else {
		st.Prompt = t.Text()
	}
	res, err := e.run(ctx, t.ID, config.StepPlan, st)
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.Text) == "" {
		return stuck("plan step returned an empty plan")
	}
	s.PlanSession = res.SessionID
	s.PlanVersion++
	dir := e.taskDir("plans", t.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("plan-v%d.md", s.PlanVersion)), []byte(res.Text), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(e.planPath(t.ID), []byte(res.Text), 0o644); err != nil {
		return err
	}
	s.Feedback = ""
	s.State = state.PlanReview
	return nil
}

func (e *Engine) planReview(ctx context.Context, t *task.Task, s *state.Task) error {
	sp, err := e.stepPrompt(config.StepPlanReview, "plan-review.md")
	if err != nil {
		return err
	}
	plan, err := os.ReadFile(e.planPath(t.ID))
	if err != nil {
		return err
	}
	st := e.stepCfg(config.StepPlanReview, sp, s.Worktree)
	st.Tools = readOnlyTools
	st.JSONSchema = verdictSchema
	st.Prompt = t.Text() + "\n\nPlan:\n\n" + string(plan)
	v, err := e.verdict(ctx, t.ID, config.StepPlanReview, st)
	if err != nil {
		return err
	}
	if v.Verdict == "approve" {
		s.PlanRounds = 0
		s.State = state.PlanApproval
		return nil
	}
	s.PlanRounds++
	s.Feedback = feedback(v)
	if s.PlanRounds >= e.Proj.Retries.PlanReview {
		s.State = state.Planning // where a retry continues
		return stuck("plan review declined %d times in a row", s.PlanRounds)
	}
	s.State = state.Planning
	return nil
}

func (e *Engine) planApproval(s *state.Task) (bool, error) {
	if e.Proj.Approvals.Plan == "auto" {
		s.State = state.Coding
		return false, nil
	}
	d, err := e.Store.TakeDecision(s.ID, state.PlanApproval)
	if err != nil || d == nil {
		return d == nil && err == nil, err
	}
	if d.Approve {
		s.State = state.Coding
		return false, nil
	}
	s.Feedback = d.Message
	if s.Feedback == "" {
		s.Feedback = "(No message. A human edited the plan file or wants it reconsidered.)"
	}
	s.PlanRounds = 0
	s.State = state.Planning
	return false, nil
}

func (e *Engine) code(ctx context.Context, t *task.Task, s *state.Task) error {
	sp, err := e.stepPrompt(config.StepCode, "code.md")
	if err != nil {
		return err
	}
	st := e.stepCfg(config.StepCode, sp, s.Worktree)
	st.Tools = []string{"Read", "Edit", "Write", "Grep", "Glob", "Bash"}
	st.PermissionMode = "acceptEdits" // edits only inside the worktree; anything else is denied
	st.AllowedTools = append(bashRules(e.Proj.Repos[t.Repo].Checks), st.AllowedTools...)
	st.AllowedTools = append(st.AllowedTools, "Bash(git status)", "Bash(git diff *)", "Bash(git log *)")
	if s.CodeSession != "" && s.Feedback != "" {
		st.Resume = s.CodeSession
		st.Prompt = "Fix the following, then stop:\n\n" + s.Feedback
	} else {
		plan, err := os.ReadFile(e.planPath(t.ID))
		if err != nil {
			return err
		}
		st.Prompt = t.Text() + "\n\nApproved plan:\n\n" + string(plan) + checksNote(e.Proj.Repos[t.Repo].Checks)
	}
	res, err := e.run(ctx, t.ID, config.StepCode, st)
	if err != nil {
		return err
	}
	s.CodeSession = res.SessionID
	changed, err := git.CommitAll(s.Worktree, fmt.Sprintf("%s wip", t.ID))
	if err != nil {
		return stuck("commit: %v", err)
	}
	ahead, err := git.AheadOf(s.Worktree, e.Proj.BaseBranch)
	if err != nil {
		return stuck("git: %v", err)
	}
	if !changed && ahead == 0 {
		return stuck("code step made no changes")
	}
	s.Feedback = ""
	s.State = state.Checks
	return nil
}

func (e *Engine) checks(t *task.Task, s *state.Task) error {
	for _, c := range e.Proj.Repos[t.Repo].Checks {
		out, err := e.runCheck(t.ID, s.Worktree, c)
		if err == nil {
			continue
		}
		s.CodeRounds++
		s.Feedback = fmt.Sprintf("Check failed: `%s`\n\n```\n%s\n```", c, tailLines(out, 150))
		s.State = state.Coding
		if s.CodeRounds >= e.Proj.Retries.CodeFix {
			return stuck("checks failed (%s), %d fix rounds in a row", c, s.CodeRounds)
		}
		return nil
	}
	if err := git.Push(s.Worktree, s.Branch); err != nil {
		return stuck("push: %v", err)
	}
	if s.PRNumber == 0 {
		plan, _ := os.ReadFile(e.planPath(t.ID))
		n, url, draft, err := e.Host.CreateDraftPR(s.Worktree, e.Proj.BaseBranch, s.Branch,
			t.ID+" - "+t.Title, "Plan:\n\n"+string(plan))
		if err != nil {
			return stuck("create PR: %v", err)
		}
		s.PRNumber, s.PRURL = n, url
		if !draft {
			s.ReadyAt = e.Now() // drafts not available: it's ready from the start
		}
		e.say("%s: PR %s", t.ID, url)
	}
	s.State = state.CodeReview
	return nil
}

func (e *Engine) codeReview(ctx context.Context, t *task.Task, s *state.Task) error {
	sp, err := e.stepPrompt(config.StepCodeReview, "code-review.md")
	if err != nil {
		return err
	}
	plan, _ := os.ReadFile(e.planPath(t.ID))
	st := e.stepCfg(config.StepCodeReview, sp, s.Worktree)
	st.Tools = []string{"Read", "Grep", "Glob", "Bash"}
	st.AllowedTools = append([]string{"Bash(git diff *)", "Bash(git log *)", "Bash(git show *)"}, st.AllowedTools...)
	st.JSONSchema = verdictSchema
	st.Prompt = t.Text() + "\n\nApproved plan:\n\n" + string(plan) + "\n\nBase branch: " + e.Proj.BaseBranch
	v, err := e.verdict(ctx, t.ID, config.StepCodeReview, st)
	if err != nil {
		return err
	}
	if err := e.Host.Comment(s.Worktree, s.PRNumber, reviewComment(v)); err != nil {
		return stuck("post review comment: %v", err)
	}
	if v.Verdict == "approve" {
		s.CodeRounds = 0
		if s.ReadyAt.IsZero() {
			if err := e.Host.MarkReady(s.Worktree, s.PRNumber); err != nil {
				return stuck("mark PR ready: %v", err)
			}
		}
		s.ReadyAt = e.Now()
		s.State = state.CodeApproval
		return nil
	}
	s.CodeRounds++
	s.Feedback = feedback(v)
	s.State = state.Coding
	if s.CodeRounds >= e.Proj.Retries.CodeFix {
		return stuck("code review declined, %d fix rounds in a row", s.CodeRounds)
	}
	return nil
}

func (e *Engine) codeApproval(s *state.Task) (bool, error) {
	if e.Proj.Approvals.Code == "auto" {
		s.State = state.Merging
		return false, nil
	}
	d, err := e.Store.TakeDecision(s.ID, state.CodeApproval)
	if err != nil || d == nil {
		return d == nil && err == nil, err
	}
	if d.Approve {
		s.State = state.Merging
		return false, nil
	}
	cs, err := e.Host.HumanComments(s.Worktree, s.PRNumber, s.ReadyAt)
	if err != nil {
		return false, stuck("read PR comments: %v", err)
	}
	var fb []string
	if d.Message != "" {
		fb = append(fb, d.Message)
	}
	if len(cs) > 0 {
		fb = append(fb, "PR comments:\n"+github.Format(cs))
	}
	if len(fb) == 0 {
		fb = append(fb, "(Declined with no message and no new PR comments. Re-check the change against the task.)")
	}
	s.Feedback = strings.Join(fb, "\n\n")
	s.CodeRounds = 0
	s.State = state.Coding
	return false, nil
}

func (e *Engine) merge(ctx context.Context, t *task.Task, s *state.Task) error {
	sp, err := e.stepPrompt(config.StepCommitMessage, "commit-message.md")
	if err != nil {
		return err
	}
	stat, _ := git.DiffStat(s.Worktree, e.Proj.BaseBranch)
	st := e.stepCfg(config.StepCommitMessage, sp, s.Worktree)
	st.Tools = []string{}
	st.JSONSchema = summarySchema
	st.Prompt = t.Text() + "\n\nChanged files:\n" + stat
	res, err := e.run(ctx, t.ID, config.StepCommitMessage, st)
	if err != nil {
		return err
	}
	var sum struct {
		Summary string `json:"summary"`
	}
	if err := res.Decode(&sum); err != nil || strings.TrimSpace(sum.Summary) == "" {
		return stuck("commit message step gave no summary: %v", err)
	}
	subject := CommitSubject(e.Proj.CommitFormat, t, sum.Summary)

	var status string
	for i := range 5 {
		ok, st, err := e.Host.Mergeable(s.Worktree, s.PRNumber)
		if err != nil {
			return stuck("check mergeable: %v", err)
		}
		status = st
		if ok {
			break
		}
		if !strings.Contains(st, "UNKNOWN") || i == 4 {
			return stuck("PR is not mergeable (%s)", st)
		}
		if err := e.Sleep(ctx, 3*time.Second); err != nil {
			return err
		}
	}
	if err := e.Host.SquashMerge(s.Worktree, s.PRNumber, subject, ""); err != nil {
		return stuck("merge (%s): %v", status, err)
	}
	e.say("%s: merged as %q", t.ID, subject)
	repo := e.repoDir(t)
	if err := git.DeleteRemoteBranch(repo, s.Branch); err != nil {
		e.say("%s: warning: delete remote branch: %v", t.ID, err)
	}
	if err := git.RemoveWorktree(repo, s.Worktree, s.Branch); err != nil {
		e.say("%s: warning: remove worktree: %v", t.ID, err)
	}
	git.Fetch(repo)
	s.State = state.Done
	return nil
}

// CommitSubject fills {id}, {title} and {summary}.
func CommitSubject(format string, t *task.Task, summary string) string {
	r := strings.NewReplacer("{id}", t.ID, "{title}", t.Title, "{summary}", strings.TrimSuffix(strings.TrimSpace(summary), "."))
	return r.Replace(format)
}

var readOnlyTools = []string{"Read", "Grep", "Glob"}

// stepPrompt loads the step's prompt: its configured file, else the default.
func (e *Engine) stepPrompt(step, def string) (string, error) {
	name := e.Proj.Steps[step].Prompt
	if name == "" {
		name = def
	}
	return prompts.Load(filepath.Join(config.SMCDir(e.Proj.Dir), "prompts"), name)
}

func (e *Engine) stepCfg(step, sysPrompt, dir string) claude.Step {
	c := e.Proj.Steps[step]
	return claude.Step{
		Dir:          dir,
		Model:        c.Model,
		SystemPrompt: sysPrompt,
		MaxTurns:     c.MaxTurns,
		MaxBudgetUSD: c.MaxBudgetUSD,
		AllowedTools: append([]string(nil), c.AllowedTools...),
	}
}

func (e *Engine) verdict(ctx context.Context, id, step string, st claude.Step) (verdict, error) {
	var v verdict
	res, err := e.run(ctx, id, step, st)
	if err != nil {
		return v, err
	}
	if err := res.Decode(&v); err != nil {
		return v, stuck("%s gave no verdict: %v", step, err)
	}
	if v.Verdict != "approve" && v.Verdict != "decline" {
		return v, stuck("%s gave verdict %q", step, v.Verdict)
	}
	return v, nil
}

// run runs one AI step: waits for usage room, logs, records the run, and
// retries after a usage limit reset.
func (e *Engine) run(ctx context.Context, id, step string, st claude.Step) (*claude.Result, error) {
	for {
		if err := e.waitForUsage(ctx); err != nil {
			return nil, err
		}
		logDir := e.taskDir("logs", id)
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return nil, err
		}
		n, _ := filepath.Glob(filepath.Join(logDir, "*"))
		st.LogPath = filepath.Join(logDir, fmt.Sprintf("%02d-%s.jsonl", len(n)+1, step))

		e.say("%s: %s (%s)…", id, step, st.Model)
		start := e.Now()
		res, err := e.Claude.Run(ctx, st)
		if res != nil {
			if res.RateLimit != nil {
				e.rate = res.RateLimit
			}
			e.Store.AddRun(state.Run{
				TaskID: id, Step: step, SessionID: res.SessionID, Subtype: res.Subtype, IsError: res.IsError,
				CostUSD: res.CostUSD, Turns: res.NumTurns, InputTokens: res.Usage.InputTokens,
				OutputTokens: res.Usage.OutputTokens, DurationMS: res.DurationMS, LogPath: st.LogPath, StartedAt: start,
			})
			if hit, at := res.LimitHit(); hit {
				if at.IsZero() || at.Before(e.Now()) {
					at = e.Now().Add(15 * time.Minute)
				}
				e.say("%s: usage limit hit; waiting until %s", id, at.Format("Jan 2 15:04"))
				if err := e.Sleep(ctx, at.Sub(e.Now())+time.Minute); err != nil {
					return nil, err
				}
				continue
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, stuck("%s: %v", step, err)
		}
		if res.IsError {
			return nil, stuck("%s failed (%s): %s", step, res.Subtype, truncate(res.Text, 300))
		}
		return res, nil
	}
}

// waitForUsage sleeps while any usage window is at or over the pause level.
func (e *Engine) waitForUsage(ctx context.Context) error {
	if e.rate == nil || e.UsagePauseAt <= 0 {
		return nil
	}
	var until time.Time
	for name, w := range e.rate.Windows {
		reset := time.Unix(w.ResetsAt, 0)
		if w.Utilization >= e.UsagePauseAt && reset.After(e.Now()) && reset.After(until) {
			until = reset
			e.say("usage %s at %.0f%% (pause at %.0f%%)", name, w.Utilization*100, e.UsagePauseAt*100)
		}
	}
	if until.IsZero() {
		return nil
	}
	e.say("pausing until %s", until.Format("Jan 2 15:04"))
	if err := e.Sleep(ctx, until.Sub(e.Now())+time.Minute); err != nil {
		return err
	}
	e.rate = nil // unknown again until the next step reports it
	return nil
}

func (e *Engine) say(format string, a ...any) {
	if e.Out != nil {
		fmt.Fprintf(e.Out, "%s %s\n", e.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
	}
}

func feedback(v verdict) string {
	var b strings.Builder
	b.WriteString(v.Summary + "\n")
	for _, c := range v.Comments {
		b.WriteString("\n- " + c)
	}
	return b.String()
}

func reviewComment(v verdict) string {
	icon := "✅ AI review: approve"
	if v.Verdict != "approve" {
		icon = "❌ AI review: decline"
	}
	return "**" + icon + "**\n\n" + feedback(v)
}

func bashRules(cmds []string) []string {
	var out []string
	for _, c := range cmds {
		out = append(out, "Bash("+c+")", "Bash("+c+" *)")
	}
	return out
}

func checksNote(cmds []string) string {
	if len(cmds) == 0 {
		return ""
	}
	return "\n\nChecks the tool will run after you finish (you may run them too):\n- " + strings.Join(cmds, "\n- ")
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
