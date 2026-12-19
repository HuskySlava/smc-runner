// Command smc runs tasks through the pipeline. M1: one task at a time, from
// the terminal.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"smc-runner/internal/git"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/github"
	"smc-runner/internal/jira"
	"smc-runner/internal/notify"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
	"smc-runner/internal/web"
)

const usage = `smc - run coding tasks through Claude Code

  smc init    <project-dir>             create <project-dir>/.smc with a sample config
  smc status  <project-dir>             list tasks and their state
  smc check   <project-dir>             validate project.yaml, repos, code hosts and task files
  smc show    <project-dir> <task-id>   one task: state, PR, plan, runs
  smc run     <project-dir> [task-id]   run the whole gantt (or one task); waits at approvals
  smc serve   [-addr host:port]         run every project in the global config, with the web page
  smc add     <project-dir>             add a project to the global config
  smc approve <project-dir> <task-id>   approve the plan or the PR it waits on
  smc decline [-m msg] <project-dir> <task-id>
  smc retry   [-m hint] <project-dir> <task-id>   continue a stuck task
  smc cancel  <project-dir> <task-id>
  smc jira    <KEY>                     show a Jira issue and where it can move (changes nothing)
  smc notify-test                       send a sample desktop notification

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
	addr := fs.String("addr", "127.0.0.1:7777", "web page address (serve)")
	fs.Parse(args)
	args = fs.Args()

	var err error
	switch cmd {
	case "init":
		err = need(args, 1, func() error { return initProject(args[0]) })
	case "status":
		err = need(args, 1, func() error { return status(args[0]) })
	case "check":
		err = need(args, 1, func() error { return check(args[0], hosts()) })
	case "show":
		err = need(args, 2, func() error { return show(args[0], args[1]) })
	case "run":
		switch len(args) {
		case 1:
			err = runProject(*cfgPath, args[0])
		default:
			err = need(args, 2, func() error { return run(*cfgPath, args[0], args[1]) })
		}
	case "serve":
		err = need(args, 0, func() error { return serve(*cfgPath, *addr) })
	case "add":
		err = need(args, 1, func() error {
			abs, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			if _, err := config.LoadProject(abs); err != nil {
				return err
			}
			if err := config.AddProject(*cfgPath, abs); err != nil {
				return err
			}
			fmt.Printf("added %s to %s\n", abs, *cfgPath)
			return nil
		})
	case "approve":
		err = need(args, 2, func() error { return decide(args[0], args[1], true, "") })
	case "decline":
		err = need(args, 2, func() error { return decide(args[0], args[1], false, *msg) })
	case "retry":
		err = need(args, 2, func() error { return retry(args[0], args[1], *msg) })
	case "cancel":
		err = need(args, 2, func() error { return cancel(args[0], args[1]) })
	case "jira":
		err = need(args, 1, func() error { return jiraIssue(*cfgPath, args[0], os.Stdout) })
	case "notify-test":
		err = need(args, 0, func() error {
			return notify.Desktop{}.Send("smc: test notification", "Notifications work.")
		})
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
		fmt.Fprintln(os.Stderr, "warning:", err)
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

// hosts are the supported code hosts.
func hosts() codehost.Hosts {
	return codehost.Hosts{codehost.GitHub: github.GH{}}
}

// shared builds the engine settings every project shares.
func shared(g *config.Global, out io.Writer) scheduler.Shared {
	return scheduler.Shared{
		Claude: claude.Runner{Bin: g.Claude.Bin, Env: g.Claude.Env},
		Hosts:  hosts(),
		Usage:  &pipeline.Usage{PauseAt: g.Limits.UsagePauseAt},
		Slots:  []pipeline.Limiter{pipeline.NewLimiter(g.Limits.MaxParallel)},
		Out:    out,
	}
}

func run(cfgPath, dir, id string) error {
	g, err := config.LoadGlobal(cfgPath)
	if err != nil {
		return err
	}
	sp, err := scheduler.Open(dir, shared(g, nil))
	if err != nil {
		return err
	}
	defer sp.Close()
	sp.Engine.Out = os.Stdout
	t := sp.Task(id)
	if t == nil {
		return fmt.Errorf("no task %s in %s", id, filepath.Join(config.SMCDir(sp.Dir()), "tasks"))
	}
	p := &project{cfg: sp.Cfg, store: sp.Store}
	e := sp.Engine
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
		case state.New, state.PlanApproved:
			if told != s.State {
				told = s.State
				fmt.Printf("%s waits for its blockers %v (run the whole project to move them)\n", id, t.DependsOn)
			}
			select {
			case <-ctx.Done():
				fmt.Println("\nstopped; run again to continue")
				return nil
			case <-time.After(5 * time.Second):
			}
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

// runProject runs the whole gantt of one project until Ctrl-C.
func runProject(cfgPath, dir string) error {
	g, err := config.LoadGlobal(cfgPath)
	if err != nil {
		return err
	}
	p, err := scheduler.Open(dir, shared(g, os.Stdout))
	if err != nil {
		return err
	}
	defer p.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		last := ""
		for ctx.Err() == nil {
			var lines []string
			for _, v := range p.Snapshot().Tasks {
				if v.NeedsMe {
					why := v.State.State
					if v.Problem != "" {
						why = v.Problem
					} else if v.State.Reason != "" {
						why += ": " + v.State.Reason
					}
					lines = append(lines, fmt.Sprintf("  %s: %s", v.Task.ID, why))
				}
			}
			if cur := strings.Join(lines, "\n"); cur != last {
				last = cur
				if cur != "" {
					fmt.Printf("\n-- needs you --\n%s\n   (smc approve | decline | retry %s <task>)\n\n", cur, dir)
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}()
	fmt.Printf("running %s (Ctrl-C to stop)\n", p.Name)
	p.Run(ctx)
	fmt.Println("stopped; run again to continue")
	return nil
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
		s.FeedbackFromHuman = true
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

// check validates a project without touching its state, for setup.
func check(dir string, hosts codehost.Hosts) error {
	cfg, err := config.LoadProject(dir)
	if err != nil {
		return err
	}
	var bad []string
	if len(cfg.Repos) == 0 {
		bad = append(bad, "project.yaml: no repos")
	}
	names := make([]string, 0, len(cfg.Repos))
	for name := range cfg.Repos {
		names = append(names, name)
	}
	sort.Strings(names)
	checked := map[string]bool{} // each host is checked once
	var hostBad []string
	for _, name := range names {
		rd := filepath.Join(cfg.Dir, name)
		if _, err := os.Stat(filepath.Join(rd, ".git")); err != nil {
			bad = append(bad, fmt.Sprintf("repo %s: %s is not a git repo", name, rd))
			continue
		}
		if _, err := git.Run(rd, "remote", "get-url", "origin"); err != nil {
			bad = append(bad, fmt.Sprintf("repo %s: no origin remote", name))
		} else if hn, err := codehost.Name(rd, cfg.Repos[name].Host); err != nil {
			bad = append(bad, fmt.Sprintf("repo %s: %v", name, err))
		} else if h, err := hosts.Get(hn); err != nil {
			bad = append(bad, fmt.Sprintf("repo %s: %v", name, err))
		} else if !checked[hn] {
			checked[hn] = true
			if err := h.Check(); err != nil {
				hostBad = append(hostBad, fmt.Sprintf("%s: %v", hn, err))
			}
		}
		if _, err := git.Run(rd, "rev-parse", "--verify", "-q", "origin/"+cfg.BaseBranch); err != nil {
			bad = append(bad, fmt.Sprintf("repo %s: no origin/%s (fetch it, or set base_branch)", name, cfg.BaseBranch))
		}
	}
	bad = append(bad, hostBad...)
	tasks, err := task.LoadDir(filepath.Join(config.SMCDir(cfg.Dir), "tasks"))
	if err != nil {
		for _, e := range strings.Split(err.Error(), "\n") {
			bad = append(bad, e)
		}
	}
	probs := scheduler.Problems(cfg, tasks)
	ids := make([]string, 0, len(probs))
	for id := range probs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		bad = append(bad, id+": "+probs[id])
	}
	if len(bad) > 0 {
		return fmt.Errorf("%d problem(s):\n  %s", len(bad), strings.Join(bad, "\n  "))
	}
	fmt.Printf("ok: %d repo(s), %d task(s)\n", len(cfg.Repos), len(tasks))
	return nil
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

// jiraIssue prints an issue and the statuses it can move to. It only reads.
func jiraIssue(cfgPath, key string, out io.Writer) error {
	g, err := config.LoadGlobal(cfgPath)
	if err != nil {
		return err
	}
	c, err := jira.New(g.Jira.URL, g.Jira.Email)
	if err != nil {
		return err
	}
	ctx := context.Background()
	is, err := c.Issue(ctx, key)
	if err != nil {
		return err
	}
	ts, err := c.Transitions(ctx, key)
	if err != nil {
		return err
	}
	moves := "none"
	if len(ts) > 0 {
		moves = strings.Join(jira.Targets(ts), ", ")
	}
	fmt.Fprintf(out, "%s - %s\nstatus:      %s (%s)\nlink:        %s\ncan move to: %s\n",
		is.Key, is.Summary, is.Status.Name, is.Status.Category, is.URL, moves)
	if is.Description != "" {
		fmt.Fprintf(out, "\n%s\n", is.Description)
	}
	return nil
}

//go:embed guide.md
var guide []byte

const sampleProject = `# smc project config. Repos are folders next to .smc/.
base_branch: main
commit_format: "{id} - {title} - {summary}"

