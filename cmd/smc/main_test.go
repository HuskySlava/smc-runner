package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"smc-runner/internal/bitbucket"
	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/secret"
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

func TestJiraIssueNotConfigured(t *testing.T) {
	err := jiraIssue(filepath.Join(t.TempDir(), "nope.yaml"), "CT-123", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "jira is not configured") {
		t.Fatalf("got %v", err)
	}
}
