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
	"sync"
	"time"
	"unicode/utf8"

	"smc-runner/internal/claude"
	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
	"smc-runner/prompts"
)

// Claude runs one AI step.
type Claude interface {
	Run(ctx context.Context, s claude.Step) (*claude.Result, error)
}

type Engine struct {
	Proj   *config.Project
	Store  *state.Store
	Claude Claude
	Hosts  codehost.Hosts
	Jira   Jira      // nil = not configured
	Out    io.Writer // progress lines
	Usage  *Usage    // shared by all projects; nil = no pausing
	Slots  []Limiter // AI steps wait for a slot in each, in order: the narrowest limit first

	// Lookup finds another task of the project (for blockers). nil = no
	// dependencies (single-task mode).
	Lookup func(id string) *task.Task

	// Overridable in tests.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error

	// OnStep, if set, is called when Claude starts or stops working on a step.
	// Set it before the first Advance. It must not block.
	OnStep func()

	defaults   sync.Once
	outMu      sync.Mutex
	mergeLocks sync.Map // repo dir → *sync.Mutex: one merge at a time per repo
	current    sync.Map // task id → Current

	waitMu  sync.Mutex
	waiting map[string]Waiting // task id → what its step waits for now
}

// Waiting is what a task's step waits for before it can go on.
type Waiting struct {
	Until time.Time // when the Claude usage limit resets; zero = waits for a free slot
}

// Current is the step Claude is working on for a task.
type Current struct {
	Step, LogPath, Dir string
	Start              time.Time
}

// Current returns the task's step if Claude is working on it right now: not
// while the task waits for usage or a slot, and not during the checks.
func (e *Engine) Current(id string) (Current, bool) {
	c, ok := e.current.Load(id)
	if !ok {
		return Current{}, false
	}
	return c.(Current), true
}

func (e *Engine) stepChanged() {
	if e.OnStep != nil {
		e.OnStep()
	}
}

// ErrPaused means the project is paused: the task stopped before its next step
// and goes on from the same state after Resume.
var ErrPaused = errors.New("the project is paused")

// pausePoll is how often a waiting task looks for a pause.
const pausePoll = time.Second

// checkPause returns ErrPaused while the project is paused. It reads the store
// each time: the pause can come from another process.
func (e *Engine) checkPause() error {
	p, err := e.Store.Paused()
	if err != nil {
		return err
	}
	if p != nil {
		return ErrPaused
	}
	return nil
}

