package scheduler

import (
	"context"
	"encoding/json"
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
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
)

type fakeClaude struct {
	mu       sync.Mutex
	inFlight atomic.Int32
	maxSeen  atomic.Int32
	calls    []string
	delay    time.Duration
}

func (f *fakeClaude) Run(_ context.Context, st claude.Step) (*claude.Result, error) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		m := f.maxSeen.Load()
		if n <= m || f.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(f.delay)
	base := filepath.Base(st.LogPath)
	step := strings.TrimSuffix(base[strings.Index(base, "-")+1:], ".jsonl")
	task := filepath.Base(filepath.Dir(st.LogPath))
	f.mu.Lock()
	f.calls = append(f.calls, task+"/"+step)
	f.mu.Unlock()
	r := &claude.Result{SessionID: task + "-" + step, Subtype: "success"}
	switch step {
	case "plan":
		r.Text = "plan for " + task
	case "plan_review", "code_review":
		r.Structured, _ = json.Marshal(map[string]any{"verdict": "approve", "summary": "ok", "comments": []string{}})
	case "code":
		os.WriteFile(filepath.Join(st.Dir, task+".txt"), []byte(task), 0o644)
	case "commit_message":
		r.Structured, _ = json.Marshal(map[string]string{"summary": "Did it"})
	}
	return r, nil
}

// count counts calls of one task/step, e.g. "B/plan".
func (f *fakeClaude) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

// fakeHost merges by pushing the PR's branch to main, so dependents see the code.
type fakeHost struct {
	n        atomic.Int32
	branches sync.Map // PR number → branch
}

func (h *fakeHost) Check() error { return nil }
func (h *fakeHost) CreateDraftPR(_, _, branch, _, _ string) (int, string, bool, error) {
	n := int(h.n.Add(1))
	h.branches.Store(n, branch)
	return n, "https://example/pull/" + string(rune('0'+n)), true, nil
}
func (h *fakeHost) Comment(string, int, string) error { return nil }
func (h *fakeHost) MarkReady(string, int) error       { return nil }
func (h *fakeHost) HumanComments(string, int, time.Time) ([]codehost.Comment, error) {
	return nil, nil
}
func (h *fakeHost) Mergeable(string, int) (bool, string, error) { return true, "OPEN/MERGEABLE", nil }
func (h *fakeHost) SquashMerge(dir string, n int, _, _ string) error {
	b, _ := h.branches.Load(n)
	_, err := git.Run(dir, "push", "-q", "origin", b.(string)+":main")
	return err
}

