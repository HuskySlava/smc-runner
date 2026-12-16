// Package git wraps the git commands the tool needs. It never touches the
// user's own checkout beyond `fetch` and `worktree` bookkeeping.
package git

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Run runs git in dir and returns trimmed stdout.
func Run(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Fetch updates origin refs.
func Fetch(repo string) error {
	_, err := Run(repo, "fetch", "--prune", "origin")
	return err
}

// AddWorktree creates path on a new branch from origin/base. If the worktree
// already exists (restart), it is reused.
func AddWorktree(repo, path, branch, base string) error {
	if _, err := os.Stat(path); err == nil {
		if _, err := Run(path, "rev-parse", "--is-inside-work-tree"); err == nil {
			return nil
		}
		return fmt.Errorf("%s exists but is not a git worktree", path)
	}
	if _, err := Run(repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		_, err := Run(repo, "worktree", "add", path, branch)
		return err
	}
	_, err := Run(repo, "worktree", "add", "-b", branch, path, "origin/"+base)
	return err
}

// RemoveWorktree deletes the worktree and its local branch.
func RemoveWorktree(repo, path, branch string) error {
	if _, err := os.Stat(path); err == nil {
		if _, err := Run(repo, "worktree", "remove", "--force", path); err != nil {
			return err
		}
	}
	Run(repo, "worktree", "prune")
	if _, err := Run(repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		_, err := Run(repo, "branch", "-D", branch)
		return err
	}
	return nil
}

// CommitAll stages everything and commits. Returns false if nothing changed.
func CommitAll(dir, msg string) (bool, error) {
	if _, err := Run(dir, "add", "-A"); err != nil {
		return false, err
	}
	if _, err := Run(dir, "diff", "--cached", "--quiet"); err == nil {
		return false, nil
	}
	_, err := Run(dir, "commit", "-q", "-m", msg)
	return err == nil, err
}

// Push pushes the branch to origin and sets upstream.
func Push(dir, branch string) error {
	_, err := Run(dir, "push", "-q", "-u", "origin", branch)
	return err
}

// DeleteRemoteBranch removes the branch on origin; missing is fine.
func DeleteRemoteBranch(repo, branch string) error {
	_, err := Run(repo, "push", "-q", "origin", "--delete", branch)
	if err != nil && strings.Contains(err.Error(), "remote ref does not exist") {
		return nil
	}
	return err
}

// DiffStat summarises the branch against origin/base.
func DiffStat(dir, base string) (string, error) {
	return Run(dir, "diff", "--stat", "origin/"+base+"...HEAD")
}

// AheadOf counts commits on HEAD that are not on origin/base.
func AheadOf(dir, base string) (int, error) {
	out, err := Run(dir, "rev-list", "--count", "origin/"+base+"..HEAD")
	if err != nil {
		return 0, err
	}
	var n int
	_, err = fmt.Sscan(out, &n)
	return n, err
}
