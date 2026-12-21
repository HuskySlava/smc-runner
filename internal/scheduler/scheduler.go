// Package scheduler runs a project's gantt: it re-reads the task files, starts
// every task that can move, and resets plans that went stale. A Hub runs many
// projects in one process with shared limits.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/jira"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

const tick = 2 * time.Second

// Project is one project folder and its scheduler.
type Project struct {
	Name   string
	Cfg    *config.Project
	Store  *state.Store
	Engine *pipeline.Engine

	mu        sync.Mutex
	tasks     []*task.Task
	byID      map[string]*task.Task
	loadErr   error
	problems  map[string]string // task id → why it can't be scheduled
	running   map[string]bool
	cancels   map[string]context.CancelFunc
	failed    map[string]failure // tasks whose last run ended with a tool error
	stopped   chan struct{}      // closed and replaced whenever a task stops
	process   int64              // this run's row in the store while tracked, else 0
	reviewing bool               // a project review runs, or waits for usage
	jiraBusy  bool               // a pass over the Jira issues is running
	jiraWait  map[string]jiraWait
	jiraURL   string
	now       func() time.Time
	onChange  func(project string) // nil = nobody listens
	seen      map[string]string    // task id → its state at the last Tick; only Tick uses it
	seenHold  *state.Pause         // the pause at the last Tick, empty if none; only Tick uses it
	log       *ring
	wake      chan struct{}
	wg        sync.WaitGroup
	makeMu    sync.Mutex // one MakeTask at a time
}

// failure is a task that smc itself failed on (the store, a file), and when to
// try it again. Each failure in a row doubles the wait: the step before the
// error may have used Claude, and would again on every try.
type failure struct {
	n    int
	next time.Time
	err  string
}

const (
	retryFirst = 2 * time.Second
	retryMax   = 5 * time.Minute
)

func retryAfter(n int) time.Duration {
	return min(retryFirst<<min(n-1, 10), retryMax)
}

// jiraWait is why an issue's move failed and when to try again. It is not
// saved: after a restart the move is simply due.
type jiraWait struct {
	next time.Time
	err  string
}

// TaskView is a task as the UI sees it.
type TaskView struct {
	Task     *task.Task
	State    *state.Task
	Running  bool
	Problem  string // can't be scheduled
	Note     string // informational
	Decision bool   // my decision is recorded, not yet picked up
	NeedsMe  bool   // waiting for me: a gate, stuck, or a problem
	Blockers []string
	Depth    int       // longest dependency chain above it, for the gantt
	Jira     *JiraView // nil = no link
	JiraWait bool      // planning waits for Jira to answer

	HeldBy []string          // blockers that keep it from its next step now
	Wait   *pipeline.Waiting // what its running step waits for; nil = nothing
	Blocks int               // unfinished tasks that wait for it, if it needs me
	Paused bool              // it could go on now, but the project is paused
}

// JiraView is a task's Jira issue as the UI sees it.
type JiraView struct {
	Key    string
	URL    string // empty if unknown
	Status string // empty until the issue is read
}

// Snapshot is a consistent view of the project.
type Snapshot struct {
	Name    string
	Dir     string
	Tasks   []TaskView
	LoadErr string
	Log     []string
	Running int          // while paused: what is still finishing
	Pause   *state.Pause // nil = not paused
	Review  ReviewView
}

// Shared is what every project's engine shares.
type Shared struct {
	Claude  pipeline.Claude
	Hosts   codehost.Hosts
	Jira    pipeline.Jira // nil = not configured
	JiraURL string        // site address for links, no trailing slash
	Usage   *pipeline.Usage
	Slots   []pipeline.Limiter // global limit(s)
	Out     io.Writer          // progress lines, prefixed with the project name
	Sleep   func(ctx context.Context, d time.Duration) error
	Now     func() time.Time // default time.Now

	// Changed, if set, is called when something a page shows changed in the
	// project. It must not block.
	Changed func(project string)
}

