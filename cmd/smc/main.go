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
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"smc-runner/internal/git"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"gopkg.in/yaml.v3"

	"smc-runner/internal/bitbucket"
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
  smc pause   <project-dir>             start nothing new; running steps finish
  smc resume  <project-dir>             continue after a pause, or start a new project
  smc serve   [-addr host:port]         run every project in the global config, with the web page
  smc add     <project-dir>             add a project to the global config; a new one starts paused
  smc approve <project-dir> <task-id>   approve the plan or the PR it waits on
  smc decline [-m msg] <project-dir> <task-id>
  smc done    <project-dir> <task-id>   mark a human task as done
  smc review  <project-dir>             ask for a review of the whole project; a running smc picks it up
  smc review  <project-dir> <n>         review n: its status, summary and findings
  smc retry   [-m hint] <project-dir> <task-id>   continue a stuck task
  smc cancel  <project-dir> <task-id>
  smc jira    <KEY>                     show a Jira issue and where it can move (changes nothing)
  smc jira add <KEY> [-repo name] [-project dir]
                                        create a task file linked to the issue, in the current project
  smc notify-test                       send a sample desktop notification
  smc version                           which commit this smc was built from

Flags go before the arguments (for "jira add" also after them). Global config: ` + "%s" + `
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
		err = need(args, 1, func() error {
			g, err := config.LoadGlobal(*cfgPath)
			if err != nil {
				return err
			}
			return check(args[0], hosts(g))
		})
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
		err = need(args, 1, func() error { return add(os.Stdout, *cfgPath, args[0]) })
	case "pause":
		err = need(args, 1, func() error { return pause(os.Stdout, args[0]) })
	case "resume":
		err = need(args, 1, func() error { return resume(os.Stdout, args[0]) })
	case "approve":
		err = need(args, 2, func() error { return decide(args[0], args[1], true, "") })
	case "decline":
		err = need(args, 2, func() error { return decide(args[0], args[1], false, *msg) })
	case "done":
		err = need(args, 2, func() error { return done(args[0], args[1]) })
	case "review":
		switch len(args) {
		case 1:
			err = askReview(os.Stdout, args[0])
		default:
			err = need(args, 2, func() error { return showReview(os.Stdout, args[0], args[1]) })
		}
	case "retry":
		err = need(args, 2, func() error { return retry(args[0], args[1], *msg) })
	case "cancel":
		err = need(args, 2, func() error { return cancel(args[0], args[1]) })
	case "version":
		err = need(args, 0, func() error {
			fmt.Println(version())
			return nil
		})
	case "jira":
		if len(args) > 0 && args[0] == "add" {
			err = jiraAdd(*cfgPath, args[1:])
			break
		}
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

// version describes the build, from what the go command stamps into it.
func version() string {
	commit, date, dirty := "unknown commit", "", ""
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				commit = s.Value[:min(7, len(s.Value))]
			case "vcs.time":
				date = " from " + s.Value
			case "vcs.modified":
				if s.Value == "true" {
					dirty = " + uncommitted changes"
				}
			}
		}
	}
	return fmt.Sprintf("smc %s%s%s, data version %d", commit, date, dirty, state.DataVersion)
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
func hosts(g *config.Global) codehost.Hosts {
	return codehost.Hosts{
		codehost.GitHub:    github.GH{},
		codehost.Bitbucket: bitbucket.Cloud{Email: g.BitbucketEmail()},
	}
}

// jiraClient uses the jira: settings as they are now, so a fix in the global
// config works without a restart.
type jiraClient struct{ cfgPath string }

func (j jiraClient) cloud() (*jira.Cloud, error) {
	g, err := config.LoadGlobal(j.cfgPath)
	if err != nil {
		return nil, err
	}
	return jira.New(g.Jira.URL, g.Jira.Email)
}

func (j jiraClient) Issue(ctx context.Context, key string) (*jira.Issue, error) {
	c, err := j.cloud()
	if err != nil {
		return nil, err
	}
	return c.Issue(ctx, key)
}

func (j jiraClient) Transitions(ctx context.Context, key string) ([]jira.Transition, error) {
	c, err := j.cloud()
	if err != nil {
		return nil, err
	}
	return c.Transitions(ctx, key)
}

