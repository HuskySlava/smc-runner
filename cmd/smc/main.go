// Command smc runs tasks through the pipeline. M1: one task at a time, from
// the terminal.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/config"
	"smc-runner/internal/github"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

const usage = `smc - run coding tasks through Claude Code

  smc init    <project-dir>             create <project-dir>/.smc with a sample config
  smc status  <project-dir>             list tasks and their state
  smc show    <project-dir> <task-id>   one task: state, PR, plan, runs
  smc run     <project-dir> <task-id>   run a task; waits at approvals
  smc approve <project-dir> <task-id>   approve the plan or the PR it waits on
  smc decline [-m msg] <project-dir> <task-id>
  smc retry   [-m hint] <project-dir> <task-id>   continue a stuck task
  smc cancel  <project-dir> <task-id>

Flags go before the arguments. Global config: ` + "%s" + `
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usage, config.GlobalPath())
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	msg := fs.String("m", "", "message (decline) or hint (retry)")
	cfgPath := fs.String("config", config.GlobalPath(), "global config file")
	fs.Parse(args)
	args = fs.Args()

	var err error
	switch cmd {
	case "init":
		err = need(args, 1, func() error { return initProject(args[0]) })
	case "status":
		err = need(args, 1, func() error { return status(args[0]) })
	case "show":
		err = need(args, 2, func() error { return show(args[0], args[1]) })
	case "run":
		err = need(args, 2, func() error { return run(*cfgPath, args[0], args[1]) })
	case "approve":
		err = need(args, 2, func() error { return decide(args[0], args[1], true, "") })
	case "decline":
		err = need(args, 2, func() error { return decide(args[0], args[1], false, *msg) })
	case "retry":
		err = need(args, 2, func() error { return retry(args[0], args[1], *msg) })
	case "cancel":
		err = need(args, 2, func() error { return cancel(args[0], args[1]) })
	default:
		fmt.Fprintf(os.Stderr, usage, config.GlobalPath())
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "smc:", err)
		os.Exit(1)
	}
}

func need(args []string, n int, f func() error) error {
	if len(args) != n {
		return fmt.Errorf("want %d argument(s), got %d (flags go first)", n, len(args))
	}
	return f()
}

type project struct {
	cfg   *config.Project
	store *state.Store
	tasks []*task.Task
}

func openProject(dir string) (*project, error) {
	cfg, err := config.LoadProject(dir)
	if err != nil {
		return nil, err
	}
	tasks, err := task.LoadDir(filepath.Join(config.SMCDir(cfg.Dir), "tasks"))
	if err != nil {
		return nil, err
	}
	st, err := state.Open(filepath.Join(config.SMCDir(cfg.Dir), "state.db"))
	if err != nil {
		return nil, err
	}
	return &project{cfg: cfg, store: st, tasks: tasks}, nil
}

func (p *project) task(id string) (*task.Task, error) {
	for _, t := range p.tasks {
		if t.ID == id {
			return t, nil
		}
	}
	return nil, fmt.Errorf("no task %s in %s", id, filepath.Join(config.SMCDir(p.cfg.Dir), "tasks"))
}

func run(cfgPath, dir, id string) error {
	g, err := config.LoadGlobal(cfgPath)
	if err != nil {
		return err
	}
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	t, err := p.task(id)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	e := &pipeline.Engine{
		Proj:         p.cfg,
		Store:        p.store,
		Claude:       claude.Runner{Bin: g.Claude.Bin, Env: g.Claude.Env},
		Host:         github.GH{},
		Out:          os.Stdout,
		UsagePauseAt: g.Limits.UsagePauseAt,
	}
	told := ""
	for {
		s, err := e.Advance(ctx, t)
		if errors.Is(err, context.Canceled) {
			fmt.Println("\nstopped; run again to continue")
			return nil
		}
		if err != nil {
			return err
		}
		switch s.State {
		case state.Done:
			fmt.Printf("%s done: %s\n", id, s.PRURL)
			return nil
		case state.NeedsMe:
			fmt.Printf("%s needs you: %s\n  smc retry [-m hint] %s %s   or   smc cancel %s %s\n", id, s.Reason, dir, id, dir, id)
			return nil
		case state.Cancelled:
			fmt.Printf("%s is cancelled\n", id)
			return nil
		case state.PlanApproval, state.CodeApproval:
			// The same gate can come back after a decline: key it by round too.
			if gate := fmt.Sprintf("%s/%d/%d", s.State, s.PlanVersion, s.ReadyAt.UnixNano()); told != gate {
				told = gate
				what := "plan: " + filepath.Join(config.SMCDir(p.cfg.Dir), "plans", id, "plan.md")
				if s.State == state.CodeApproval {
					what = "PR: " + s.PRURL + " (comment on the PR, then decline, to ask for changes)"
				}
				fmt.Printf("\nwaiting for you on the %s\n  smc approve %s %s   or   smc decline -m \"...\" %s %s\n\n",
					what, dir, id, dir, id)
			}
			select {
			case <-ctx.Done():
				fmt.Println("\nstopped; run again to continue")
				return nil
			case <-time.After(3 * time.Second):
			}
		}
	}
}

func decide(dir, id string, ok bool, msg string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	s, err := p.store.Get(id)
	if err != nil {
		return err
	}
	if s.State != state.PlanApproval && s.State != state.CodeApproval {
		return fmt.Errorf("%s is %s, not waiting for approval", id, s.State)
	}
	if err := p.store.Decide(state.Decision{TaskID: id, Gate: s.State, Approve: ok, Message: msg}); err != nil {
		return err
	}
	verb := "approved"
	if !ok {
		verb = "declined"
	}
	fmt.Printf("%s %s %s (a running `smc run` picks it up)\n", verb, id, strings.TrimSuffix(s.State, "_approval"))
	return nil
}

func retry(dir, id, hint string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	s, err := p.store.Get(id)
	if err != nil {
		return err
	}
	if s.State != state.NeedsMe {
		return fmt.Errorf("%s is %s, not stuck", id, s.State)
	}
	s.State, s.Reason, s.PlanRounds, s.CodeRounds = s.StuckFrom, "", 0, 0
	if hint != "" {
		s.Feedback = strings.TrimSpace(s.Feedback + "\n\nHint from the human: " + hint)
	}
	if err := p.store.Put(s); err != nil {
		return err
	}
	p.store.Event(id, "retry", hint)
	fmt.Printf("%s back to %s; run `smc run %s %s`\n", id, s.State, dir, id)
	return nil
}

func cancel(dir, id string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	s, err := p.store.Get(id)
	if err != nil {
		return err
	}
	if s.State == state.Done {
		return fmt.Errorf("%s is already done", id)
	}
	s.State = state.Cancelled
	if err := p.store.Put(s); err != nil {
		return err
	}
	p.store.Event(id, "state", state.Cancelled)
	fmt.Printf("%s cancelled. Its worktree is kept: %s\n", id, s.Worktree)
	return nil
}

func status(dir string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TASK\tREPO\tSTATE\tPR\tNOTE")
	for _, t := range p.tasks {
		s, err := p.store.Get(t.ID)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.ID, t.Repo, s.State, s.PRURL, s.Reason)
	}
	return w.Flush()
}

func show(dir, id string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	t, err := p.task(id)
	if err != nil {
		return err
	}
	s, err := p.store.Get(id)
	if err != nil {
		return err
	}
	fmt.Printf("%s - %s (repo %s)\nstate: %s %s\n", t.ID, t.Title, t.Repo, s.State, s.Reason)
	if s.PRURL != "" {
		fmt.Printf("PR:    %s\n", s.PRURL)
	}
	if s.PlanVersion > 0 {
		fmt.Printf("plan:  %s (v%d)\n", filepath.Join(config.SMCDir(p.cfg.Dir), "plans", id, "plan.md"), s.PlanVersion)
	}
	runs, err := p.store.Runs(id)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "\nSTEP\tRESULT\tTURNS\tTIME\tCOST≈\tLOG")
	var cost float64
	var dur int64
	for _, r := range runs {
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t$%.2f\t%s\n", r.Step, r.Subtype, r.Turns,
			(time.Duration(r.DurationMS) * time.Millisecond).Round(time.Second), r.CostUSD, r.LogPath)
		cost += r.CostUSD
		dur += r.DurationMS
	}
	fmt.Fprintf(w, "total\t\t\t%s\t$%.2f\t(estimate, not your bill)\n", (time.Duration(dur) * time.Millisecond).Round(time.Second), cost)
	return w.Flush()
}

const sampleProject = `# smc project config. Repos are folders next to .smc/.
base_branch: main
commit_format: "{id} - {title} - {summary}"

repos:
  backend:
    checks:
      - go test ./...
      - go vet ./...

approvals:
  plan: manual   # or auto
  code: manual

retries:
  plan_review: 3
  code_fix: 3

# Per-step overrides (model, prompt, max_turns, max_budget_usd, allowed_tools).
# steps:
#   code:
#     model: opus
#     allowed_tools: ["Bash(make *)"]
`

func initProject(dir string) error {
	smc := config.SMCDir(dir)
	if _, err := os.Stat(filepath.Join(smc, "project.yaml")); err == nil {
		return fmt.Errorf("%s already exists", filepath.Join(smc, "project.yaml"))
	}
	for _, d := range []string{"tasks", "prompts"} {
		if err := os.MkdirAll(filepath.Join(smc, d), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(smc, "project.yaml"), []byte(sampleProject), 0o644); err != nil {
		return err
	}
	fmt.Printf("created %s\nedit project.yaml, then add task files to %s\n", smc, filepath.Join(smc, "tasks"))
	return nil
}
