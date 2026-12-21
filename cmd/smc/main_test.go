package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"smc-runner/internal/bitbucket"
	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/jira"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/secret"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
	"smc-runner/internal/web"
)

// fakeHost only answers Check.
type fakeHost struct {
	codehost.Host
	err    error
	checks int
}

func (h *fakeHost) Check() error { h.checks++; return h.err }

// newProject builds a project with one repo per origin address. Nothing is
// fetched: origin/main is made locally.
func newProject(t *testing.T, yaml string, origins map[string]string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull) // no insteadOf rewrites
	dir := t.TempDir()
	for name, origin := range origins {
		repo := filepath.Join(dir, name)
		os.MkdirAll(repo, 0o755)
		for _, args := range [][]string{
			{"init", "-q"},
			{"-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
			{"remote", "add", "origin", origin},
			{"update-ref", "refs/remotes/origin/main", "HEAD"},
		} {
			if _, err := git.Run(repo, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	os.MkdirAll(filepath.Join(config.SMCDir(dir), "tasks"), 0o755)
	if err := os.WriteFile(filepath.Join(config.SMCDir(dir), "project.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCheckHostOnce(t *testing.T) {
	dir := newProject(t, "repos:\n  a: {}\n  b: {host: github}\n", map[string]string{
		"a": "https://github.com/me/a.git", "b": "git@work-github:me/b.git",
	})
	gh := &fakeHost{}
	if err := check(dir, codehost.Hosts{codehost.GitHub: gh}); err != nil {
		t.Fatal(err)
	}
	if gh.checks != 1 {
		t.Fatalf("host checked %d times, want once", gh.checks)
	}
}

func TestCheckReportsHosts(t *testing.T) {
	dir := newProject(t, "repos:\n  a: {}\n  b: {}\n  c: {}\n", map[string]string{
		"a": "git@github.com:me/a.git", "b": "git@bitbucket.org:me/b.git", "c": "git@work-github:me/c.git",
	})
	err := check(dir, codehost.Hosts{codehost.GitHub: &fakeHost{err: errors.New("not logged in")}})
	if err == nil {
		t.Fatal("want problems")
	}
	for _, want := range []string{
		"3 problem(s)", "repo b: bitbucket is not supported yet", `repo c: unknown code host "work-github"`, "github: not logged in",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestCheckBitbucket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("smc check must only read, got %s", r.Method)
		}
		if !strings.HasPrefix(r.URL.Path, "/repositories/ws/a") {
			w.WriteHeader(http.StatusNotFound)
		}
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	t.Setenv(secret.BitbucketToken, "tok-should-not-leak")
	hosts := codehost.Hosts{codehost.Bitbucket: bitbucket.Cloud{Email: "me@company.com", Base: srv.URL}}

	if err := check(newProject(t, "repos:\n  a: {}\n", map[string]string{"a": "git@bitbucket.org:ws/a.git"}), hosts); err != nil {
		t.Fatal(err)
	}

	dir := newProject(t, "repos:\n  a: {}\n  b: {}\n", map[string]string{
		"a": "git@bitbucket.org:ws/a.git", "b": "git@bitbucket.org:ws/b.git",
	})
	err := check(dir, hosts)
	if err == nil || !strings.Contains(err.Error(), "1 problem(s)") || !strings.Contains(err.Error(), "repo b: bitbucket: repo or PR not found") {
		t.Errorf("unreadable repo: %v", err)
	}

	t.Setenv(secret.BitbucketToken, "")
	err = check(dir, hosts)
	if err == nil || !strings.Contains(err.Error(), "1 problem(s)") || !strings.Contains(err.Error(), "bitbucket: SMC_BITBUCKET_TOKEN is not set") {
		t.Errorf("missing token: %v", err)
	}
}

func TestHosts(t *testing.T) {
	g := &config.Global{}
	g.Jira.Email = "me@company.com"
	h, err := hosts(g).Get(codehost.Bitbucket)
	if err != nil || h != (bitbucket.Cloud{Email: "me@company.com"}) {
		t.Fatalf("got %+v %v", h, err)
	}
	if _, err := hosts(g).Get(codehost.GitHub); err != nil {
		t.Fatal(err)
	}
}

func TestJiraIssue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("smc jira must only read, got %s", r.Method)
		}
		if strings.HasSuffix(r.URL.Path, "/transitions") {
			io.WriteString(w, `{"transitions":[{"id":"1","name":"Start","to":{"name":"In Progress"}},{"id":"2","name":"Finish","to":{"name":"Done"}}]}`)
			return
		}
		io.WriteString(w, `{"key":"CT-123","fields":{"summary":"Login","description":"Add a page.","status":{"name":"To Do","statusCategory":{"key":"new"}}}}`)
	}))
	defer srv.Close()
	t.Setenv(secret.JiraToken, "tok-should-not-leak")
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("jira:\n  url: "+srv.URL+"\n  email: me@company.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := jiraIssue(cfg, "CT-123", &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"CT-123 - Login", "To Do (new)", srv.URL + "/browse/CT-123", "Add a page.", "In Progress, Done"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("want %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "tok-should-not-leak") {
		t.Errorf("token printed:\n%s", out.String())
	}
}

