package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeProject(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(SMCDir(dir), 0o755)
	if err := os.WriteFile(filepath.Join(SMCDir(dir), "project.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadProjectDefaults(t *testing.T) {
	p, err := LoadProject(writeProject(t, "repos:\n  backend:\n    checks: [go test ./...]\nsteps:\n  code:\n    model: sonnet\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.BaseBranch != "main" || p.Approvals.Plan != "manual" || p.Retries.CodeFix != 3 {
		t.Fatalf("defaults not applied: %+v", p)
	}
	if p.Steps[StepCode].Model != "sonnet" || p.Steps[StepCode].MaxTurns != 100 {
		t.Fatalf("step override/default wrong: %+v", p.Steps[StepCode])
	}
	if p.Steps[StepCommitMessage].Model != "haiku" {
		t.Fatalf("missing step default")
	}
	if p.Repos["backend"].Checks[0] != "go test ./..." {
		t.Fatalf("repos not read")
	}
}

func TestProjectReviewStep(t *testing.T) {
	for yaml, model := range map[string]string{
		"": "fable",
		"steps:\n  project_review:\n    model: opus\n": "opus",
	} {
		p, err := LoadProject(writeProject(t, "repos: {}\n"+yaml))
		if err != nil {
			t.Fatal(err)
		}
		if s := p.Steps[StepProjectReview]; s.Model != model || s.MaxTurns != 60 || s.MaxBudgetUSD != 10 {
			t.Errorf("%q: got %+v", yaml, s)
		}
	}
}

func TestConflictLimit(t *testing.T) {
	for _, c := range []struct {
		yaml string
		want int
	}{
		{"", 3},
		{"retries: {conflicts: 5}\n", 5},
		{"retries: {conflicts: 0}\n", 3},
		{"retries: {conflicts: -1}\n", 3},
	} {
		p, err := LoadProject(writeProject(t, "repos: {}\n"+c.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if p.Retries.Conflicts != c.want {
			t.Errorf("%q: got %d, want %d", c.yaml, p.Retries.Conflicts, c.want)
		}
	}
}

func TestLoadProjectErrors(t *testing.T) {
	for _, y := range []string{"steps:\n  bogus: {}\n", "approvals:\n  plan: maybe\n", "repos: [\n"} {
		if _, err := LoadProject(writeProject(t, y)); err == nil {
			t.Errorf("want error for %q", y)
		}
	}
	if _, err := LoadProject(t.TempDir()); err == nil {
		t.Errorf("want error for missing project.yaml")
	}
}

func TestRepoHost(t *testing.T) {
	p, err := LoadProject(writeProject(t, "repos:\n  a: {host: github}\n  b: {host: bitbucket}\n  c: {}\n"))
	if err != nil || p.Repos["a"].Host != "github" || p.Repos["b"].Host != "bitbucket" || p.Repos["c"].Host != "" {
		t.Fatalf("got %+v %v", p, err)
	}
	_, err = LoadProject(writeProject(t, "repos:\n  app: {host: gitlab}\n"))
	if err == nil || !strings.Contains(err.Error(), "repo app") || !strings.Contains(err.Error(), "gitlab") {
		t.Fatalf("want an error naming the repo and the value, got %v", err)
	}
}

func TestJiraStatuses(t *testing.T) {
	for _, c := range []struct{ yaml, start, review, merged string }{
		{"", "In Progress", "In Review", "off"},
		{"jira: {start_status: ' Doing ', review_status: QA, merged_status: Done}\n", "Doing", "QA", "Done"},
		{"jira: {start_status: off, review_status: \"off\", merged_status: OFF}\n", "off", "off", "off"},
		{"jira: {review_status: ' '}\n", "In Progress", "In Review", "off"},
	} {
		p, err := LoadProject(writeProject(t, "repos: {}\n"+c.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if j := p.Jira; j.StartStatus != c.start || j.ReviewStatus != c.review || j.MergedStatus != c.merged {
			t.Errorf("%q: got %+v", c.yaml, j)
		}
	}
}

func TestLoadGlobalMissing(t *testing.T) {
	g, err := LoadGlobal(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil || g.Claude.Bin != "claude" || g.Limits.UsagePauseAt != 0.6 || g.Limits.MaxParallel != 3 {
		t.Fatalf("got %+v %v", g, err)
	}
}

func TestLoadGlobalUsagePause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for yaml, want := range map[string]float64{
		"limits: {max_parallel: 2}\n":     0.6, // not set
		"limits: {usage_pause_at: 0}\n":   0,   // off: an explicit 0 is kept
		"limits: {usage_pause_at: 0.8}\n": 0.8,
		"limits: {usage_pause_at: 60}\n":  -1, // a percent by mistake
		"limits: {usage_pause_at: -1}\n":  -1,
	} {
		if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		g, err := LoadGlobal(path)
		if want < 0 {
			if err == nil {
				t.Errorf("%q: want an error", yaml)
			}
			continue
		}
		if err != nil || g.Limits.UsagePauseAt != want {
			t.Errorf("%q: got %+v %v, want %v", yaml, g, err, want)
		}
	}
}

func TestLoadGlobalNotifications(t *testing.T) {
	dir := t.TempDir()
	if g, err := LoadGlobal(filepath.Join(dir, "nope.yaml")); err != nil || !g.Notifications.Enabled || g.Notifications.UsageStep != 5 {
		t.Fatalf("missing file: %+v %v", g, err)
	}
	path := filepath.Join(dir, "config.yaml")
	for _, c := range []struct {
		yaml    string
		enabled bool
		step    int
	}{
		{"projects: []\n", true, 5},
		{"notifications:\n", true, 5},
		{"notifications:\n  enabled:\n  usage_step:\n", true, 5},
		{"notifications:\n  enabled: false\n", false, 5},
		{"notifications:\n  usage_step: 0\n", true, 0},
		{"notifications:\n  enabled: true\n  usage_step: 10\n", true, 10},
	} {
		os.WriteFile(path, []byte(c.yaml), 0o644)
		g, err := LoadGlobal(path)
		if err != nil || g.Notifications.Enabled != c.enabled || g.Notifications.UsageStep != c.step {
			t.Errorf("%q: %+v %v", c.yaml, g, err)
		}
	}
	os.WriteFile(path, []byte("notifications:\n  usage_step: -1\n"), 0o644)
	if _, err := LoadGlobal(path); err == nil {
		t.Error("want an error for a negative step")
	}
}

func TestLoadGlobalJira(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	os.WriteFile(path, []byte("jira:\n  url: https://company.atlassian.net\n  email: me@company.com\n"), 0o644)
	g, err := LoadGlobal(path)
	if err != nil || g.Jira.URL != "https://company.atlassian.net" || g.Jira.Email != "me@company.com" {
		t.Fatalf("got %+v %v", g, err)
	}
	os.WriteFile(path, []byte("projects: [/a]\n"), 0o644)
	g, err = LoadGlobal(path)
	if err != nil || g.Jira.URL != "" || g.Jira.Email != "" || g.Claude.Bin != "claude" || g.Limits.MaxParallel != 3 {
		t.Fatalf("without jira: got %+v %v", g, err)
	}
}

func TestBitbucketEmail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, c := range []struct{ yaml, want string }{
		{"jira: {email: jira@x.com}\nbitbucket: {email: ' bb@x.com '}\n", "bb@x.com"},
		{"jira: {email: jira@x.com}\nbitbucket: {email: ' '}\n", "jira@x.com"},
		{"jira: {email: jira@x.com}\n", "jira@x.com"},
		{"projects: [/a]\n", ""},
	} {
		os.WriteFile(path, []byte(c.yaml), 0o644)
		g, err := LoadGlobal(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := g.BitbucketEmail(); got != c.want {
			t.Errorf("%q: got %q, want %q", c.yaml, got, c.want)
		}
	}
}

func TestAddProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.yaml")
	if err := AddProject(path, "/a"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("# my settings\nclaude:\n  bin: claude # keep me\nprojects:\n  - /a\n"), 0o644)
	if err := AddProject(path, "/b"); err != nil {
		t.Fatal(err)
	}
	AddProject(path, "/b") // no duplicates
	g, err := LoadGlobal(path)
	if err != nil || len(g.Projects) != 2 || g.Projects[1] != "/b" {
		t.Fatalf("got %+v %v", g, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "# keep me") {
		t.Fatalf("comments lost:\n%s", b)
	}
}

func TestRepoBaseBranch(t *testing.T) {
	p, err := LoadProject(writeProject(t, "base_branch: master\nrepos:\n  backend:\n    base_branch: dev\n  frontend: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Base("backend"); got != "dev" {
		t.Fatalf("backend base = %q, want dev", got)
	}
	if got := p.Base("frontend"); got != "master" {
		t.Fatalf("frontend base = %q, want the project's", got)
	}
}
