package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"smc-runner/internal/codehost"
	"smc-runner/internal/config"
	"smc-runner/internal/git"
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