// fakeJira answers with one title, or err. It can't move issues.
type fakeJira struct {
	jira.Client
	title string
	err   error
	reads int
}

func (f *fakeJira) Issue(_ context.Context, key string) (*jira.Issue, error) {
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	return &jira.Issue{Key: key, Summary: f.title}, nil
}

// movingJira has one issue that can move anywhere.
type movingJira struct {
	jira.Client
	mu     sync.Mutex
	status jira.Status
}

func (f *movingJira) Issue(_ context.Context, key string) (*jira.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &jira.Issue{Key: key, Summary: "T", Status: f.status}, nil
}

func (f *movingJira) Move(_ context.Context, _, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = jira.Status{Name: status, Category: "indeterminate"}
	return nil
}

// `smc run` on one task ends right after the merge: that move must still happen.
func TestRunMovesJiraBeforeItEnds(t *testing.T) {
	dir := newProject(t, "repos:\n  app: {host: github}\njira: {merged_status: Released}\n", nil)
	os.WriteFile(filepath.Join(config.SMCDir(dir), "tasks", "J.md"), []byte("---\nid: J\ntitle: T\nrepo: app\njira: CT-1\n---\n"), 0o644)
	fj := &movingJira{status: jira.Status{Name: "To Do", Category: "new"}}
	sp, err := scheduler.Open(dir, scheduler.Shared{Jira: fj})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	stop := moveJira(context.Background(), sp)
	s := &state.Task{ID: "J", State: state.Done}
	for _, stage := range []int{state.StageCoding, state.StageReview, state.StageMerged} {
		s.Reach(stage)
	}
	if err := sp.Store.Put(s); err != nil {
		t.Fatal(err)
	}
	stop()
	if fj.status.Name != "Released" {
		t.Fatalf("status %q", fj.status.Name)
	}
}

func TestPauseCommands(t *testing.T) {
	dir := newProject(t, "repos:\n  app: {host: github}\n", nil)
	st, err := state.Open(filepath.Join(config.SMCDir(dir), "state.db")) // as `smc serve` has it
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run := func(want bool, text string) {
		t.Helper()
		var out bytes.Buffer
		ok, err := mayRun(&out, st, dir)
		if err != nil || ok != want || !strings.Contains(out.String(), text) || (out.Len() > 0) == want {
			t.Fatalf("mayRun = %v %v, printed %q; want %v, %q", ok, err, out.String(), want, text)
		}
	}
	twice := func(cmd func(io.Writer, string) error) {
		t.Helper()
		for range 2 {
			if err := cmd(io.Discard, dir); err != nil {
				t.Fatal(err)
			}
		}
	}

	run(true, "") // new: running it starts it
	if p, err := st.Paused(); p != nil || err != nil {
		t.Fatalf("still paused: %+v %v", p, err)
	}
	run(true, "")
	twice(pause)
	run(false, "smc resume "+dir)
	run(false, "paused by you since")
	twice(resume)
	run(true, "")
}