// Open loads a project folder and wires its engine.
func Open(dir string, sh Shared) (*Project, error) {
	cfg, err := config.LoadProject(dir)
	if err != nil {
		return nil, err
	}
	st, err := state.Open(filepath.Join(config.SMCDir(cfg.Dir), "state.db"))
	if err != nil {
		return nil, err
	}
	if sh.Now == nil {
		sh.Now = time.Now
	}
	p := &Project{
		Name:     filepath.Base(cfg.Dir),
		Cfg:      cfg,
		Store:    st,
		jiraURL:  sh.JiraURL,
		jiraWait: map[string]jiraWait{},
		now:      sh.Now,
		onChange: sh.Changed,
		seen:     map[string]string{},
		running:  map[string]bool{},
		cancels:  map[string]context.CancelFunc{},
		failed:   map[string]failure{},
		stopped:  make(chan struct{}),
		log:      newRing(300),
		wake:     make(chan struct{}, 1),
	}
	st.OnChange = p.changed
	e := &pipeline.Engine{
		Proj: cfg, Store: st, Claude: sh.Claude, Hosts: sh.Hosts, Jira: sh.Jira, Usage: sh.Usage,
		Lookup: p.lookup, Sleep: sh.Sleep, Now: sh.Now,
		OnStep: p.changed,
	}
	// The project's own limit comes first: a step that waits for it must not
	// hold a global slot that another project could use.
	if cfg.MaxParallel > 0 {
		e.Slots = append(e.Slots, pipeline.NewLimiter(cfg.MaxParallel))
	}
	e.Slots = append(e.Slots, sh.Slots...)
	out := sh.Out
	e.Out = writerFunc(func(b []byte) (int, error) {
		for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			p.log.add(line)
			if out != nil {
				fmt.Fprintf(out, "[%s] %s\n", p.Name, line)
			}
		}
		return len(b), nil
	})
	p.Engine = e
	p.reload()
	return p, nil
}

// Close closes the store. Call after Run returns.
func (p *Project) Close() error { return p.Store.Close() }

// Dir is the project folder.
func (p *Project) Dir() string { return p.Cfg.Dir }

func (p *Project) lookup(id string) *task.Task {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[id]
}

// Task returns the task with id, or nil.
func (p *Project) Task(id string) *task.Task { return p.lookup(id) }

// Wake makes the scheduler look again now (after a decision, say).
func (p *Project) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// changed says that something a page shows changed. Don't call it with mu held.
// It reads Name each time: the hub may rename the project after Open.
func (p *Project) changed() {
	if p.onChange != nil {
		p.onChange(p.Name)
	}
}

// Run schedules until ctx is done, then waits for running tasks to stop.
func (p *Project) Run(ctx context.Context) {
	defer p.Track()()
	// Left over if smc stopped in the middle of a review.
	if err := p.Store.InterruptReviews(p.now()); err != nil {
		p.log.add("error: " + err.Error())
	}
	p.Engine.CleanReviews()
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		p.Tick(ctx)
		select {
		case <-ctx.Done():
			p.wg.Wait()
			return
		case <-t.C:
		case <-p.wake:
		}
	}
}

// Tick does one scheduling pass.
func (p *Project) Tick(ctx context.Context) {
	p.reload()
	p.mu.Lock()
	tasks, loadOK := p.tasks, p.loadErr == nil
	p.mu.Unlock()
	p.refreshJira(ctx, tasks, loadOK)
	pause, pauseErr := p.lookAtPause()
	p.startReview(ctx, tasks) // also while paused: I asked for it

	for _, t := range tasks {
		if ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		skip := p.running[t.ID] || p.problems[t.ID] != "" || p.now().Before(p.failed[t.ID].next)
		p.mu.Unlock()
		if skip {
			continue
		}
		s, err := p.Store.Get(t.ID)
		if err != nil {
			p.log.add("error: " + err.Error())
			continue
		}
		if last, ok := p.seen[t.ID]; ok && last != s.State {
			p.changed() // maybe by another process: `smc cancel` in a terminal, say
		}
		p.seen[t.ID] = s.State
		why, err := pipeline.Stale(p.Store, t, s)
		if err != nil {
			p.log.add("error: " + err.Error())
			continue
		}
		jc, err := p.Store.JiraCheck(t.ID)
		if err != nil {
			p.log.add("error: " + err.Error())
			continue
		}
		if why != "" {
			p.Engine.Out.Write([]byte(fmt.Sprintf("%s %s: plan is stale (%s); re-planning\n", time.Now().Format("15:04:05"), t.ID, why)))
			if err := pipeline.Replan(p.Store, s, why); err != nil {
				p.log.add("error: " + err.Error())
				continue
			}
		} else if why := pipeline.JiraBlocked(t, s, jc); why != "" {
			s.StuckFrom, s.State, s.Reason = s.State, state.NeedsMe, why
			s.NeedsMeAt = p.now()
			if err := p.Store.Put(s); err != nil {
				p.log.add("error: " + err.Error())
				continue
			}
			p.Store.Event(t.ID, "state", s.State+": "+why)
			p.Engine.Out.Write([]byte(fmt.Sprintf("%s %s: %s → %s: %s\n", time.Now().Format("15:04:05"), t.ID, s.StuckFrom, s.State, why)))
			continue
		}
		if !p.runnable(t, s, jc) {
			continue
		}
		switch {
		case pauseErr != nil: // it may be paused
		case pause == nil:
			p.start(ctx, t)
		case s.State != state.New: // a task that hasn't started has no timeline
			if err := p.Store.HoldPaused(t.ID, p.now()); err != nil {
				p.log.add("error: " + err.Error())
			}
		}
	}
}