// newProject makes a started project; newUnstarted one that waits for Start.
func newProject(t *testing.T, approvals string, tasks map[string]string) (string, *fakeClaude, Shared) {
	t.Helper()
	proj, fc, sh := newUnstarted(t, approvals, tasks)
	st, err := state.Open(filepath.Join(config.SMCDir(proj), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Resume(time.Now()); err != nil {
		t.Fatal(err)
	}
	return proj, fc, sh
}

func newUnstarted(t *testing.T, approvals string, tasks map[string]string) (string, *fakeClaude, Shared) {
	t.Helper()
	proj := filepath.Join(t.TempDir(), "proj")
	t.Setenv("GIT_AUTHOR_NAME", "T")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "T")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	os.MkdirAll(proj, 0o755)
	addRepo(t, proj, "app")

	smc := config.SMCDir(proj)
	os.MkdirAll(filepath.Join(smc, "tasks"), 0o755)
	os.WriteFile(filepath.Join(smc, "project.yaml"), []byte("repos:\n  app: {host: github}\napprovals: {plan: "+approvals+", code: "+approvals+"}\n"), 0o644)
	for id, deps := range tasks {
		writeTask(t, proj, id, deps, "Do "+id)
	}
	fc := &fakeClaude{}
	return proj, fc, Shared{Claude: fc, Hosts: codehost.Hosts{codehost.GitHub: &fakeHost{}}, Sleep: func(context.Context, time.Duration) error { return nil }}
}

// addRepo clones a repo with one commit into proj, from a bare origin next to it.
func addRepo(t *testing.T, proj, name string) {
	t.Helper()
	origin := filepath.Join(filepath.Dir(proj), name+".git")
	repo := filepath.Join(proj, name)
	run := func(dir string, args ...string) {
		if _, err := git.Run(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	run(proj, "init", "-q", "--bare", "-b", "main", origin)
	run(proj, "clone", "-q", origin, repo)
	os.WriteFile(filepath.Join(repo, "README"), []byte("x\n"), 0o644)
	run(repo, "add", ".")
	run(repo, "commit", "-q", "-m", "init")
	run(repo, "push", "-q", "origin", "main")
}

func writeTask(t *testing.T, proj, id, deps, body string) {
	t.Helper()
	writeRepoTask(t, proj, "app", id, deps, body)
}

func writeRepoTask(t *testing.T, proj, repo, id, deps, body string) {
	t.Helper()
	src := "---\nid: " + id + "\ntitle: T " + id + "\nrepo: " + repo + "\ndepends_on: [" + deps + "]\n---\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(config.SMCDir(proj), "tasks", id+".md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

// settle ticks until nothing is running and a tick starts nothing new.
func settle(t *testing.T, p *Project) {
	t.Helper()
	for range 50 {
		p.Tick(context.Background())
		p.mu.Lock()
		n := len(p.running)
		p.mu.Unlock()
		p.wg.Wait()
		if n == 0 {
			return
		}
	}
	t.Fatal("did not settle")
}

func states(t *testing.T, p *Project) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, v := range p.Snapshot().Tasks {
		out[v.Task.ID] = v.State.State
		if v.State.State == state.NeedsMe {
			out[v.Task.ID] += ": " + v.State.Reason
		}
	}
	return out
}

func approve(p *Project, id, gate string) {
	p.Store.Decide(state.Decision{TaskID: id, Gate: gate, Approve: true})
}

func TestGanttPlanAheadAndOrder(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A", "C": ""})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	settle(t, p)
	got := states(t, p)
	if got["A"] != state.PlanApproval || got["C"] != state.PlanApproval || got["B"] != state.New {
		t.Fatalf("after first pass: %v", got)
	}

	// Approve A's plan: B plans ahead now, but must not code before A merges.
	approve(p, "A", state.PlanApproval)
	settle(t, p)
	got = states(t, p)
	if got["A"] != state.CodeApproval || got["B"] != state.PlanApproval {
		t.Fatalf("after approving A's plan: %v", got)
	}
	approve(p, "B", state.PlanApproval)
	settle(t, p)
	if got := states(t, p); got["B"] != state.PlanApproved || fc.count("B/code") != 0 {
		t.Fatalf("B must wait for A to merge: %v", got)
	}

	// Merge A: B codes on top of A's code.
	approve(p, "A", state.CodeApproval)
	settle(t, p)
	got = states(t, p)
	if got["A"] != state.Done || got["B"] != state.CodeApproval {
		t.Fatalf("after merging A: %v", got)
	}
	wt, _ := p.Store.Get("B")
	if _, err := os.Stat(filepath.Join(wt.Worktree, "A.txt")); err != nil {
		t.Fatalf("B's worktree should have A's merged code: %v", err)
	}
	approve(p, "B", state.CodeApproval)
	settle(t, p)
	if got := states(t, p); got["B"] != state.Done || got["C"] != state.PlanApproval {
		t.Fatalf("end: %v", got)
	}
}

func TestTimeline(t *testing.T) {
	// D finishes, B waits for A to merge, U can't start before C's plan is approved.
	proj, _, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A, D", "C": "", "D": "", "U": "C"})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	settle(t, p)
	approve(p, "A", state.PlanApproval)
	approve(p, "D", state.PlanApproval)
	settle(t, p)
	approve(p, "D", state.CodeApproval)
	approve(p, "B", state.PlanApproval)
	settle(t, p)
	if got := states(t, p); got["D"] != state.Done || got["B"] != state.PlanApproved || got["U"] != state.New {
		t.Fatalf("states: %v", got)
	}

	tl, err := p.Timeline()
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, ph := range tl.Tasks["D"] {
		if ph.End.IsZero() {
			t.Fatalf("D is done but has an open phase: %+v", ph)
		}
		if ph.Kind != pipeline.KindYou { // there only if this machine is slow
			kinds = append(kinds, ph.Kind)
		}
	}
	if got := strings.Join(kinds, " "); got != "plan review code tests review merge" {
		t.Fatalf("D: %s", got)
	}
	b := tl.Tasks["B"]
	if len(b) == 0 || b[len(b)-1].Kind != pipeline.KindWait || b[len(b)-1].Note != "for A to merge" || !b[len(b)-1].End.IsZero() {
		t.Fatalf("B should wait for A: %+v", b)
	}
	if u, ok := tl.Tasks["U"]; !ok || len(u) != 0 {
		t.Fatalf("U has not started: %+v %v", u, ok)
	}
	if len(tl.Off) != 0 {
		t.Fatalf("no process was recorded, so no gap is known: %+v", tl.Off)
	}
}

func TestTrack(t *testing.T) {
	proj, _, sh := newProject(t, "manual", nil)
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	stop := p.Track()
	ps, _ := p.Store.Processes()
	if len(ps) != 1 {
		t.Fatalf("processes: %+v", ps)
	}

	// Our own last-seen time may be old; we are clearly running.
	p.Store.SeenProcess(ps[0].ID, time.Now().Add(-time.Hour))
	if tl, err := p.Timeline(); err != nil || len(tl.Off) != 0 {
		t.Fatalf("off while running: %+v %v", tl.Off, err)
	}

	stop()
	ps, _ = p.Store.Processes()
	if len(ps) != 1 || ps[0].Seen.Before(ps[0].Start) {
		t.Fatalf("processes after stop: %+v", ps)
	}

	// Now it's somebody else's old row: smc is off.
	p.Store.SeenProcess(ps[0].ID, time.Now().Add(-time.Hour))
	if tl, err := p.Timeline(); err != nil || len(tl.Off) != 1 || !tl.Off[0].End.IsZero() {
		t.Fatalf("want one open gap: %+v %v", tl.Off, err)
	}
}

func TestEditedTaskIsReplanned(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A"})
	p, _ := Open(proj, sh)
	defer p.Close()
	settle(t, p)
	approve(p, "A", state.PlanApproval)
	settle(t, p) // B planned ahead, waiting for my approval
	if fc.count("B/plan") != 1 {
		t.Fatalf("B should be planned once")
	}

	// I change B while its plan waits: B is re-planned from scratch.
	writeTask(t, proj, "B", "A", "Do B, but differently")
	settle(t, p)
	b, _ := p.Store.Get("B")
	if fc.count("B/plan") != 2 || b.PlanVersion != 2 || b.State != state.PlanApproval {
		t.Fatalf("B plans=%d version=%d state=%s", fc.count("B/plan"), b.PlanVersion, b.State)
	}
	ev, _ := p.Store.Events("B", 20)
	found := false
	for _, e := range ev {
		found = found || (e.Kind == "stale" && e.Detail == "task file changed")
	}
	if !found {
		t.Fatalf("want a stale event, got %+v", ev)
	}

	// A new task added while running just shows up.
	writeTask(t, proj, "D", "", "Do D")
	settle(t, p)
	if got := states(t, p); got["D"] != state.PlanApproval {
		t.Fatalf("D: %v", got)
	}
}

func TestBlockerReplanMakesDependentStale(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A"})
	p, _ := Open(proj, sh)
	defer p.Close()
	settle(t, p)
	approve(p, "A", state.PlanApproval)
	settle(t, p)
	approve(p, "B", state.PlanApproval)
	settle(t, p) // A at code approval, B approved and waiting

	// A goes back to planning (say I edited it before... simulate a re-plan).
	a, _ := p.Store.Get("A")
	a.PlanVersion++
	p.Store.Put(a)
	settle(t, p)
	b, _ := p.Store.Get("B")
	if fc.count("B/plan") != 2 || b.State != state.PlanApproval {
		t.Fatalf("B should re-plan after A's plan changed: plans=%d state=%s", fc.count("B/plan"), b.State)
	}
}

// A dependent re-plans once the blocker's new plan is approved, not for every
// version on the way there.
func TestReplanWaitsForBlockerApproval(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": "A"})
	p, _ := Open(proj, sh)
	defer p.Close()
	settle(t, p)
	approve(p, "A", state.PlanApproval)
	settle(t, p) // A at code approval, B's plan waits for me

	// A is planned again and waits for my approval, twice.
	for range 2 {
		a, _ := p.Store.Get("A")
		a.State = state.PlanApproval
		a.PlanVersion++
		p.Store.Put(a)
		settle(t, p)
		settle(t, p)
	}
	b, _ := p.Store.Get("B")
	if fc.count("B/plan") != 1 || b.State != state.Planning {
		t.Fatalf("B must wait for A's approval: plans=%d state=%s", fc.count("B/plan"), b.State)
	}
	for _, v := range p.Snapshot().Tasks {
		if v.Task.ID == "B" && !slices.Equal(v.HeldBy, []string{"A"}) {
			t.Fatalf("B held by %v, want A", v.HeldBy)
		}
	}
	stale := 0
	ev, _ := p.Store.AllEvents("B")
	for _, e := range ev {
		if e.Kind == "stale" {
			stale++
		}
	}
	if stale != 1 {
		t.Fatalf("%d stale events for B, want 1: %+v", stale, ev)
	}

	approve(p, "A", state.PlanApproval)
	settle(t, p)
	b, _ = p.Store.Get("B")
	if fc.count("B/plan") != 2 || b.State != state.PlanApproval || b.BlockerPlans["A"] != 3 {
		t.Fatalf("B should re-plan once A is approved: plans=%d state=%s from %v", fc.count("B/plan"), b.State, b.BlockerPlans)
	}
}

// A tool error must not be tried again on every pass: the step before it may
// have used Claude.
func TestToolErrorBacksOff(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": ""})
	now := time.Now()
	sh.Now = func() time.Time { return now }
	p, _ := Open(proj, sh)
	defer p.Close()
	// The plan can't be saved: a file is where its folder should be.
	plans := filepath.Join(config.SMCDir(proj), "plans")
	if err := os.WriteFile(plans, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ticks := func() {
		for range 5 {
			p.Tick(context.Background())
			p.wg.Wait()
		}
	}
	ticks()
	if n := fc.count("A/plan"); n != 1 {
		t.Fatalf("%d plan steps in the first passes, want 1", n)
	}
	if note := p.Snapshot().Tasks[0].Note; !strings.Contains(note, "smc failed on it") {
		t.Fatalf("note: %q", note)
	}
	now = now.Add(retryAfter(1))
	ticks()
	now = now.Add(retryAfter(1)) // the second wait is longer
	ticks()
	if n := fc.count("A/plan"); n != 2 {
		t.Fatalf("%d plan steps after the first wait, want 2", n)
	}

	// Fixed: the next try works and the wait is forgotten.
	os.Remove(plans)
	now = now.Add(retryAfter(2))
	settle(t, p)
	if got := states(t, p); got["A"] != state.PlanApproval || p.Snapshot().Tasks[0].Note != "" {
		t.Fatalf("after the fix: %v, note %q", got, p.Snapshot().Tasks[0].Note)
	}
}

func TestProblems(t *testing.T) {
	proj, fc, sh := newProject(t, "auto", map[string]string{"A": "B", "B": "A", "C": "X"})
	os.WriteFile(filepath.Join(config.SMCDir(proj), "tasks", "bad.md"), []byte("nope"), 0o644)
	p, _ := Open(proj, sh)
	defer p.Close()
	settle(t, p)
	snap := p.Snapshot()
	if snap.LoadErr == "" || !strings.Contains(snap.LoadErr, "bad.md") {
		t.Fatalf("load error: %q", snap.LoadErr)
	}
	for _, v := range snap.Tasks {
		if v.Problem == "" || !v.NeedsMe {
			t.Fatalf("%s should have a problem: %+v", v.Task.ID, v)
		}
	}
	if len(fc.calls) != 0 {
		t.Fatalf("nothing should run: %v", fc.calls)
	}
}

// newMixedProject has task A in a GitHub repo and task B in a Bitbucket one.
func newMixedProject(t *testing.T) (string, *fakeClaude, Shared) {
	t.Helper()
	proj, fc, sh := newProject(t, "auto", map[string]string{"A": ""})
	addRepo(t, proj, "web")
	os.WriteFile(filepath.Join(config.SMCDir(proj), "project.yaml"),
		[]byte("repos:\n  app: {host: github}\n  web: {host: bitbucket}\napprovals: {plan: auto, code: auto}\n"), 0o644)
	writeRepoTask(t, proj, "web", "B", "", "Do B")
	return proj, fc, sh
}

func TestReposOnDifferentHosts(t *testing.T) {
	proj, _, sh := newMixedProject(t)
	gh, bb := &fakeHost{}, &fakeHost{}
	sh.Hosts = codehost.Hosts{codehost.GitHub: gh, codehost.Bitbucket: bb}
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	settle(t, p)
	if got := states(t, p); got["A"] != state.Done || got["B"] != state.Done {
		t.Fatalf("got %v", got)
	}
	for want, h := range map[string]*fakeHost{"smc/A": gh, "smc/B": bb} {
		if b, _ := h.branches.Load(1); h.n.Load() != 1 || b != want {
			t.Fatalf("host should see only the PR of %s: %d PR(s), first %v", want, h.n.Load(), b)
		}
	}
}

func TestUnsupportedHostLeavesOtherReposAlone(t *testing.T) {
	proj, fc, sh := newMixedProject(t) // no Bitbucket client
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	settle(t, p)
	got := states(t, p)
	if got["A"] != state.Done || !strings.HasPrefix(got["B"], state.NeedsMe) || !strings.Contains(got["B"], "not supported yet") {
		t.Fatalf("got %v", got)
	}
	if fc.count("B/plan") != 0 {
		t.Fatal("B must not be planned")
	}
}

// Steps that wait for the project's own limit must leave the global slots to
// other projects.
func TestProjectLimitLeavesGlobalSlots(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": "", "C": ""})
	cfg := filepath.Join(config.SMCDir(proj), "project.yaml")
	b, _ := os.ReadFile(cfg)
	if err := os.WriteFile(cfg, append(b, "max_parallel: 1\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	global := pipeline.NewLimiter(3)
	sh.Slots = []pipeline.Limiter{global}
	fc.delay = 300 * time.Millisecond
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.Tick(context.Background())
	for deadline := time.Now().Add(10 * time.Second); fc.inFlight.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no step started")
		}
	}
	time.Sleep(50 * time.Millisecond) // the other two reach their wait
	if n := global.InUse(); n != 1 {
		t.Fatalf("%d global slots taken while one step runs, want 1", n)
	}
	settle(t, p)
	if fc.maxSeen.Load() != 1 {
		t.Fatalf("%d steps at once, want 1", fc.maxSeen.Load())
	}
}

func TestHubSharesGlobalLimit(t *testing.T) {
	var dirs []string
	var fc *fakeClaude
	sh := Shared{}
	for range 2 {
		proj, f, s := newProject(t, "auto", map[string]string{"A": "", "B": "", "C": ""})
		dirs = append(dirs, proj)
		if fc == nil {
			fc, sh = f, s
		}
	}
	fc.delay = 20 * time.Millisecond
	sh.Slots = []pipeline.Limiter{pipeline.NewLimiter(2)}
	h := &Hub{Shared: sh}
	ctx, cancel := context.WithCancel(context.Background())
	h.Start(ctx, dirs)
	if len(h.Projects()) != 2 || h.Projects()[0].Name == h.Projects()[1].Name {
		t.Fatalf("projects: %d, names must be unique", len(h.Projects()))
	}
	deadline := time.Now().Add(20 * time.Second)
	done := 0
	for time.Now().Before(deadline) && done < 6 {
		done = 0
		for _, p := range h.Projects() {
			for _, s := range states(t, p) {
				if s == state.Done {
					done++
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if done != 6 {
		for _, p := range h.Projects() {
			t.Errorf("%s: %v", p.Name, states(t, p))
		}
	}
	cancel()
	h.Wait()
	if m := fc.maxSeen.Load(); m > 2 || m < 2 {
		t.Fatalf("max concurrent AI steps = %d, want 2", m)
	}
}

func TestChanged(t *testing.T) {
	proj, _, sh := newProject(t, "manual", map[string]string{"A": ""})
	var p *Project
	var mu sync.Mutex
	var calls []int // how many tasks were running at each call
	sh.Changed = func(name string) {
		if name != "proj" {
			t.Errorf("changed %q", name)
		}
		p.mu.Lock() // must be free
		n := len(p.running)
		p.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, n)
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(calls)
	}
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if count() != 0 {
		t.Fatal("opening is not a change")
	}

	// Without the store's own signals, these are left: the task's start and
	// stop, and between them the start and end of the plan and its review.
	p.Store.OnChange = nil
	p.Tick(context.Background())
	p.wg.Wait()
	if !slices.Equal(calls, []int{1, 1, 1, 1, 1, 0}) {
		t.Fatalf("running at each signal: %v, want the start, two per step, and the stop", calls)
	}
	p.Store.OnChange = p.changed
	settle(t, p)

	expect := func(what string, want bool, do func() error) {
		t.Helper()
		before := count()
		if err := do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := count() > before; got != want {
			t.Fatalf("%s: signalled = %v, want %v", what, got, want)
		}
	}
	tick := func() error { p.Tick(context.Background()); return nil }
	reload := func() error { p.reload(); return nil }

	expect("idle tick", false, tick)
	expect("heartbeat", false, func() error { return p.Store.SeenProcess(1, time.Now()) })
	expect("decide", true, func() error { return p.Decide("A", true, "", "") })
	settle(t, p)

	s, _ := p.Store.Get("A")
	s.State, s.StuckFrom, s.Reason = state.NeedsMe, state.CodeApproval, "x"
	p.Store.Put(s)
	settle(t, p)
	expect("retry", true, func() error { return p.Retry("A", "") })
	settle(t, p)
	expect("cancel", true, func() error { return p.Cancel("A") })
	settle(t, p)

	// `smc` in a terminal writes to the store from another process.
	other, err := state.Open(filepath.Join(config.SMCDir(proj), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for _, st := range []string{state.CodeApproval, state.Cancelled} {
		s.State = st
		if err := other.Put(s); err != nil {
			t.Fatal(err)
		}
		expect("tick after "+st+" from a terminal", true, tick)
		expect("the tick after that", false, tick)
	}

	file := filepath.Join(config.SMCDir(proj), "tasks", "B.md")
	writeTask(t, proj, "B", "", "Do B")
	expect("file added", true, reload)
	expect("nothing new", false, reload)
	writeTask(t, proj, "B", "", "Do B differently")
	expect("file edited", true, reload)
	os.WriteFile(file, []byte("nope"), 0o644)
	expect("file broken", true, reload)
	expect("still broken", false, reload)
	os.WriteFile(file, []byte("---\nnope"), 0o644)
	expect("broken in another way", true, reload)
	writeTask(t, proj, "B", "", "Do B")
	expect("file fixed", true, reload)
	os.Remove(file)
	expect("file removed", true, reload)
}

func TestRetryResetsConflictTries(t *testing.T) {
	proj, _, sh := newProject(t, "auto", map[string]string{"A": ""})
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Store.Put(&state.Task{ID: "A", State: state.NeedsMe, StuckFrom: state.Merging, Reason: "x", ConflictTries: 3}); err != nil {
		t.Fatal(err)
	}
	if err := p.Retry("A", "keep both"); err != nil {
		t.Fatal(err)
	}
	s, err := p.Store.Get("A")
	if err != nil || s.State != state.Merging || s.ConflictTries != 0 || !strings.Contains(s.Feedback, "keep both") || !s.FeedbackFromHuman {
		t.Fatalf("retry: %+v %v", s, err)
	}
}

func TestActions(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": ""})
	p, _ := Open(proj, sh)
	defer p.Close()
	settle(t, p)

	// Edit the plan and decline without a message: the fix gets my edits.
	if err := p.Decide("A", false, "", "my edited plan"); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	if fc.count("A/plan") != 2 {
		t.Fatalf("plan should be redone after decline")
	}
	if err := p.Retry("A", ""); err == nil {
		t.Fatal("retry should fail when not stuck")
	}
	if err := p.Decide("A", true, "", ""); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	if err := p.Cancel("A"); err != nil {
		t.Fatal(err)
	}
	if got := states(t, p); got["A"] != state.Cancelled {
		t.Fatalf("got %v", got)
	}

	// Stuck → retry with a hint.
	s, _ := p.Store.Get("A")
	s.State, s.StuckFrom, s.Reason = state.NeedsMe, state.CodeApproval, "x"
	p.Store.Put(s)
	if err := p.Retry("A", "try harder"); err != nil {
		t.Fatal(err)
	}
	s, _ = p.Store.Get("A")
	if s.State != state.CodeApproval || !strings.Contains(s.Feedback, "try harder") {
		t.Fatalf("retry: %+v", s)
	}
}

// A human task waits for its blockers to be merged, then for me to mark it
// done; only then the tasks after it start, even their plans.
func TestHumanTask(t *testing.T) {
	proj, fc, sh := newProject(t, "manual", map[string]string{"A": "", "B": "H"})
	src := "---\nid: H\ntitle: Apply\nhuman: true\ndepends_on: [A]\n---\nApply the migration.\n"
	if err := os.WriteFile(filepath.Join(config.SMCDir(proj), "tasks", "H.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Open(proj, sh)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	settle(t, p)
	if got := states(t, p); got["A"] != state.PlanApproval || got["H"] != state.New || got["B"] != state.New {
		t.Fatalf("first pass: %v", got)
	}
	if err := p.MarkDone("H"); err == nil {
		t.Fatal("H can't be marked done before its turn")
	}
	if len(Problems(p.Cfg, p.tasks)) != 0 {
		t.Fatalf("a human task needs no repo: %v", Problems(p.Cfg, p.tasks))
	}

	// A's plan is approved: that is not enough for a human to start.
	approve(p, "A", state.PlanApproval)
	settle(t, p)
	if got := states(t, p); got["A"] != state.CodeApproval || got["H"] != state.New {
		t.Fatalf("after A's plan: %v", got)
	}
	approve(p, "A", state.CodeApproval)
	settle(t, p)
	if got := states(t, p); got["A"] != state.Done || got["H"] != state.Human || got["B"] != state.New || fc.count("B/plan") != 0 {
		t.Fatalf("after A merged: %v, B plans %d", got, fc.count("B/plan"))
	}
	for _, v := range p.Snapshot().Tasks {
		switch v.Task.ID {
		case "H":
			if !v.NeedsMe || v.Blocks != 1 {
				t.Fatalf("H should need me and block B: %+v", v)
			}
		case "B":
			if !slices.Equal(v.HeldBy, []string{"H"}) {
				t.Fatalf("B held by %v, want H", v.HeldBy)
			}
		}
	}
	if err := p.Decide("H", true, "", ""); err == nil {
		t.Fatal("a human task is marked done, not approved")
	}
	if err := p.MarkDone("A"); err == nil {
		t.Fatal("only a human task can be marked done")
	}

	if err := p.MarkDone("H"); err != nil {
		t.Fatal(err)
	}
	settle(t, p)
	if got := states(t, p); got["H"] != state.Done || got["B"] != state.PlanApproval {
		t.Fatalf("after H was marked done: %v", got)
	}
}