func TestReviewCommands(t *testing.T) {
	dir := newProject(t, "repos:\n  app: {host: github}\n", nil)
	st, err := state.Open(filepath.Join(config.SMCDir(dir), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var out bytes.Buffer
	if err := askReview(&out, dir); err != nil || !strings.Contains(out.String(), "review 1 (a running smc picks it up)") {
		t.Fatalf("%v, printed %q", err, out.String())
	}
	if err := askReview(io.Discard, dir); err == nil || !strings.Contains(err.Error(), "review 1 is already asked for") {
		t.Fatalf("got %v", err)
	}
	show := func(wants ...string) {
		t.Helper()
		out.Reset()
		if err := showReview(&out, dir, "1"); err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(out.String(), want) {
				t.Errorf("missing %q in:\n%s", want, out.String())
			}
		}
	}
	show("review 1: asked")
	if strings.Contains(out.String(), "started") || strings.Contains(out.String(), "finding") {
		t.Errorf("it didn't run yet:\n%s", out.String())
	}
	if err := st.StartReview(1, "fable", time.Now()); err != nil {
		t.Fatal(err)
	}
	st.AddRun(state.Run{TaskID: state.ReviewID(1), CostUSD: 1.25})
	if err := st.FinishReview(1, state.ReviewDone, "", "Mostly fits.", []state.Finding{{
		Title: "Token name", Repo: "app", Severity: "high", Files: []state.FindingFile{{Path: "a.go", Line: 12}, {Path: "b.go"}},
		Tasks: []string{"A", "B"}, Problem: "They differ.", Fix: "Use one.",
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	show("review 1: done", "started:", "ended:", "fable", "$1.25", "Mostly fits.", "1 finding(s)",
		"1. high: Token name (repo app, open)", "a.go:12\n", "b.go\n", "tasks: A, B", "They differ.", "Use one.")

	for num, want := range map[string]string{"7": "no review 7", "x": "not a review number"} {
		if err := showReview(io.Discard, dir, num); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", num, err)
		}
	}
}

// `smc run` on a project I paused stops, unless I asked for a review.
func TestRunPausedProjectForReview(t *testing.T) {
	dir := newProject(t, "repos:\n  app: {host: github}\n", nil)
	st, err := state.Open(filepath.Join(config.SMCDir(dir), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run := func(want bool, text string) {
		t.Helper()
		var out bytes.Buffer
		ok, err := mayRunProject(&out, st, dir)
		if err != nil || ok != want || !strings.Contains(out.String(), text) {
			t.Fatalf("got %v %v, printed %q; want %v, %q", ok, err, out.String(), want, text)
		}
	}
	run(true, "") // new: running it starts it
	if err := pause(io.Discard, dir); err != nil {
		t.Fatal(err)
	}
	run(false, "paused by you since")
	if err := askReview(io.Discard, dir); err != nil {
		t.Fatal(err)
	}
	run(true, "only review 1 runs")
	if p, err := st.Paused(); p == nil || err != nil {
		t.Fatalf("the tasks must stay paused: %+v %v", p, err)
	}
}

func TestInitWritesSpec(t *testing.T) {
	dir := t.TempDir()
	if err := initProject(dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(config.SpecPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(b), "\n## ")[1:]
	for i, want := range []string{"What it is", "How the repos fit together", "What matters most", "Out of scope"} {
		if len(parts) != 4 {
			t.Fatalf("%d headings in:\n%s", len(parts), b)
		}
		if lines := strings.Split(strings.TrimSpace(parts[i]), "\n"); lines[0] != want || len(lines) != 2 {
			t.Errorf("want %q with one line under it, got %q", want, lines)
		}
	}

	dir = t.TempDir()
	os.MkdirAll(config.SMCDir(dir), 0o755)
	if err := os.WriteFile(config.SpecPath(dir), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := initProject(dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(config.SpecPath(dir)); string(b) != "mine" {
		t.Fatalf("my spec was changed:\n%s", b)
	}
}

func TestRetryResetsConflictTries(t *testing.T) {
	dir := newProject(t, "repos:\n  app: {host: github}\n", nil)
	st, err := state.Open(filepath.Join(config.SMCDir(dir), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Put(&state.Task{ID: "A", State: state.NeedsMe, StuckFrom: state.Merging, Reason: "x", ConflictTries: 3}); err != nil {
		t.Fatal(err)
	}
	if err := retry(dir, "A", "keep both"); err != nil {
		t.Fatal(err)
	}
	s, err := st.Get("A")
	if err != nil || s.State != state.Merging || s.ConflictTries != 0 || !strings.Contains(s.Feedback, "keep both") || !s.FeedbackFromHuman {
		t.Fatalf("retry: %+v %v", s, err)
	}
}

func TestAddNewProject(t *testing.T) {
	dir := newProject(t, "repos:\n  app: {host: github}\n", nil)
	os.WriteFile(filepath.Join(config.SMCDir(dir), "tasks", "A.md"), []byte("---\nid: A\ntitle: T\nrepo: app\ndepends_on: [X]\n---\nbody\n"), 0o644)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	var out bytes.Buffer
	if err := add(&out, cfg, dir); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"added " + dir, "starts paused", "A: depends on unknown task X"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	if g, err := config.LoadGlobal(cfg); err != nil || len(g.Projects) != 1 || g.Projects[0] != dir {
		t.Fatalf("config: %+v %v", g, err)
	}

	if err := resume(io.Discard, dir); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := add(&out, cfg, dir); err != nil || strings.Contains(out.String(), "paused") {
		t.Fatalf("a started project: %v\n%s", err, out.String())
	}
}

func TestJiraAdd(t *testing.T) {
	for _, title := range []string{
		`Fix: "quotes" & 'colons': #1 --- \ é`, "yes", "123", "- [x] {a}\n---\nrepo: evil", "  spaces  ", "🚀 %d | > *", strings.Repeat("long title ", 40),
	} {
		dir := newProject(t, "repos:\n  app: {host: github}\n", nil)
		path, err := addJiraTask(context.Background(), &fakeJira{title: title}, dir, "CT-123", "")
		if err != nil {
			t.Fatalf("%q: %v", title, err)
		}
		if want := filepath.Join(config.SMCDir(dir), "tasks", "CT-123.md"); path != want {
			t.Fatalf("path = %s, want %s", path, want)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		tk, err := task.Parse(path, b)
		if err != nil {
			t.Fatalf("%v in:\n%s", err, b)
		}
		if tk.ID != "CT-123" || tk.Jira != "CT-123" || tk.Title != title || tk.Repo != "app" || len(tk.DependsOn) != 0 || tk.Body != "" {
			t.Fatalf("got %+v from:\n%s", tk, b)
		}
		if !strings.Contains(string(b), "depends_on: []") {
			t.Fatalf("no depends_on in:\n%s", b)
		}
	}
}

func TestJiraAddRefuses(t *testing.T) {
	const two = "repos:\n  app: {}\n  web: {}\n"
	const other = "---\nid: CT-1\ntitle: T\nrepo: app\n---\nbody\n"
	for _, tc := range []struct {
		name, key, repo string
		file            string // an existing task file with id CT-1
		err             error
		want            string
	}{
		{name: "bad key", key: "ct-1", repo: "app", want: "bad jira key"},
		{name: "no repo", key: "CT-1", want: "[app web]"},
		{name: "unknown repo", key: "CT-1", repo: "nope", want: `"nope" is not in project.yaml`},
		{name: "file exists", key: "CT-1", repo: "app", file: "CT-1.md", want: "already exists"},
		{name: "id exists", key: "CT-1", repo: "app", file: "other.md", want: "task CT-1 already exists"},
		{name: "unreadable", key: "CT-1", repo: "app", err: errors.New("jira CT-1: not found"), want: "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newProject(t, two, nil)
			tasks := filepath.Join(config.SMCDir(dir), "tasks")
			files := 0
			if tc.file != "" {
				files = 1
				os.WriteFile(filepath.Join(tasks, tc.file), []byte(other), 0o644)
			}
			fj := &fakeJira{title: "T", err: tc.err}
			_, err := addJiraTask(context.Background(), fj, dir, tc.key, tc.repo)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if tc.err == nil && fj.reads != 0 {
				t.Errorf("Jira was read before the local checks")
			}
			got, _ := os.ReadDir(tasks)
			if len(got) != files {
				t.Fatalf("a file was written: %v", got)
			}
			if tc.file != "" {
				if b, _ := os.ReadFile(filepath.Join(tasks, tc.file)); string(b) != other {
					t.Fatalf("%s was changed:\n%s", tc.file, b)
				}
			}
		})
	}
}

func TestParseJiraAdd(t *testing.T) {
	want := jiraAddArgs{key: "CT-1", repo: "app", dir: "/p", cfgPath: "cfg"}
	for _, args := range [][]string{
		{"CT-1", "--repo", "app", "--project", "/p"},
		{"-repo", "app", "-project=/p", "CT-1"},
		{"--repo", "app", "CT-1", "--project", "/p"},
	} {
		if got, err := parseJiraAdd(args, "cfg"); err != nil || got != want {
			t.Errorf("%v: got %+v %v", args, got, err)
		}
	}
	if got, err := parseJiraAdd([]string{"CT-1"}, "cfg"); err != nil || got.dir != "." {
		t.Errorf("defaults: got %+v %v", got, err)
	}
	for _, args := range [][]string{{}, {"CT-1", "CT-2"}, {"CT-1", "--nope"}} {
		if _, err := parseJiraAdd(args, "cfg"); err == nil {
			t.Errorf("%v: want an error", args)
		}
	}
}

func TestCheckReportsBadJiraKey(t *testing.T) {
	dir := newProject(t, "repos:\n  a: {}\n", map[string]string{"a": "https://github.com/me/a.git"})
	os.WriteFile(filepath.Join(config.SMCDir(dir), "tasks", "x.md"), []byte("---\nid: X\ntitle: T\nrepo: a\njira: ct-1\n---\nbody\n"), 0o644)
	err := check(dir, codehost.Hosts{codehost.GitHub: &fakeHost{}})
	if err == nil || !strings.Contains(err.Error(), `x.md: bad jira key "ct-1"`) {
		t.Fatalf("got %v", err)
	}
}

// An open page must not hold up Ctrl-C.
func TestStreamsEndOnShutdown(t *testing.T) {
	h, err := (&web.Server{Hub: &scheduler.Hub{}}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newServer(ctx, ln.Addr().String(), h)
	defer srv.Close()
	go srv.Serve(ln)

	client := &http.Client{Timeout: 10 * time.Second} // reading the stream too
	resp, err := client.Get("http://" + ln.Addr().String() + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := bufio.NewReader(resp.Body)
	if line, err := body.ReadString('\n'); err != nil || line != ": connected\n" {
		t.Fatalf("got %q %v", line, err)
	}

	start := time.Now()
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	if err := srv.Shutdown(shutdown); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	io.Copy(io.Discard, body)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the stream ended after %s", d)
	}
}

func TestJiraIssueNotConfigured(t *testing.T) {
	err := jiraIssue(filepath.Join(t.TempDir(), "nope.yaml"), "CT-123", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "jira is not configured") {
		t.Fatalf("got %v", err)
	}
}