// lookAtPause reads the pause for Tick, and signals a change: it may come from
// `smc pause` in a terminal.
func (p *Project) lookAtPause() (*state.Pause, error) {
	pause, err := p.Store.Paused()
	if err != nil {
		p.log.add("error: " + err.Error())
		return nil, err
	}
	var cur state.Pause
	if pause != nil {
		cur = *pause
	}
	if p.seenHold != nil && *p.seenHold != cur {
		p.changed()
	}
	p.seenHold = &cur
	return pause, nil
}

// refreshJira moves the issues that have a move due and looks again at those
// due for a check, in the background: a slow Jira must not hold up the loop.
// The next pass acts on what it saw.
func (p *Project) refreshJira(ctx context.Context, tasks []*task.Task, loadOK bool) {
	if !p.lockJira() {
		return
	}
	p.mu.Lock()
	problems := p.problems
	p.mu.Unlock()
	moves := p.dueMoves(tasks, loadOK, false)
	var due []*task.Task
	for _, t := range tasks {
		if t.Jira == "" || problems[t.ID] != "" {
			continue
		}
		s, err := p.Store.Get(t.ID)
		if err != nil {
			p.log.add("error: " + err.Error())
			continue
		}
		jc, err := p.Store.JiraCheck(t.ID)
		if err != nil {
			p.log.add("error: " + err.Error())
			continue
		}
		if pipeline.JiraDue(t, s, jc, p.now()) {
			due = append(due, t)
		}
	}
	if len(moves) == 0 && len(due) == 0 {
		p.unlockJira()
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for _, key := range moves {
			p.moveJira(ctx, key)
		}
		failed := false
		for _, t := range due {
			if cur := p.lookup(t.ID); cur == nil || cur.Jira != t.Jira {
				continue // edited meanwhile
			}
			if _, err := p.Engine.CheckJira(ctx, t); err != nil {
				failed = true
				if ctx.Err() != nil {
					break
				}
				p.log.add(fmt.Sprintf("%s: error: %v", t.ID, err))
			}
		}
		p.unlockJira()
		if !failed { // else the same checks are still due: leave them to the next tick
			p.Wake()
		}
	}()
}

// MoveJira moves the issues that have a move due and waits for Jira. It is for
// callers that don't use Run. force ignores the wait after a failed try.
func (p *Project) MoveJira(ctx context.Context, force bool) {
	if !p.lockJira() {
		return
	}
	defer p.unlockJira()
	tasks, err := p.loadTasks()
	for _, key := range p.dueMoves(tasks, err == nil, force) {
		p.moveJira(ctx, key)
	}
}

// lockJira starts a pass over the Jira issues, unless one is running.
func (p *Project) lockJira() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jiraBusy {
		return false
	}
	p.jiraBusy = true
	return true
}

func (p *Project) unlockJira() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jiraBusy = false
}

// dueMoves returns the keys of the issues that have a move to make now.
func (p *Project) dueMoves(tasks []*task.Task, loadOK, force bool) []string {
	var keys []string
	seen := map[string]bool{"": true} // no link
	for _, t := range tasks {
		if seen[t.Jira] {
			continue
		}
		seen[t.Jira] = true
		p.mu.Lock()
		next := p.jiraWait[t.Jira].next
		p.mu.Unlock()
		if !force && p.now().Before(next) {
			continue
		}
		m, err := p.Engine.NextJiraMove(t.Jira, tasks, loadOK)
		switch {
		case err != nil:
			p.log.add("error: " + err.Error())
		case m != nil:
			keys = append(keys, t.Jira)
		default: // a move that waited may not be needed any more
			p.mu.Lock()
			delete(p.jiraWait, t.Jira)
			p.mu.Unlock()
		}
	}
	return keys
}