func (j jiraClient) Move(ctx context.Context, key, status string) error {
	c, err := j.cloud()
	if err != nil {
		return err
	}
	return c.Move(ctx, key, status)
}

// shared builds the engine settings every project shares.
func shared(g *config.Global, cfgPath string, out io.Writer) scheduler.Shared {
	return scheduler.Shared{
		Claude:  claude.Runner{Bin: g.Claude.Bin, Env: g.Claude.Env},
		Hosts:   hosts(g),
		Jira:    jiraClient{cfgPath},
		JiraURL: strings.TrimRight(strings.TrimSpace(g.Jira.URL), "/"),
		Usage:   &pipeline.Usage{PauseAt: g.Limits.UsagePauseAt},
		Slots:   []pipeline.Limiter{pipeline.NewLimiter(g.Limits.MaxParallel)},
		Out:     out,
	}
}

func run(cfgPath, dir, id string) error {
	g, err := config.LoadGlobal(cfgPath)
	if err != nil {
		return err
	}
	sp, err := scheduler.Open(dir, shared(g, cfgPath, nil))
	if err != nil {
		return err
	}
	defer sp.Close()
	sp.Engine.Out = os.Stdout
	t := sp.Task(id)
	if t == nil {
		return fmt.Errorf("no task %s in %s", id, filepath.Join(config.SMCDir(sp.Dir()), "tasks"))
	}
	if ok, err := mayRun(os.Stdout, sp.Store, dir); !ok {
		return err
	}
	defer sp.Track()()
	p := &project{cfg: sp.Cfg, store: sp.Store}
	e := sp.Engine
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer moveJira(ctx, sp)()

	told := ""
	for {
		s, err := e.Advance(ctx, t)
		if errors.Is(err, context.Canceled) {
			fmt.Println("\nstopped; run again to continue")
			return nil
		}
		if errors.Is(err, pipeline.ErrPaused) {
			if ok, err := mayRun(os.Stdout, sp.Store, dir); !ok {
				return err
			}
			continue // resumed just now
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
		case state.Planning:
			if told != s.State {
				told = s.State
				fmt.Printf("%s waits for Jira or for its blockers' plans %v; trying again every %s\n", id, t.DependsOn, pipeline.JiraRetry)
			}
			select {
			case <-ctx.Done():
				fmt.Println("\nstopped; run again to continue")
				return nil
			case <-time.After(pipeline.JiraRetry):
			}
		case state.Human:
			if told != s.State {
				told = s.State
				fmt.Printf("\n%s is a human task. What to do:\n\n%s\n\nwhen it is done:\n  smc done %s %s\n\n", id, t.Body, dir, id)
			}
			select {
			case <-ctx.Done():
				fmt.Println("\nstopped; run again to continue")
				return nil
			case <-time.After(3 * time.Second):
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

// mayRun starts a new project, because I asked to run it. If I paused the
// project, it says so and returns false.
func mayRun(out io.Writer, st *state.Store, dir string) (bool, error) {
	p, err := st.Paused()
	if err != nil {
		return false, err
	}
	if p == nil {
		return true, nil
	}
	if p.New {
		err := st.Resume(time.Now())
		return err == nil, err
	}
	fmt.Fprintln(out, pauseText(p, dir))
	return false, nil
}

// mayRunProject is mayRun for a whole project: a review I asked for runs also
// while I paused the project.
func mayRunProject(out io.Writer, st *state.Store, dir string) (bool, error) {
	p, err := st.Paused()
	if err != nil {
		return false, err
	}
	if p != nil && !p.New {
		n, err := st.AskedReview()
		if err != nil {
			return false, err
		}
		if n > 0 {
			fmt.Fprintf(out, "%s\nonly review %d runs; the tasks stay paused\n", pauseText(p, dir), n)
			return true, nil
		}
	}
	return mayRun(out, st, dir)
}

// pauseText says why the project starts nothing and how to go on.
func pauseText(p *state.Pause, dir string) string {
	if p.New {
		return fmt.Sprintf("not started yet: press Start on its page, or run `smc resume %s`", dir)
	}
	return fmt.Sprintf("paused by you since %s; `smc resume %s` continues", p.Since.Local().Format("Jan 2 15:04"), dir)
}

// add saves the project in the global config. A new one waits for Start, so
// its problems are shown already now.
func add(out io.Writer, cfgPath, dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	p, err := openProject(abs)
	if err != nil {
		return err
	}
	defer p.store.Close()
	hold, err := p.store.Paused()
	if err != nil {
		return err
	}
	if err := config.AddProject(cfgPath, abs); err != nil {
		return err
	}
	fmt.Fprintf(out, "added %s to %s\n", abs, cfgPath)
	if hold == nil || !hold.New {
		return nil
	}
	fmt.Fprintf(out, "it starts paused: check its gantt, then press Start on its page, or run `smc resume %s`\n", abs)
	for _, line := range problems(p.cfg, p.tasks) {
		fmt.Fprintln(out, "  problem:", line)
	}
	return nil
}

func pause(out io.Writer, dir string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	if err := p.store.Pause(time.Now()); err != nil {
		return err
	}
	fmt.Fprintf(out, "paused: running steps finish, nothing new starts; `smc resume %s` continues\n", dir)
	return nil
}

func resume(out io.Writer, dir string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	if err := p.store.Resume(time.Now()); err != nil {
		return err
	}
	fmt.Fprintln(out, "resumed (a running `smc serve` or `smc run` picks it up)")
	return nil
}

// moveJira keeps moving linked Jira issues in the background, until stop. Then
// it tries once more, so the move after the merge isn't missed.
func moveJira(ctx context.Context, sp *scheduler.Project) (stop func()) {
	bg, cancel := context.WithCancel(ctx)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for bg.Err() == nil {
			sp.MoveJira(bg, false)
			select {
			case <-bg.Done():
			case <-time.After(2 * time.Second):
			}
		}
	}()
	return func() {
		cancel()
		<-gone
		if ctx.Err() != nil {
			return
		}
		last, done := context.WithTimeout(ctx, 30*time.Second)
		defer done()
		sp.MoveJira(last, true)
	}
}

// runProject runs the whole gantt of one project until Ctrl-C.
func runProject(cfgPath, dir string) error {
	g, err := config.LoadGlobal(cfgPath)
	if err != nil {
		return err
	}
	p, err := scheduler.Open(dir, shared(g, cfgPath, os.Stdout))
	if err != nil {
		return err
	}
	defer p.Close()
	if ok, err := mayRunProject(os.Stdout, p.Store, dir); !ok {
		return err
	}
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
					fmt.Printf("\n-- needs you --\n%s\n   (smc approve | decline | retry | done %s <task>)\n\n", cur, dir)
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

// done marks a human task as done.
func done(dir, id string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	s, err := p.store.Get(id)
	if err != nil {
		return err
	}
	if err := scheduler.MarkDone(p.store, s); err != nil {
		return err
	}
	fmt.Printf("%s marked done (a running smc picks it up)\n", id)
	return nil
}

// askReview asks for a review of the whole project.
func askReview(out io.Writer, dir string) error {
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	n, err := p.store.AskReview(time.Now())
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "asked for review %d (a running smc picks it up)\n", n)
	return nil
}

// showReview prints a review and its findings.
func showReview(out io.Writer, dir, num string) error {
	n, err := strconv.Atoi(num)
	if err != nil {
		return fmt.Errorf("%q is not a review number", num)
	}
	p, err := openProject(dir)
	if err != nil {
		return err
	}
	defer p.store.Close()
	r, err := p.store.Review(n)
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("no review %d in %s", n, dir)
	}
	fs, err := p.store.Findings(n)
	if err != nil {
		return err
	}
	line := func(name, value string) {
		if value != "" {
			fmt.Fprintf(out, "%-9s%s\n", name+":", value)
		}
	}
	at := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("Jan 2 15:04")
	}
	fmt.Fprintf(out, "review %d: %s\n", r.Number, r.Status)
	line("reason", r.Reason)
	line("asked", at(r.Asked))
	line("started", at(r.Started))
	line("ended", at(r.Ended))
	line("model", r.Model)
	if r.CostUSD > 0 {
		line("cost≈", fmt.Sprintf("$%.2f (estimate, not your bill)", r.CostUSD))
	}
	if r.Status != state.ReviewDone {
		return nil
	}
	fmt.Fprintf(out, "\n%s\n\n%d finding(s)\n", r.Summary, len(fs))
	for i, f := range fs {
		status := f.Status
		if f.TaskID != "" {
			status += " " + f.TaskID
		}
		fmt.Fprintf(out, "\n%d. %s: %s (repo %s, %s)\n", i+1, f.Severity, f.Title, f.Repo, status)
		for _, file := range f.Files {
			fmt.Fprintf(out, "   %s\n", file)
		}
		if len(f.Tasks) > 0 {
			fmt.Fprintf(out, "   tasks: %s\n", strings.Join(f.Tasks, ", "))
		}
		fmt.Fprintf(out, "   problem: %s\n   fix: %s\n", f.Problem, f.Fix)
	}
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
	s.State, s.Reason, s.PlanRounds, s.CodeRounds, s.ConflictTries = s.StuckFrom, "", 0, 0, 0
	if hint != "" {
		s.Feedback = strings.TrimSpace(s.Feedback + "\n\nHint from the human: " + hint)
		s.FeedbackFromHuman = true
	}
	// First, so the old Jira error can't send the task straight back.
	if err := p.store.ResetJiraCheck(id, time.Now()); err != nil {
		return err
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
	hold, err := p.store.Paused()
	if err != nil {
		return err
	}
	if hold != nil {
		fmt.Println(pauseText(hold, dir))
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TASK\tREPO\tSTATE\tPR\tNOTE")
	for _, t := range p.tasks {
		s, err := p.store.Get(t.ID)
		if err != nil {
			return err
		}
		repo := t.Repo
		if t.Human {
			repo = strings.TrimSpace("human " + t.Repo)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.ID, repo, s.State, s.PRURL, s.Reason)
	}
	return w.Flush()
}

// problems lists why tasks can't be scheduled, as "id: reason".
func problems(cfg *config.Project, tasks []*task.Task) []string {
	probs := scheduler.Problems(cfg, tasks)
	var out []string
	for _, id := range slices.Sorted(maps.Keys(probs)) {
		out = append(out, id+": "+probs[id])
	}
	return out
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
	usable := map[string]bool{} // by host name; each host is checked once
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
		} else {
			if _, checked := usable[hn]; !checked {
				err := h.Check()
				usable[hn] = err == nil
				if err != nil {
					hostBad = append(hostBad, fmt.Sprintf("%s: %v", hn, err))
				}
			}
			if rc, ok := h.(codehost.RepoChecker); ok && usable[hn] {
				if err := rc.CheckRepo(rd); err != nil {
					bad = append(bad, fmt.Sprintf("repo %s: %v", name, err))
				}
			}
		}
		if _, err := git.Run(rd, "rev-parse", "--verify", "-q", "origin/"+cfg.Base(name)); err != nil {
			bad = append(bad, fmt.Sprintf("repo %s: no origin/%s (fetch it, or set base_branch)", name, cfg.Base(name)))
		}
	}
	bad = append(bad, hostBad...)
	tasks, err := task.LoadDir(filepath.Join(config.SMCDir(cfg.Dir), "tasks"))
	if err != nil {
		for _, e := range strings.Split(err.Error(), "\n") {
			bad = append(bad, e)
		}
	}
	bad = append(bad, problems(cfg, tasks)...)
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
	if t.Human {
		fmt.Printf("%s - %s (human task)\nstate: %s %s\n\n%s\n", t.ID, t.Title, s.State, s.Reason, t.Body)
		if s.State == state.Human {
			fmt.Printf("\nwhen it is done: smc done %s %s\n", dir, id)
		}
		return nil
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

// jiraAdd creates a task file from an issue. It only reads Jira.
func jiraAdd(cfgPath string, args []string) error {
	a, err := parseJiraAdd(args, cfgPath)
	if err != nil {
		return fmt.Errorf("%w\nusage: smc jira add <KEY> [-repo name] [-project dir]", err)
	}
	path, err := addJiraTask(context.Background(), jiraClient{a.cfgPath}, a.dir, a.key, a.repo)
	if err != nil {
		return err
	}
	fmt.Println("created", path)
	return nil
}

type jiraAddArgs struct{ key, repo, dir, cfgPath string }

// parseJiraAdd takes the flags before or after the key.
func parseJiraAdd(args []string, cfgPath string) (jiraAddArgs, error) {
	var a jiraAddArgs
	fs := flag.NewFlagSet("jira add", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // the caller prints the error
	fs.StringVar(&a.repo, "repo", "", "repo of the task")
	fs.StringVar(&a.dir, "project", ".", "project folder")
	fs.StringVar(&a.cfgPath, "config", cfgPath, "global config file")
	var keys []string
	for {
		if err := fs.Parse(args); err != nil {
			return a, err
		}
		if fs.NArg() == 0 {
			break
		}
		keys = append(keys, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(keys) != 1 {
		return a, fmt.Errorf("want one issue key, got %d", len(keys))
	}
	a.key = keys[0]
	return a, nil
}

// addJiraTask writes .smc/tasks/<key>.md, linked to the issue.
func addJiraTask(ctx context.Context, jc pipeline.Jira, dir, key, repo string) (string, error) {
	if err := jira.CheckKey(key); err != nil {
		return "", err
	}
	cfg, err := config.LoadProject(dir)
	if err != nil {
		return "", err
	}
	names := slices.Sorted(maps.Keys(cfg.Repos))
	if repo == "" {
		if len(names) != 1 {
			return "", fmt.Errorf("-repo is required: the project's repos are %v", names)
		}
		repo = names[0]
	}
	if _, ok := cfg.Repos[repo]; !ok {
		return "", fmt.Errorf("repo %q is not in project.yaml; it has %v", repo, names)
	}
	tasksDir := filepath.Join(config.SMCDir(cfg.Dir), "tasks")
	path := filepath.Join(tasksDir, key+".md")
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("%s already exists", path)
	}
	tasks, err := task.LoadDir(tasksDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	for _, t := range tasks {
		if t.ID == key {
			return "", fmt.Errorf("task %s already exists in %s", key, t.Path)
		}
	}

	is, err := jc.Issue(ctx, key)
	if err != nil {
		return "", err
	}
	head, err := yaml.Marshal(struct {
		ID        string    `yaml:"id"`
		Title     yaml.Node `yaml:"title"`
		Repo      string    `yaml:"repo"`
		Jira      string    `yaml:"jira"`
		DependsOn []string  `yaml:"depends_on"`
	}{
		ID:    key,
		Title: yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: is.Summary},
		Repo:  repo, Jira: key, DependsOn: []string{},
	})
	if err != nil {
		return "", err
	}
	data := []byte("---\n" + string(head) + "---\n")
	if t, err := task.Parse(path, data); err != nil {
		return "", err
	} else if t.Title != is.Summary {
		return "", fmt.Errorf("can't write the title %q safely; create %s by hand", is.Summary, path)
	}

	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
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
    # base_branch: dev   # only if this repo's PRs go to another branch than the one above
    # skip_claude_md: true   # the AI doesn't load this repo's own CLAUDE.md and AGENTS.md files

approvals:
  plan: manual   # or auto
  code: manual

retries:
  plan_review: 3
  code_fix: 3
  conflicts: 3

# Where a task's linked Jira issue goes as the task moves; "off" = don't move.
# jira:
#   start_status: In Progress   # when coding starts
#   review_status: In Review    # when the PR is ready for your review
#   merged_status: "off"        # after the merge

# Per-step overrides (model, prompt, max_turns, max_budget_usd, allowed_tools).
# steps:
#   code:
#     model: opus
#     allowed_tools: ["Bash(make *)"]
`

const sampleSpec = `# Spec

## What it is
Say in a few sentences what the project does and for whom.

## How the repos fit together
Say what each repo is for, and what they send each other.

## What matters most
List what must never break, the most important first.

## Out of scope
List what the project leaves out on purpose, so a review doesn't report it as missing.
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
	// It may be there before project.yaml is: never write over it.
	if _, err := os.Lstat(config.SpecPath(dir)); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(config.SpecPath(dir), []byte(sampleSpec), 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("created %s\nedit project.yaml and SPEC.md, then add task files to %s\n(or ask an AI to read %s and set it up with you)\n",
		smc, filepath.Join(smc, "tasks"), filepath.Join(smc, "GUIDE.md"))
	return nil
}

// newServer makes the web server. The context of every request ends with ctx:
// Shutdown waits for open requests, and event streams don't end by themselves.
func newServer(ctx context.Context, addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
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
	sh := shared(g, cfgPath, os.Stdout)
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
	srv := newServer(ctx, addr, h)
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
