package git

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/secret"
)

// setup makes a bare origin with one commit on main and a clone of it.
func setup(t *testing.T) (repo string) {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	repo = filepath.Join(root, "repo")
	mustRun(t, root, "init", "-q", "--bare", "-b", "main", origin)
	mustRun(t, root, "clone", "-q", origin, repo)
	mustRun(t, repo, "config", "user.email", "t@example.com")
	mustRun(t, repo, "config", "user.name", "T")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)
	mustRun(t, repo, "add", ".")
	mustRun(t, repo, "commit", "-q", "-m", "init")
	mustRun(t, repo, "push", "-q", "origin", "main")
	return repo
}

func mustRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := Run(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWorktreeLifecycle(t *testing.T) {
	repo := setup(t)
	wt := filepath.Join(t.TempDir(), "wt", "SA-1")
	if err := Fetch(repo); err != nil {
		t.Fatal(err)
	}
	if err := AddWorktree(repo, wt, "smc/SA-1", "main"); err != nil {
		t.Fatal(err)
	}
	if err := AddWorktree(repo, wt, "smc/SA-1", "main"); err != nil {
		t.Fatalf("re-adding should reuse: %v", err)
	}

	if changed, err := CommitAll(wt, "nothing"); err != nil || changed {
		t.Fatalf("empty commit: %v %v", changed, err)
	}
	os.WriteFile(filepath.Join(wt, "b.txt"), []byte("b\n"), 0o644)
	if changed, err := CommitAll(wt, "add b"); err != nil || !changed {
		t.Fatalf("commit: %v %v", changed, err)
	}
	if n, err := AheadOf(wt, "main"); err != nil || n != 1 {
		t.Fatalf("ahead: %d %v", n, err)
	}
	if stat, err := DiffStat(wt, "main"); err != nil || stat == "" {
		t.Fatalf("diffstat: %q %v", stat, err)
	}
	if err := Push(wt, "smc/SA-1"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRemoteBranch(repo, "smc/SA-1"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRemoteBranch(repo, "smc/SA-1"); err != nil {
		t.Fatalf("deleting a missing branch should be fine: %v", err)
	}
	if err := RemoveWorktree(repo, wt, "smc/SA-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree should be gone")
	}
	if _, err := Run(repo, "rev-parse", "--verify", "--quiet", "refs/heads/smc/SA-1"); err == nil {
		t.Fatalf("branch should be gone")
	}
}

func TestDetachedWorktree(t *testing.T) {
	repo := setup(t)
	mustRun(t, repo, "commit", "-q", "--allow-empty", "-m", "dev")
	mustRun(t, repo, "push", "-q", "origin", "HEAD:dev")
	mustRun(t, repo, "reset", "-q", "--hard", "origin/main")
	wt := filepath.Join(t.TempDir(), "review", "1", "repo")
	gone := func() {
		t.Helper()
		if _, err := os.Stat(wt); !os.IsNotExist(err) {
			t.Fatalf("still there: %v", err)
		}
		if out := mustRun(t, repo, "worktree", "list"); strings.Contains(out, "\n") {
			t.Fatalf("still listed:\n%s", out)
		}
	}
	for _, breakIt := range []func(){
		func() {},
		func() { os.Remove(filepath.Join(wt, ".git")) },     // half-made
		func() { mustRun(t, repo, "worktree", "lock", wt) }, // as a killed `worktree add` leaves it
	} {
		if err := AddDetached(repo, wt, "dev"); err != nil {
			t.Fatal(err)
		}
		if got, want := mustRun(t, wt, "rev-parse", "HEAD"), mustRun(t, repo, "rev-parse", "origin/dev"); got != want {
			t.Fatalf("at %s, want %s", got, want)
		}
		if got := mustRun(t, wt, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
			t.Fatalf("on branch %s", got)
		}
		breakIt()
		if err := RemoveDetached(repo, wt); err != nil {
			t.Fatal(err)
		}
		gone()
	}
	if err := RemoveDetached(repo, wt); err != nil {
		t.Fatalf("removing a missing one should be fine: %v", err)
	}
}

func TestHooksDontGetSecrets(t *testing.T) {
	repo := setup(t)
	t.Setenv(secret.JiraToken, "tok-should-not-leak")
	t.Setenv(secret.BitbucketToken, "tok-should-not-leak")
	t.Setenv("SMC_TEST_PLAIN", "still-here")
	rec := filepath.Join(t.TempDir(), "env")
	hooks := filepath.Join(repo, ".git", "hooks")
	mustRun(t, repo, "config", "core.hooksPath", hooks) // whatever the global config says
	os.MkdirAll(hooks, 0o755)
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nenv > '"+rec+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644)
	if changed, err := CommitAll(repo, "add b"); err != nil || !changed {
		t.Fatalf("commit: %v %v", changed, err)
	}
	b, err := os.ReadFile(rec)
	if err != nil || !strings.Contains(string(b), "SMC_TEST_PLAIN=still-here") {
		t.Fatalf("the hook should run with the rest of the environment: %v\n%s", err, b)
	}
	if strings.Contains(string(b), "tok-should-not-leak") {
		t.Fatalf("token reached the hook:\n%s", b)
	}
}

func TestHangingGitIsStopped(t *testing.T) {
	old := timeout
	timeout = 300 * time.Millisecond
	defer func() { timeout = old }()
	start := time.Now()
	_, err := Run(t.TempDir(), "-c", "alias.hang=!sleep 20", "hang")
	if err == nil || !strings.Contains(err.Error(), "no answer") || time.Since(start) > 10*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

func TestConflictMarkers(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"clean.md": "Title\n=======\n\ntext\n",
		"start.go": "a\n<<<<<<< HEAD\nb\n",
		"end.go":   "a\n=======\nb\n>>>>>>> origin/main\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bad := HasConflictMarkers(dir, []string{"clean.md", "start.go", "end.go", "gone.go"})
	if !slices.Equal(bad, []string{"start.go", "end.go"}) {
		t.Fatalf("got %v", bad)
	}
}

func TestMergeConflict(t *testing.T) {
	repo := setup(t)
	wt := filepath.Join(t.TempDir(), "wt")
	Fetch(repo)
	if err := AddWorktree(repo, wt, "smc/X", "main"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(wt, "a.txt"), []byte("mine\n"), 0o644)
	CommitAll(wt, "mine")

	// Someone else changes the same line on main.
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("theirs\n"), 0o644)
	mustRun(t, repo, "commit", "-qam", "theirs")
	mustRun(t, repo, "push", "-q", "origin", "main")
	Fetch(wt)

	if ok, err := IsAncestor(wt, "main"); err != nil || ok {
		t.Fatalf("main should not be in the branch: %v %v", ok, err)
	}
	files, err := MergeBase(wt, "main")
	if err != nil || len(files) != 1 || files[0] != "a.txt" {
		t.Fatalf("want conflict on a.txt, got %v %v", files, err)
	}
	if bad := HasConflictMarkers(wt, files); len(bad) != 1 {
		t.Fatalf("markers: %v", bad)
	}
	os.WriteFile(filepath.Join(wt, "a.txt"), []byte("mine and theirs\n"), 0o644)
	if bad := HasConflictMarkers(wt, files); len(bad) != 0 {
		t.Fatalf("markers should be gone: %v", bad)
	}
	if err := FinishMerge(wt); err != nil {
		t.Fatal(err)
	}
	if ok, _ := IsAncestor(wt, "main"); !ok {
		t.Fatalf("main should now be in the branch")
	}
}