// moveJira makes the moves due for one issue. If one fails, it waits for the
// next try.
func (p *Project) moveJira(ctx context.Context, key string) {
	tasks, loadErr := p.loadTasks() // as they are now: the issues before this one can take a while
	err := p.Engine.MoveJira(ctx, key, tasks, loadErr == nil)
	if err != nil && ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	_, told := p.jiraWait[key]
	if err == nil {
		delete(p.jiraWait, key)
	} else {
		wait := pipeline.JiraEvery
		if errors.Is(err, jira.ErrUnavailable) {
			wait = pipeline.JiraRetry
		}
		p.jiraWait[key] = jiraWait{next: p.now().Add(wait), err: err.Error()}
	}
	p.mu.Unlock()
	p.changed() // the issue's status, or the note that the move waits
	if err != nil && !told {
		p.Engine.Out.Write([]byte(fmt.Sprintf("%s jira %s: the move is waiting, smc will try again: %v\n", time.Now().Format("15:04:05"), key, err)))
	}
}

func (p *Project) runnable(t *task.Task, s *state.Task, jc *state.JiraCheck) bool {
	if pipeline.JiraWaiting(t, s, jc) && p.now().Sub(jc.At) < pipeline.JiraRetry {
		return false
	}
	switch s.State {
	case state.Done, state.Cancelled, state.NeedsMe:
		return false
	case state.PlanApproval, state.CodeApproval, state.Human:
		if p.autoGate(s.State) {
			return true
		}
		ok, _ := p.Store.HasDecision(t.ID, s.State)
		return ok
	case state.New, state.Planning: // a re-plan waits for the blockers' plans too
		if t.Human {
			return p.blockersPass(t, func(b *state.Task) bool { return b.State == state.Done })
		}
		return p.blockersPass(t, (*state.Task).PlanIsApproved)
	case state.PlanApproved:
		return p.blockersPass(t, func(b *state.Task) bool { return b.State == state.Done })
	}
	return true // mid-pipeline: continue (also after a restart)
}

// autoGate reports whether the gate passes without me.
func (p *Project) autoGate(gate string) bool {
	if gate == state.Human {
		return false // only a human knows that it is done
	}
	if gate == state.CodeApproval {
		return p.Cfg.Approvals.Code == "auto"
	}
	return p.Cfg.Approvals.Plan == "auto"
}

func (p *Project) blockersPass(t *task.Task, ok func(*state.Task) bool) bool {
	for _, id := range t.DependsOn {
		b, err := p.Store.Get(id)
		if err != nil || !ok(b) {
			return false
		}
	}
	return true
}

func (p *Project) start(ctx context.Context, t *task.Task) {
	ctx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	p.running[t.ID] = true
	p.cancels[t.ID] = cancel
	p.mu.Unlock()
	p.changed()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		_, err := p.Engine.Advance(ctx, t)
		broke := err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, pipeline.ErrPaused)
		cancel()
		p.mu.Lock()
		if f := p.failed[t.ID]; broke {
			f.n++
			f.next, f.err = p.now().Add(retryAfter(f.n)), err.Error()
			p.failed[t.ID] = f
			p.log.add(fmt.Sprintf("%s: error: %v (trying again in %s)", t.ID, err, retryAfter(f.n)))
		} else {
			delete(p.failed, t.ID)
		}
		delete(p.running, t.ID)
		delete(p.cancels, t.ID)
		close(p.stopped)
		p.stopped = make(chan struct{})
		p.mu.Unlock()
		p.changed()
		p.Wake() // dependents may be able to move now
	}()
}

// startReview runs the project review I asked for, unless one is running.
func (p *Project) startReview(ctx context.Context, tasks []*task.Task) {
	p.mu.Lock()
	busy := p.reviewing
	p.mu.Unlock()
	if busy || ctx.Err() != nil {
		return
	}
	n, err := p.Store.AskedReview()
	if err != nil {
		p.log.add("error: " + err.Error())
		return
	}
	if n == 0 {
		return
	}
	p.mu.Lock()
	p.reviewing = true
	p.mu.Unlock()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		err := p.Engine.Review(ctx, n, tasks)
		p.mu.Lock()
		p.reviewing = false
		p.mu.Unlock()
		p.changed()
		switch {
		case err == nil:
			p.Wake()
		case ctx.Err() == nil: // no Wake: what is still asked for waits for the next tick
			p.log.add(fmt.Sprintf("review %d: error: %v", n, err))
		}
	}()
}

