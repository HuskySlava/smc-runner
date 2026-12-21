// Package git wraps the git commands the tool needs. It never touches the
// user's own checkout beyond `fetch` and `worktree` bookkeeping.
package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"smc-runner/internal/secret"
)

// Worktrees of one repo share its .git: fetch, worktree add/remove and push
// all write there and fail on each other's lock files. They run one at a
// time per repo (per process).
var (
	repoLocks  sync.Map // common git dir → *sync.Mutex
	commonDirs sync.Map // dir → common git dir
)

func lockRepo(dir string) (unlock func(), err error) {
	key, ok := commonDirs.Load(dir)
	if !ok {
		out, err := Run(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return nil, err
		}
		key, _ = commonDirs.LoadOrStore(dir, out)
	}
	m, _ := repoLocks.LoadOrStore(key, &sync.Mutex{})
	m.(*sync.Mutex).Lock()
	return m.(*sync.Mutex).Unlock, nil
}

// timeout ends a git command that hangs (a dead network, a question nobody
// can answer): it would hold the repo's lock, and every task of the repo with
// it. Overridable in tests.
var timeout = 10 * time.Minute

// Run runs git in dir and returns trimmed stdout.
func Run(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second // what git started (ssh, a hook) may hold the output open
	// Git hooks are repo code: keep smc's tokens from them. Nobody is there to
	// type a password either: fail instead of asking.
	cmd.Env = append(secret.Strip(cmd.Environ()), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", fmt.Errorf("git %s: no answer in %s, stopped", strings.Join(args, " "), timeout)
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Fetch updates origin refs.
func Fetch(repo string) error {
	unlock, err := lockRepo(repo)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = Run(repo, "fetch", "--prune", "origin")
	return err
}

// AddWorktree creates path on a new branch from origin/base. If the worktree
// already exists (restart), it is reused.
func AddWorktree(repo, path, branch, base string) error {
	unlock, err := lockRepo(repo)
	if err != nil {
		return err
	}
	defer unlock()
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
	_, err = Run(repo, "worktree", "add", "--no-track", "-b", branch, path, "origin/"+base)
	return err
}

// RemoveWorktree deletes the worktree and its local branch.
func RemoveWorktree(repo, path, branch string) error {
	unlock, err := lockRepo(repo)
	if err != nil {
		return err
	}
	defer unlock()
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

// AddDetached creates path at origin/base, on no branch.
func AddDetached(repo, path, base string) error {
	unlock, err := lockRepo(repo)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = Run(repo, "worktree", "add", "--detach", path, "origin/"+base)
	return err
}

// RemoveDetached deletes a worktree made by AddDetached, also a half-made one,
// which `git worktree remove` refuses.
func RemoveDetached(repo, path string) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	unlock, err := lockRepo(repo)
	if err != nil {
		return err
	}
	defer unlock()
	Run(repo, "worktree", "unlock", path) // a killed `worktree add` leaves it locked, and prune skips it then
	_, err = Run(repo, "worktree", "prune")
	return err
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

// Push pushes the branch to origin (no upstream config: that would write
// the shared .git/config).
func Push(dir, branch string) error {
	unlock, err := lockRepo(dir)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = Run(dir, "push", "-q", "origin", branch)
	return err
}

// DeleteRemoteBranch removes the branch on origin; missing is fine.
func DeleteRemoteBranch(repo, branch string) error {
	unlock, err := lockRepo(repo)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = Run(repo, "push", "-q", "origin", "--delete", branch)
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

// IsAncestor reports whether origin/base is already in HEAD.
func IsAncestor(dir, base string) (bool, error) {
	_, err := Run(dir, "merge-base", "--is-ancestor", "origin/"+base, "HEAD")
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "exit status 1") {
		return false, nil
	}
	return false, err
}

// MergeBase merges origin/base into HEAD. On conflict it leaves the merge in
// progress and returns the conflicted files.
func MergeBase(dir, base string) (conflicts []string, err error) {
	_, err = Run(dir, "merge", "--no-edit", "-q", "origin/"+base)
	if err == nil {
		return nil, nil
	}
	files, ferr := ConflictedFiles(dir)
	if ferr != nil || len(files) == 0 {
		return nil, err
	}
	return files, nil
}

// ConflictedFiles lists unmerged paths.
func ConflictedFiles(dir string) ([]string, error) {
	out, err := Run(dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// HasConflictMarkers reports files that still contain conflict markers. Only
// the start and end markers count: a line of "=======" alone is also a heading
// underline in Markdown and reStructuredText.
func HasConflictMarkers(dir string, files []string) []string {
	var bad []string
	for _, f := range files {
		b, err := os.ReadFile(dir + "/" + f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") {
				bad = append(bad, f)
				break
			}
		}
	}
	return bad
}

// AbortMerge abandons an in-progress merge.
func AbortMerge(dir string) error {
	_, err := Run(dir, "merge", "--abort")
	return err
}

// FinishMerge stages everything and concludes the in-progress merge.
func FinishMerge(dir string) error {
	if _, err := Run(dir, "add", "-A"); err != nil {
		return err
	}
	_, err := Run(dir, "commit", "-q", "--no-edit")
	return err
}

// MergeInProgress reports an unfinished merge (e.g. after a crash).
func MergeInProgress(dir string) bool {
	_, err := Run(dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
	return err == nil
}