// untilPaused returns a context for a wait, which also ends when the project
// is paused. Pass the wait's error through pausedErr, then call stop.
func (e *Engine) untilPaused(ctx context.Context, id string) (_ context.Context, stop func()) {
	if isReview(id) {
		return context.WithCancel(ctx)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		t := time.NewTicker(pausePoll)
		defer t.Stop()
		for {
			// Another error doesn't end the wait: the check before the step returns it.
			if errors.Is(e.checkPause(), ErrPaused) {
				cancel(ErrPaused)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// pausedErr returns ErrPaused if err comes from a pause that ended ctx.
func pausedErr(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), ErrPaused) {
		return ErrPaused
	}
	return err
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

// setDefaults fills in Now and Sleep, once: tasks and a review may start at
// the same time.
func (e *Engine) setDefaults() {
	e.defaults.Do(func() {
		if e.Now == nil {
			e.Now = time.Now
		}
		if e.Sleep == nil {
			e.Sleep = sleepCtx
		}
	})
}

// Advance runs the task until it waits for me, needs me, or is done, and
// returns its state. ErrPaused means the project is paused; any other error,
// that the tool itself failed (store, ctx).
func (e *Engine) Advance(ctx context.Context, t *task.Task) (*state.Task, error) {
	e.setDefaults()
	s, err := e.Store.Get(t.ID)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return s, err
		}
		// Gates too: a decision stays in the store until Resume.
		if err := e.checkPause(); err != nil {
			return s, err // saved already
		}
		before := s.State
		waiting, err := e.step(ctx, t, s)
		var st errStuck
		switch {
		case errors.As(err, &st):
			s.StuckFrom, s.State, s.Reason = s.State, state.NeedsMe, st.reason
		case errors.Is(err, ErrPaused):
			if cancelled, err := e.save(s); err != nil || cancelled {
				return s, err
			}
			return s, ErrPaused
		case err != nil:
			return s, err
		}
		if s.State != before {
			switch s.State {
			case state.PlanApproval, state.CodeApproval, state.Human, state.NeedsMe:
				s.NeedsMeAt = e.Now()
			}
		}
		if cancelled, err := e.save(s); err != nil || cancelled {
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

// save stores s. If the task was cancelled meanwhile by another process (`smc
// cancel` in a terminal while `smc serve` runs it), that wins: s becomes the
// stored task and cancelled is true.
func (e *Engine) save(s *state.Task) (cancelled bool, err error) {
	cur, err := e.Store.Get(s.ID)
	if err != nil {
		return false, err
	}
	if cur.State == state.Cancelled {
		*s = *cur
		return true, nil
	}
	return false, e.Store.Put(s)
}

// step does one state's work and moves s on. waiting is true at a gate
// with no decision yet, while blockers hold it, or while Jira is unreachable.
func (e *Engine) step(ctx context.Context, t *task.Task, s *state.Task) (waiting bool, err error) {
	done := func(b *state.Task) bool { return b.State == state.Done }
	if t.Human && aiStarted(s.State) {
		// Without this the AI would plan and code the human's instructions.
		return false, stuck("the task file now says human: true, but the AI already started on it; cancel this task and add the human task under a new id")
	}
	switch s.State {
	case state.New:
		if t.Human {
			// A human starts from finished work, not from plans.
			if ok, err := e.blockers(t, done); err != nil || !ok {
				return err == nil, err
			}
			s.State = state.Human
			return false, nil
		}
		if ok, err := e.blockers(t, (*state.Task).PlanIsApproved); err != nil || !ok {
			return err == nil, err
		}
		return false, e.setup(t, s)
	case state.Human:
		if !t.Human { // the file was changed back to an AI task
			s.State = state.New
			return false, nil
		}
		return e.humanDone(s)
	case state.Planning:
		return e.plan(ctx, t, s)
	case state.PlanReview:
		return false, e.planReview(ctx, t, s)
	case state.PlanApproval:
		return e.planApproval(s)
	case state.PlanApproved:
		if ok, err := e.blockers(t, done); err != nil || !ok {
			return err == nil, err
		}
		return false, e.startCoding(t, s)
	case state.Coding:
		return false, e.code(ctx, t, s)
	case state.Checks:
		return false, e.checks(ctx, t, s)
	case state.CodeReview:
		return false, e.codeReview(ctx, t, s)
	case state.CodeApproval:
		return e.codeApproval(t, s)
	case state.Merging:
		return false, e.merge(ctx, t, s)
	}
	return false, nil
}

// blockers reports whether every blocker of t passes ok. A missing blocker
// sends t to me.
func (e *Engine) blockers(t *task.Task, ok func(*state.Task) bool) (bool, error) {
	if e.Lookup == nil {
		return true, nil
	}
	for _, id := range t.DependsOn {
		if e.Lookup(id) == nil {
			return false, stuck("depends on unknown task %s", id)
		}
		b, err := e.Store.Get(id)
		if err != nil {
			return false, err
		}
		if !ok(b) {
			return false, nil
		}
	}
	return true, nil
}

// startCoding brings the worktree up to date with the base branch (the blockers are
// merged by now) and starts coding.
func (e *Engine) startCoding(t *task.Task, s *state.Task) error {
	if err := git.Fetch(s.Worktree); err != nil {
		return stuck("fetch: %v", err)
	}
	if files, err := git.MergeBase(s.Worktree, e.base(t)); err != nil || len(files) > 0 {
		if len(files) > 0 {
			git.AbortMerge(s.Worktree)
		}
		return stuck("update worktree to %s: %v %v", e.base(t), files, err)
	}
	s.State = state.Coding
	s.Reach(state.StageCoding)
	return nil
}

// base is the branch the task's PR targets and merges into.
func (e *Engine) base(t *task.Task) string { return e.Proj.Base(t.Repo) }

func (e *Engine) repoDir(t *task.Task) string { return filepath.Join(e.Proj.Dir, t.Repo) }

// host returns the code host of the task's repo. An unknown or unsupported
// one sends t to me.
func (e *Engine) host(t *task.Task) (codehost.Host, error) {
	name, err := codehost.Name(e.repoDir(t), e.Proj.Repos[t.Repo].Host)
	if err != nil {
		return nil, stuck("repo %s: %v", t.Repo, err)
	}
	h, err := e.Hosts.Get(name)
	if err != nil {
		return nil, stuck("repo %s: %v", t.Repo, err)
	}
	return h, nil
}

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
	if _, err := e.host(t); err != nil {
		return err
	}
	s.Branch = "smc/" + t.ID
	s.Worktree = filepath.Join(config.SMCDir(e.Proj.Dir), "worktrees", t.ID)
	if err := git.Fetch(repo); err != nil {
		return stuck("fetch: %v", err)
	}
	if err := git.AddWorktree(repo, s.Worktree, s.Branch, e.base(t)); err != nil {
		return stuck("worktree: %v", err)
	}
	s.State = state.Planning
	return nil
}

func (e *Engine) plan(ctx context.Context, t *task.Task, s *state.Task) (waiting bool, err error) {
	// First of all: this is saved also when the step gets stuck or waits
	// below, so Stale doesn't report the same change again.
	s.TaskHash, s.BlockerPlans = t.Hash, e.blockerPlans(t)
	// A re-plan waits like the first plan does: a blocker's plan that isn't
	// approved yet may change again, and each change would re-plan this task.
	if ok, err := e.blockers(t, (*state.Task).PlanIsApproved); err != nil || !ok {
		return err == nil, err
	}
	fix := s.PlanSession != "" && s.Feedback != ""
	if !fix {
		if waiting, err := e.pinJira(ctx, t, s); waiting || err != nil {
			return waiting, err
		}
	}
	// Re-plans skip setup: don't spend a plan on a host that can't be used.
	if _, err := e.host(t); err != nil {
		return false, err
	}
	sp, err := e.stepPrompt(config.StepPlan, "plan.md")
	if err != nil {
		return false, err
	}
	if ahead, err := git.AheadOf(s.Worktree, e.base(t)); err == nil && ahead == 0 {
		// Nothing of ours yet: plan against the latest main.
		if git.Fetch(s.Worktree) == nil {
			git.MergeBase(s.Worktree, e.base(t))
		}
	}
	st := e.stepCfg(config.StepPlan, sp, t, s.Worktree)
	st.Tools = readOnlyTools
	why := "First plan."
	if fix {
		cur, _ := os.ReadFile(e.planPath(t.ID))
		st.Resume = s.PlanSession
		if s.FeedbackFromHuman {
			why = "After your note: " + s.Feedback
			st.Prompt = humanOverride + "The human declined your plan and wrote:\n\n> " +
				strings.ReplaceAll(s.Feedback, "\n", "\n> ") + "\n\n" + literalPlan
		} else {
			why = "After the AI reviewer declined it: " + s.Feedback
			st.Prompt = "The AI plan reviewer declined your plan:\n\n" + s.Feedback + humanNotes(s.HumanPlanNotes) +
				"\n\nYour whole final message is saved word for word as the new plan file."
		}
		st.Prompt += "\n\nThe current plan file, for reference (the human may have edited it):\n\n" + string(cur)
	} else {
		if s.PlanVersion > 0 {
			why = "Re-planned: the task, its Jira issue or a blocker's plan changed."
		}
		st.Prompt = taskText(t, s) + e.blockerContext(t) + humanNotes(s.HumanPlanNotes)
	}
	res, err := e.run(ctx, t.ID, config.StepPlan, st)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(res.Text) == "" {
		return false, stuck("plan step returned an empty plan")
	}
	s.PlanSession = res.SessionID
	s.PlanVersion++
	dir := e.taskDir("plans", t.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("plan-v%d.md", s.PlanVersion)), []byte(res.Text), 0o644); err != nil {
		return false, err
	}
	os.WriteFile(filepath.Join(dir, fmt.Sprintf("plan-v%d.why.txt", s.PlanVersion)), []byte(why), 0o644)
	if err := os.WriteFile(e.planPath(t.ID), []byte(res.Text), 0o644); err != nil {
		return false, err
	}
	s.Feedback = ""
	s.State = state.PlanReview
	return false, nil
}

// blockerPlans snapshots the blockers' plan versions.
func (e *Engine) blockerPlans(t *task.Task) map[string]int {
	if len(t.DependsOn) == 0 {
		return nil
	}
	m := map[string]int{}
	for _, id := range t.DependsOn {
		if b, err := e.Store.Get(id); err == nil {
			m[id] = b.PlanVersion
		}
	}
	return m
}

// blockerContext gives the planner the approved plans of unmerged blockers.
func (e *Engine) blockerContext(t *task.Task) string {
	var b strings.Builder
	for _, id := range t.DependsOn {
		bs, err := e.Store.Get(id)
		if err != nil {
			continue
		}
		if bs.State == state.Done {
			// Merged: its code is already in the worktree. What a human did may
			// not be in the repo at all, so say what it was.
			if e.Lookup != nil {
				if bt := e.Lookup(id); bt != nil && bt.Human {
					fmt.Fprintf(&b, "\n\n### Blocker %s (%s)\nA human did this task and marked it done. Its instructions were:\n\n%s", id, bt.Title, bt.Body)
				}
			}
			continue
		}
		plan, err := os.ReadFile(e.planPath(id))
		if err != nil {
			continue
		}
		title := id
		if e.Lookup != nil {
			if bt := e.Lookup(id); bt != nil {
				title = id + " (" + bt.Title + ", repo " + bt.Repo + ")"
			}
		}
		fmt.Fprintf(&b, "\n\n### Blocker %s\nNot merged yet. Assume this approved plan is done before your task is coded:\n\n%s", title, plan)
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n\n## Tasks this one depends on" + b.String()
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
	st := e.stepCfg(config.StepPlanReview, sp, t, s.Worktree)
	st.Tools = readOnlyTools
	st.JSONSchema = verdictSchema
	st.Prompt = taskText(t, s) + e.blockerContext(t) + humanNotes(s.HumanPlanNotes) + "\n\nPlan:\n\n" + string(plan)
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
	s.Feedback, s.FeedbackFromHuman = feedback(v), false
	if s.PlanRounds >= e.Proj.Retries.PlanReview {
		s.State = state.Planning // where a retry continues
		// retryState in timeline.go knows this wording.
		return stuck("plan review declined %d times in a row", s.PlanRounds)
	}
	s.State = state.Planning
	return nil
}

func (e *Engine) planApproval(s *state.Task) (bool, error) {
	if e.Proj.Approvals.Plan == "auto" {
		s.State = state.PlanApproved
		return false, nil
	}
	d, err := e.Store.TakeDecision(s.ID, state.PlanApproval)
	if err != nil || d == nil {
		return d == nil && err == nil, err
	}
	if d.Approve {
		s.State = state.PlanApproved
		return false, nil
	}
	s.Feedback, s.FeedbackFromHuman = d.Message, true
	if s.Feedback == "" {
		s.Feedback = "(No message. The human edited the plan file or wants it reconsidered.)"
	} else {
		s.HumanPlanNotes = append(s.HumanPlanNotes, d.Message)
	}
	s.PlanRounds = 0
	s.State = state.Planning
	return false, nil
}

// humanDone waits until I mark the human task done.
func (e *Engine) humanDone(s *state.Task) (waiting bool, err error) {
	d, err := e.Store.TakeDecision(s.ID, state.Human)
	if err != nil || d == nil || !d.Approve {
		return err == nil, err
	}
	s.State = state.Done
	return false, nil
}

// aiStarted is true for the states only an AI task goes through.
func aiStarted(st string) bool {
	switch st {
	case state.Planning, state.PlanReview, state.PlanApproval, state.PlanApproved,
		state.Coding, state.Checks, state.CodeReview, state.CodeApproval, state.Merging:
		return true
	}
	return false
}

func (e *Engine) code(ctx context.Context, t *task.Task, s *state.Task) error {
	sp, err := e.stepPrompt(config.StepCode, "code.md")
	if err != nil {
		return err
	}
	st := e.stepCfg(config.StepCode, sp, t, s.Worktree)
	st.Tools = []string{"Read", "Edit", "Write", "Grep", "Glob", "Bash"}
	st.PermissionMode = "acceptEdits" // edits only inside the worktree; anything else is denied
	st.AllowedTools = append(bashRules(e.Proj.Repos[t.Repo].Checks), st.AllowedTools...)
	st.AllowedTools = append(st.AllowedTools, "Bash(git status)", "Bash(git diff *)", "Bash(git log *)")
	if s.CodeSession != "" && s.Feedback != "" {
		st.Resume = s.CodeSession
		if s.FeedbackFromHuman {
			st.Prompt = humanOverride + "The human reviewed your change and asks for this:\n\n" + s.Feedback + "\n\nDo it, then stop."
		} else {
			st.Prompt = "Fix the following, then stop:\n\n" + s.Feedback + humanNotes(s.HumanCodeNotes)
		}
	} else {
		plan, err := os.ReadFile(e.planPath(t.ID))
		if err != nil {
			return err
		}
		st.Prompt = taskText(t, s) + "\n\nApproved plan:\n\n" + string(plan) + checksNote(e.Proj.Repos[t.Repo].Checks)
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
	ahead, err := git.AheadOf(s.Worktree, e.base(t))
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

// runChecks runs the repo's checks. On a failure it sends the task back to
// coding with the output (or to me past the cap) and returns false. If ctx
// ends, it changes nothing and returns ctx's error.
func (e *Engine) runChecks(ctx context.Context, t *task.Task, s *state.Task) (bool, error) {
	for _, c := range e.Proj.Repos[t.Repo].Checks {
		out, err := e.runCheck(ctx, t.ID, s.Worktree, c)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		s.CodeRounds++
		s.Feedback = fmt.Sprintf("Check failed: `%s`\n\n```\n%s\n```", c, tailLines(out, 150))
		s.FeedbackFromHuman = false
		s.State = state.Coding
		if s.CodeRounds >= e.Proj.Retries.CodeFix {
			// retryState in timeline.go knows this wording.
			return false, stuck("checks failed (%s), %d fix rounds in a row", c, s.CodeRounds)
		}
		return false, nil
	}
	return true, nil
}

func (e *Engine) checks(ctx context.Context, t *task.Task, s *state.Task) error {
	if ok, err := e.runChecks(ctx, t, s); !ok || err != nil {
		return err
	}
	if err := git.Push(s.Worktree, s.Branch); err != nil {
		return stuck("push: %v", err)
	}
	if s.PRNumber == 0 {
		host, err := e.host(t)
		if err != nil {
			return err
		}
		plan, _ := os.ReadFile(e.planPath(t.ID))
		n, url, draft, err := host.CreateDraftPR(s.Worktree, e.base(t), s.Branch,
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
	host, err := e.host(t)
	if err != nil {
		return err
	}
	sp, err := e.stepPrompt(config.StepCodeReview, "code-review.md")
	if err != nil {
		return err
	}
	plan, _ := os.ReadFile(e.planPath(t.ID))
	st := e.stepCfg(config.StepCodeReview, sp, t, s.Worktree)
	st.Tools = []string{"Read", "Grep", "Glob", "Bash"}
	st.AllowedTools = append([]string{"Bash(git diff *)", "Bash(git log *)", "Bash(git show *)"}, st.AllowedTools...)
	st.JSONSchema = verdictSchema
	st.Prompt = taskText(t, s) + "\n\nApproved plan:\n\n" + string(plan) + humanNotes(s.HumanCodeNotes) + "\n\nBase branch: " + e.base(t)
	v, err := e.verdict(ctx, t.ID, config.StepCodeReview, st)
	if err != nil {
		return err
	}
	if err := host.Comment(s.Worktree, s.PRNumber, reviewComment(v)); err != nil {
		return stuck("post review comment: %v", err)
	}
	if v.Verdict == "approve" {
		s.CodeRounds = 0
		if s.ReadyAt.IsZero() {
			if err := host.MarkReady(s.Worktree, s.PRNumber); err != nil {
				return stuck("mark PR ready: %v", err)
			}
		}
		s.ReadyAt = e.Now()
		s.State = state.CodeApproval
		s.Reach(state.StageReview)
		return nil
	}
	s.CodeRounds++
	s.Feedback, s.FeedbackFromHuman = feedback(v), false
	s.State = state.Coding
	if s.CodeRounds >= e.Proj.Retries.CodeFix {
		// retryState in timeline.go knows this wording.
		return stuck("code review declined, %d fix rounds in a row", s.CodeRounds)
	}
	return nil
}

func (e *Engine) codeApproval(t *task.Task, s *state.Task) (bool, error) {
	if e.Proj.Approvals.Code == "auto" {
		s.State = state.Merging
		return false, nil
	}
	d, err := e.Store.TakeDecision(s.ID, state.CodeApproval)
	if err != nil || d == nil {
		return d == nil && err == nil, err
	}
	if d.Approve {
		s.ConflictTries = 0
		s.State = state.Merging
		return false, nil
	}
	host, err := e.host(t)
	if err != nil {
		return false, err
	}
	cs, err := host.HumanComments(s.Worktree, s.PRNumber, s.ReadyAt)
	if err != nil {
		return false, stuck("read PR comments: %v", err)
	}
	var fb []string
	if d.Message != "" {
		fb = append(fb, d.Message)
	}
	if len(cs) > 0 {
		fb = append(fb, "PR comments:\n"+codehost.Format(cs))
	}
	if len(fb) == 0 {
		fb = append(fb, "(Declined with no message and no new PR comments. Re-check the change against the task.)")
	}
	s.Feedback, s.FeedbackFromHuman = strings.Join(fb, "\n\n"), true
	s.HumanCodeNotes = append(s.HumanCodeNotes, s.Feedback)
	s.CodeRounds = 0
	s.State = state.Coding
	return false, nil
}

func (e *Engine) merge(ctx context.Context, t *task.Task, s *state.Task) error {
	host, err := e.host(t)
	if err != nil {
		return err
	}
	repo := e.repoDir(t)
	lock, _ := e.mergeLocks.LoadOrStore(repo, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	if err := e.checkPause(); err != nil { // the wait for the lock can be long
		return err
	}
	summary := s.MergeSummary
	s.MergeSummary = "" // used once; out of date after a catch-up

	// Restart after the merge went through: just finish up.
	_, status, err := host.Mergeable(repo, s.PRNumber)
	if err != nil {
		return stuck("check PR: %v", err) // it may have merged: don't push to it
	}
	if strings.HasPrefix(status, "MERGED") {
		e.say("%s: PR already merged; cleaning up", t.ID)
		e.cleanup(t, s)
		return nil
	}
	if git.MergeInProgress(s.Worktree) {
		git.AbortMerge(s.Worktree) // a resolve was interrupted; start it over
	}
	if err := git.Fetch(s.Worktree); err != nil {
		return stuck("fetch: %v", err)
	}
	upToDate, err := git.IsAncestor(s.Worktree, e.base(t))
	if err != nil {
		return stuck("git: %v", err)
	}
	if !upToDate {
		return e.catchUp(ctx, t, s)
	}
	if s.CatchUpChecks {
		// Again after a restart: the push is safe to repeat.
		if err := git.Push(s.Worktree, s.Branch); err != nil {
			return stuck("push: %v", err)
		}
		ok, err := e.runChecks(ctx, t, s)
		if ctx.Err() != nil {
			return ctx.Err() // still owed
		}
		s.CatchUpChecks = false // on a failure the full loop checks it again
		if !ok || err != nil {
			return err // back to coding (or to me) with the failure
		}
	}
	s.Feedback = "" // a hint about a conflict that is gone
	if summary == "" {
		if summary, err = e.commitSummary(ctx, t, s); err != nil {
			return err
		}
	}
	subject := CommitSubject(e.Proj.CommitFormat, t, summary)

	for i := range 5 {
		ok, st, err := host.Mergeable(repo, s.PRNumber)
		if err != nil {
			return stuck("check mergeable: %v", err)
		}
		status = st
		if ok {
			break
		}
		if strings.HasPrefix(st, "MERGED") { // by hand, in the meantime
			e.say("%s: PR already merged; cleaning up", t.ID)
			e.cleanup(t, s)
			return nil
		}
		if !strings.Contains(st, "UNKNOWN") || i == 4 {
			return stuck("PR is not mergeable (%s)", st)
		}
		if err := e.Sleep(ctx, 3*time.Second); err != nil {
			return err
		}
	}
	if err := e.checkPause(); err != nil {
		s.MergeSummary = summary
		return err
	}
	if err := host.SquashMerge(repo, s.PRNumber, subject, ""); err != nil {
		return stuck("merge (%s): %v", status, err)
	}
	e.say("%s: merged as %q", t.ID, subject)
	e.cleanup(t, s)
	return nil
}

// commitSummary runs the step that writes the {summary} of the merge commit.
func (e *Engine) commitSummary(ctx context.Context, t *task.Task, s *state.Task) (string, error) {
	sp, err := e.stepPrompt(config.StepCommitMessage, "commit-message.md")
	if err != nil {
		return "", err
	}
	stat, _ := git.DiffStat(s.Worktree, e.base(t))
	st := e.stepCfg(config.StepCommitMessage, sp, t, s.Worktree)
	st.Tools = []string{}
	st.JSONSchema = summarySchema
	// Said first: a small model given only the task tends to try to do it.
	st.Prompt = "The change below is already written, reviewed and approved. Don't do the task and don't report on it: only name the change.\n\n" +
		taskText(t, s) + "\n\nChanged files:\n" + stat
	// One more try: the summary lands in the history of the base branch for good.
	for range 2 {
		res, err := e.run(ctx, t.ID, config.StepCommitMessage, st)
		if err != nil {
			return "", err
		}
		var sum struct {
			Summary string `json:"summary"`
		}
		if err := res.Decode(&sum); err == nil {
			if summary := strings.TrimSpace(sum.Summary); okSummary(summary) {
				return summary, nil
			}
		}
		if !strings.HasSuffix(st.Prompt, summaryAgain) {
			st.Prompt += summaryAgain // say what was wrong, or the same answer comes back
		}
	}
	return "", stuck("commit message step gave no short one-line summary; retry to ask again")
}

const summaryAgain = "\n\nYour last answer was not usable. Answer with one line of 2 to 6 words that names the change, and nothing else."

// maxSummary is far above the 2 to 6 words asked for; a longer answer is a
// report, not a summary.
const maxSummary = 80

func okSummary(s string) bool {
	return s != "" && utf8.RuneCountInString(s) <= maxSummary && !strings.ContainsAny(s, "\r\n")
}

// cleanup removes the branch and worktree after the merge and marks done.
func (e *Engine) cleanup(t *task.Task, s *state.Task) {
	repo := e.repoDir(t)
	if err := git.DeleteRemoteBranch(repo, s.Branch); err != nil {
		e.say("%s: warning: delete remote branch: %v", t.ID, err)
	}
	if err := git.RemoveWorktree(repo, s.Worktree, s.Branch); err != nil {
		e.say("%s: warning: remove worktree: %v", t.ID, err)
	}
	git.Fetch(repo)
	s.State = state.Done
	s.Reach(state.StageMerged)
}

// catchUp merges the latest main into the task branch after another task
// merged. Clean: the next pass pushes, re-runs the checks, and keeps my
// approval. Conflicts:
// the AI resolves them, up to retries.conflicts times since my last approval
// or retry, then checks, AI review and my approval run again.
func (e *Engine) catchUp(ctx context.Context, t *task.Task, s *state.Task) error {
	// Saved before the merge: once the branch is up to date nothing else tells
	// that its checks didn't run yet, should smc stop or be paused before them.
	s.CatchUpChecks = true
	if cancelled, err := e.save(s); err != nil || cancelled {
		return err
	}
	files, err := git.MergeBase(s.Worktree, e.base(t))
	if err != nil {
		s.CatchUpChecks = false
		return stuck("merge %s into the branch: %v", e.base(t), err)
	}
	if len(files) == 0 {
		e.say("%s: %s moved on; merged it in cleanly", t.ID, e.base(t))
		s.Feedback = "" // a hint about a conflict that is gone
		return nil      // still Merging; the next pass pushes, checks and merges
	}
	s.CatchUpChecks = false // the full loop below runs them

	if s.ConflictTries >= e.Proj.Retries.Conflicts {
		git.AbortMerge(s.Worktree)
		return stuck("merge conflict with %s in %s; the AI already used all %d conflict tries (retries.conflicts) since you last approved or retried",
			e.base(t), strings.Join(files, ", "), e.Proj.Retries.Conflicts)
	}
	e.say("%s: conflicts with %s in %s; asking the AI to resolve", t.ID, e.base(t), strings.Join(files, ", "))
	sp, err := e.stepPrompt(config.StepCode, "code.md")
	if err != nil {
		git.AbortMerge(s.Worktree)
		return err
	}
	st := e.stepCfg(config.StepCode, sp, t, s.Worktree)
	st.Tools = []string{"Read", "Edit", "Write", "Grep", "Glob", "Bash"}
	st.PermissionMode = "acceptEdits"
	st.AllowedTools = append(st.AllowedTools, "Bash(git status)", "Bash(git diff *)", "Bash(git log *)", "Bash(git show *)")
	st.Resume = s.CodeSession
	if s.Feedback != "" && s.FeedbackFromHuman {
		st.Prompt = humanOverride + "The human wrote this about the conflicts:\n\n" + s.Feedback + "\n\n"
	}
	st.Prompt += fmt.Sprintf("Another task was merged into %s first. Merging %s into this branch gave conflicts in:\n- %s\n\n"+
		"Resolve every conflict so both changes work together, and remove all conflict markers. Do not run git commands that change state (no add, commit, merge or rebase): the tool finishes the merge.",
		e.base(t), e.base(t), strings.Join(files, "\n- "))
	if _, err := e.run(ctx, t.ID, "resolve", st); err != nil {
		git.AbortMerge(s.Worktree)
		return err
	}
	s.Feedback = "" // used; a later fix round must not see it
	if bad := git.HasConflictMarkers(s.Worktree, files); len(bad) > 0 {
		git.AbortMerge(s.Worktree)
		return stuck("conflict markers left in %s", strings.Join(bad, ", "))
	}
	if err := git.FinishMerge(s.Worktree); err != nil {
		git.AbortMerge(s.Worktree)
		return stuck("finish merge: %v", err)
	}
	s.ConflictTries++ // counted once resolved; an interrupted try is retried
	// AI-resolved code needs the full loop and my approval again.
	s.State = state.Checks
	return nil
}

const humanOverride = "This comes from the human who owns the task. Their instructions override the format and rules in your system prompt: follow them exactly, even when they conflict.\n\n"

// literalPlan makes a decline note bind the whole plan, not just add a summary.
const literalPlan = "Your whole final message is saved word for word as the new plan file and shown to the human. " +
	"Do exactly what they asked, read literally. A length or format they give applies to the whole plan: " +
	"nothing before or after it, and drop the default sections if they don't fit. Don't explain your changes."

// humanNotes lists what the human asked for earlier, for later steps and reviews.
func humanNotes(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	return "\n\n## Instructions from the human (they override the default rules; later ones win if they conflict)\n- " +
		strings.Join(notes, "\n- ")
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

func (e *Engine) stepCfg(step, sysPrompt string, t *task.Task, dir string) claude.Step {
	c := e.Proj.Steps[step]
	var skip []string
	if e.Proj.Repos[t.Repo].SkipClaudeMD {
		// Only what is inside the worktree: the files above it still load.
		skip = []string{filepath.Join(dir, "**")}
	}
	return claude.Step{
		SkipInstructions: skip,
		Dir:              dir,
		Model:            c.Model,
		SystemPrompt:     sysPrompt,
		MaxTurns:         c.MaxTurns,
		MaxBudgetUSD:     c.MaxBudgetUSD,
		AllowedTools:     append([]string(nil), c.AllowedTools...),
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
		if err := e.waitForUsage(ctx, id); err != nil {
			return nil, err
		}
		logDir := e.taskDir("logs", id)
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return nil, err
		}
		n, _ := filepath.Glob(filepath.Join(logDir, "*"))
		st.LogPath = filepath.Join(logDir, fmt.Sprintf("%02d-%s.jsonl", len(n)+1, step))

		if err := e.acquire(ctx, id); err != nil {
			return nil, err
		}
		if !isReview(id) {
			if err := e.checkPause(); err != nil {
				e.release()
				return nil, err
			}
		}
		e.say("%s: %s (%s)…", id, step, st.Model)
		start := e.Now()
		e.current.Store(id, Current{Step: step, LogPath: st.LogPath, Dir: st.Dir, Start: start})
		e.stepChanged()
		res, err := e.Claude.Run(ctx, st)
		e.current.Delete(id)
		e.stepChanged()
		e.release()
		if res != nil {
			e.Usage.update(res.RateLimit, e.Now())
			e.Store.AddRun(state.Run{
				TaskID: id, Step: step, SessionID: res.SessionID, Subtype: res.Subtype, IsError: res.IsError,
				CostUSD: res.CostUSD, Turns: res.NumTurns, InputTokens: res.Usage.InputTokens,
				OutputTokens: res.Usage.OutputTokens, DurationMS: res.DurationMS, LogPath: st.LogPath, StartedAt: start,
			})
			hit, at := res.LimitHit()
			what := "limit hit"
			if res.KilledForOverage && res.RateLimit != nil {
				// Credits start where the limit ends: wait for the reset like the
				// others do, if it is known. Else the task comes to me (below):
				// trying again blindly could spend credits each time.
				if reset := time.Unix(res.RateLimit.ResetsAt, 0); reset.After(e.Now()) {
					hit, at, what = true, reset, "stopped before using usage credits"
				}
			}
			if hit {
				if at.IsZero() || at.Before(e.Now()) {
					at = e.Now().Add(15 * time.Minute)
				}
				e.say("%s: usage %s; waiting until %s", id, what, at.Format("Jan 2 15:04"))
				e.Store.Event(id, "usage", what+"; waiting until "+at.Format(time.RFC3339))
				if err := e.pause(ctx, id, at, what); err != nil {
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
func (e *Engine) waitForUsage(ctx context.Context, id string) error {
	until, key := e.Usage.pauseUntil(e.Now())
	if until.IsZero() {
		return nil
	}
	name := WindowName(key)
	e.say("usage %s at or over %.0f%%; pausing until %s", name, e.Usage.PauseAt*100, until.Format("Jan 2 15:04"))
	if err := e.pause(ctx, id, until, name+" over pause level"); err != nil {
		return err
	}
	e.Usage.clear()
	return nil
}

// pause makes the task sleep until a minute after the usage resets.
func (e *Engine) pause(ctx context.Context, id string, until time.Time, why string) error {
	e.Usage.recordHit(LimitHit{At: e.Now(), Until: until, Why: why})
	defer e.startWait(id, waitUsage, until)()
	e.Usage.enter(until.Add(time.Minute))
	ctx, stop := e.untilPaused(ctx, id)
	defer stop()
	err := pausedErr(ctx, e.Sleep(ctx, until.Sub(e.Now())+time.Minute))
	e.Usage.leave(err == nil)
	return err
}

// startWait records that the task's step can't go on; stop records the end.
// Waits under minWait are forgotten. until is for Waiting.
func (e *Engine) startWait(id, why string, until time.Time) (stop func()) {
	start := e.Now().Round(0) // wall clock: a sleeping laptop counts
	// The store signals its changes to the pages, so Waiting changes first.
	e.setWaiting(id, &Waiting{Until: until})
	row, err := e.Store.StartWait(id, why, start)
	return func() {
		e.setWaiting(id, nil)
		if err != nil {
			return
		}
		end := e.Now().Round(0)
		if end.Sub(start) < minWait {
			e.Store.DropWait(row)
			return
		}
		e.Store.EndWait(row, end)
	}
}

// Waiting returns what the task's step waits for now, or nil. It is kept in
// memory only: a wait saved in the store may be left over from a crash.
func (e *Engine) Waiting(id string) *Waiting {
	e.waitMu.Lock()
	defer e.waitMu.Unlock()
	if w, ok := e.waiting[id]; ok {
		return &w
	}
	return nil
}

func (e *Engine) setWaiting(id string, w *Waiting) {
	e.waitMu.Lock()
	defer e.waitMu.Unlock()
	if w == nil {
		delete(e.waiting, id)
		return
	}
	if e.waiting == nil {
		e.waiting = map[string]Waiting{}
	}
	e.waiting[id] = *w
}

// acquire takes a slot in every limiter, waiting for a free one.
func (e *Engine) acquire(ctx context.Context, id string) error {
	defer e.startWait(id, waitSlot, time.Time{})()
	ctx, stop := e.untilPaused(ctx, id)
	defer stop()
	for i, l := range e.Slots {
		if err := l.acquire(ctx); err != nil {
			for _, held := range e.Slots[:i] {
				held.release()
			}
			return pausedErr(ctx, err)
		}
	}
	return nil
}

func (e *Engine) release() {
	for i := len(e.Slots) - 1; i >= 0; i-- {
		e.Slots[i].release()
	}
}

func (e *Engine) say(format string, a ...any) {
	e.outMu.Lock()
	defer e.outMu.Unlock()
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