func (p *Project) loadTasks() ([]*task.Task, error) {
	return task.LoadDir(filepath.Join(config.SMCDir(p.Cfg.Dir), "tasks"))
}

// reload re-reads the task files and checks the graph.
func (p *Project) reload() {
	tasks, err := p.loadTasks()
	byID := map[string]*task.Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	problems := Problems(p.Cfg, tasks)
	same := func(a, b *task.Task) bool { return a.ID == b.ID && a.Hash == b.Hash }
	p.mu.Lock()
	first := p.byID == nil
	changed := !slices.EqualFunc(p.tasks, tasks, same) || errText(p.loadErr) != errText(err)
	p.tasks, p.byID, p.loadErr, p.problems = tasks, byID, err, problems
	p.mu.Unlock()
	if changed && !first {
		p.changed()
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Problems maps each task that can't be scheduled to the reason.
func Problems(cfg *config.Project, tasks []*task.Task) map[string]string {
	byID := map[string]*task.Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	problems := map[string]string{}
	for _, t := range tasks {
		if _, ok := cfg.Repos[t.Repo]; !ok && !t.Human {
			problems[t.ID] = fmt.Sprintf("repo %q is not in project.yaml", t.Repo)
			continue
		}
		for _, d := range t.DependsOn {
			if byID[d] == nil {
				problems[t.ID] = "depends on unknown task " + d
			}
		}
	}
	for id, cycle := range cycles(tasks) {
		problems[id] = "dependency cycle: " + cycle
	}
	return problems
}

// cycles maps every task on a dependency cycle to a description of it.
func cycles(tasks []*task.Task) map[string]string {
	byID := map[string]*task.Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	out := map[string]string{}
	color := map[string]int{} // 0 new, 1 on stack, 2 done
	var stack []string
	var visit func(id string)
	visit = func(id string) {
		color[id] = 1
		stack = append(stack, id)
		if t := byID[id]; t != nil {
			for _, d := range t.DependsOn {
				switch color[d] {
				case 0:
					if byID[d] != nil {
						visit(d)
					}
				case 1:
					i := len(stack) - 1
					for stack[i] != d {
						i--
					}
					desc := strings.Join(append(append([]string(nil), stack[i:]...), d), " → ")
					for _, c := range stack[i:] {
						out[c] = desc
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[id] = 2
	}
	for _, t := range tasks {
		if color[t.ID] == 0 {
			visit(t.ID)
		}
	}
	return out
}

// Snapshot returns the project for the UI.
func (p *Project) Snapshot() Snapshot {
	p.mu.Lock()
	tasks, loadErr, problems := p.tasks, p.loadErr, p.problems
	running := map[string]bool{}
	for k, v := range p.running {
		running[k] = v
	}
	failed := maps.Clone(p.failed)
	p.mu.Unlock()

	snap := Snapshot{Name: p.Name, Dir: p.Cfg.Dir, Log: p.log.lines()}
	if loadErr != nil {
		snap.LoadErr = loadErr.Error()
	}
	snap.Pause, _ = p.Store.Paused() // Tick reports the error
	snap.Review = p.viewReview()
	depth := depths(tasks)
	states := map[string]*state.Task{}
	for _, t := range tasks {
		s, err := p.Store.Get(t.ID)
		if err != nil {
			s = &state.Task{ID: t.ID, State: "error: " + err.Error()}
		}
		states[t.ID] = s
		v := TaskView{Task: t, State: s, Running: running[t.ID], Problem: problems[t.ID], Depth: depth[t.ID]}
		if v.Running {
			snap.Running++
		}
		switch s.State {
		case state.PlanApproval, state.CodeApproval, state.Human:
			v.Decision, _ = p.Store.HasDecision(t.ID, s.State)
			v.NeedsMe = !v.Decision && !p.autoGate(s.State)
		case state.NeedsMe:
			v.NeedsMe = true
		}
		if v.Problem != "" {
			v.NeedsMe = true
		}
		var notes []string
		for _, id := range t.DependsOn {
			if b, err := p.Store.Get(id); err == nil && b.State != state.Done {
				v.Blockers = append(v.Blockers, id)
				if b.State == state.Cancelled {
					notes = append(notes, "blocked by cancelled "+id)
					v.NeedsMe = true
				}
			}
		}
		if f, ok := failed[t.ID]; ok && !v.Running {
			notes = append(notes, "smc failed on it, trying again by itself: "+f.err)
		}
		if pipeline.ChangedLate(t, s) {
			notes = append(notes, "task file changed after coding started; change not applied")
		}
		if t.Jira != "" {
			notes = append(notes, p.viewJira(&v)...)
		} else if t.JiraLink != "" {
			v.Jira = &JiraView{Key: t.JiraLink}
			if p.jiraURL != "" {
				v.Jira.URL = p.jiraURL + "/browse/" + t.JiraLink
			}
		}
		v.Note = strings.Join(notes, "; ")
		snap.Tasks = append(snap.Tasks, v)
	}
	for i := range snap.Tasks { // these need the states of all tasks
		v := &snap.Tasks[i]
		if finished(v.State) {
			continue
		}
		if v.Problem == "" && v.State.State != state.NeedsMe {
			v.HeldBy = heldBy(v.Task, states)
			v.Wait = p.Engine.Waiting(v.Task.ID)
			v.Paused = snap.Pause != nil && !v.Running && p.couldGoOn(v)
		}
		if v.NeedsMe {
			v.Blocks = blocks(v.Task.ID, tasks, states)
		}
	}
	return snap
}

// couldGoOn reports whether a started task has something to do now, if not for
// the pause.
func (p *Project) couldGoOn(v *TaskView) bool {
	switch st := v.State.State; st {
	case state.PlanReview, state.Coding, state.Checks, state.CodeReview, state.Merging:
		return true
	case state.PlanApproval, state.CodeApproval, state.Human:
		return v.Decision || p.autoGate(st)
	case state.Planning, state.PlanApproved:
		return len(v.HeldBy) == 0
	}
	return false
}

// viewJira fills in the Jira part of a linked task's view and returns notes
// about it.
func (p *Project) viewJira(v *TaskView) []string {
	t, s := v.Task, v.State
	v.Jira = &JiraView{Key: t.Jira}
	if p.jiraURL != "" {
		v.Jira.URL = p.jiraURL + "/browse/" + t.Jira
	}
	jc, err := p.Store.JiraCheck(t.ID)
	if err != nil {
		return []string{"can't load the Jira status: " + err.Error()}
	}
	if jc.Key == t.Jira && jc.Issue != nil {
		v.Jira.URL, v.Jira.Status = jc.Issue.URL, jc.Issue.Status
	}
	var notes []string
	if v.JiraWait = pipeline.JiraWaiting(t, s, jc); v.JiraWait {
		notes = append(notes, "waiting for Jira, trying again by itself: "+jc.Err)
	}
	if pipeline.JiraChangedLate(t, s, jc) {
		notes = append(notes, "Jira issue changed after coding started; change not applied")
	}
	if why := pipeline.JiraErrorLate(t, s, jc); why != "" {
		notes = append(notes, "can't read Jira: "+why+"; its status may be old")
	}
	p.mu.Lock()
	why := p.jiraWait[t.Jira].err
	p.mu.Unlock()
	if why != "" && s.Stage > 0 && s.State != state.Cancelled {
		notes = append(notes, "Jira move is waiting, trying again by itself: "+why)
	}
	return notes
}

// depths gives each task the length of its longest dependency chain.
func depths(tasks []*task.Task) map[string]int {
	byID := map[string]*task.Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	memo := map[string]int{}
	var depth func(id string, seen map[string]bool) int
	depth = func(id string, seen map[string]bool) int {
		if d, ok := memo[id]; ok {
			return d
		}
		t := byID[id]
		if t == nil || seen[id] {
			return 0
		}
		seen[id] = true
		best := 0
		for _, dep := range t.DependsOn {
			if byID[dep] != nil {
				if d := depth(dep, seen) + 1; d > best {
					best = d
				}
			}
		}
		delete(seen, id)
		memo[id] = best
		return best
	}
	out := map[string]int{}
	for _, t := range tasks {
		out[t.ID] = depth(t.ID, map[string]bool{})
	}
	return out
}

// SortByDepth orders views for the gantt: by depth, then id.
func SortByDepth(v []TaskView) {
	sort.SliceStable(v, func(i, j int) bool {
		if v[i].Depth != v[j].Depth {
			return v[i].Depth < v[j].Depth
		}
		return v[i].Task.ID < v[j].Task.ID
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

type ring struct {
	mu   sync.Mutex
	buf  []string
	size int
}

func newRing(n int) *ring { return &ring{size: n} }

func (r *ring) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, s)
	if len(r.buf) > r.size {
		r.buf = r.buf[len(r.buf)-r.size:]
	}
}

func (r *ring) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.buf...)
}

var _ io.Writer = writerFunc(nil)
