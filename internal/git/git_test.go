package git

import (
	"os"
	"path/filepath"
	"testing"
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