repos:
  backend:
    checks:
      - go test ./...
      - go vet ./...
    # host: github   # only if origin is an SSH alias, e.g. git@work-github:me/repo.git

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
	if err := os.WriteFile(filepath.Join(smc, "GUIDE.md"), guide, 0o644); err != nil {
		return err
	}
	fmt.Printf("created %s\nedit project.yaml, then add task files to %s\n(or ask an AI to read %s and set it up with you)\n",
		smc, filepath.Join(smc, "tasks"), filepath.Join(smc, "GUIDE.md"))
	return nil
}

// serve runs every project in the global config in one process, with the
// web page, until Ctrl-C.
func serve(cfgPath, addr string) error {
	g, err := config.LoadGlobal(cfgPath)
	if err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("refusing to listen on %s: the page is for localhost only", addr)
	}
	sh := shared(g, os.Stdout)
	hub := &scheduler.Hub{GlobalPath: cfgPath, Shared: sh}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if g.Notifications.Enabled {
		n := &scheduler.Notices{
			Notifier: notify.NewAsync(ctx, notify.Desktop{}, func(format string, a ...any) {
				fmt.Fprintf(os.Stderr, "warning: "+format+"\n", a...)
			}),
			UsageStep: g.Notifications.UsageStep,
		}
		sh.Usage.OnReading, sh.Usage.OnPause, sh.Usage.OnResume = n.Reading, n.Paused, n.Resumed
		hub.Notices = n
	}
	hub.Start(ctx, g.Projects)
	for dir, e := range hub.Errors() {
		fmt.Fprintf(os.Stderr, "warning: %s: %s\n", dir, e)
	}

	ws := &web.Server{Hub: hub, Usage: sh.Usage}
	h, err := ws.Handler()
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Printf("smc: %d project(s), web page at http://%s (Ctrl-C to stop)\n", len(hub.Projects()), addr)
	go srv.Serve(ln)
	<-ctx.Done()
	fmt.Println("\nstopping: waiting for running steps to stop…")
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shutdown)
	hub.Wait()
	fmt.Println("stopped; run again to continue where it left off")
	return nil
}
