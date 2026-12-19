// Package github does PR work through the `gh` CLI and its login.
package github

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"smc-runner/internal/codehost"
	"smc-runner/internal/secret"
)

// GH implements codehost.Host with the gh CLI. Commands run in the repo or worktree
// dir, so gh picks the repo from its git remote.
type GH struct {
	Bin string // default "gh"
}

// timeout ends a gh command that hangs: the task would never move again.
// Overridable in tests.
var timeout = 2 * time.Minute

func (g GH) run(dir, stdin string, args ...string) (string, error) {
	bin := g.Bin
	if bin == "" {
		bin = "gh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = secret.Strip(cmd.Environ()) // gh has its own login
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("no answer in %s, stopped", timeout)
	}
	if err != nil {
		return "", &ghError{args: args, err: err, said: strings.TrimSpace(errb.String())}
	}
	return strings.TrimSpace(out.String()), nil
}

// ghError is a failed gh command.
type ghError struct {
	args []string
	err  error
	said string // gh's own message (stderr)
}

func (e *ghError) Error() string {
	return fmt.Sprintf("gh %s: %v: %s", strings.Join(e.args, " "), e.err, e.said)
}

func (e *ghError) Unwrap() error { return e.err }

// said returns what gh itself wrote about the failure, in lower case. The
// whole error also has the arguments, such as --draft and the PR's title.
func said(err error) string {
	var ge *ghError
	if errors.As(err, &ge) {
		return strings.ToLower(ge.said)
	}
	return ""
}

// Check reports whether gh is installed and logged in.
func (g GH) Check() error {
	_, err := g.run("", "", "auth", "status", "--hostname", "github.com")
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("gh is not installed (brew install gh)")
	}
	if err != nil {
		return fmt.Errorf("gh is not logged in (run gh auth login): %w", err)
	}
	return nil
}

func (g GH) CreateDraftPR(dir, base, branch, title, body string) (int, string, bool, error) {
	args := []string{"pr", "create", "--base", base, "--head", branch, "--title", title, "--body-file", "-"}
	draft := true
	out, err := g.run(dir, body, append(args, "--draft")...)
	if strings.Contains(said(err), "draft") { // not available on this repo
		draft = false
		out, err = g.run(dir, body, args...)
	}
	if strings.Contains(said(err), "already exists") {
		// Restart after creating it: reuse the open PR for the branch.
		out, verr := g.run(dir, "", "pr", "view", branch, "--json", "number,url,isDraft")
		if verr != nil {
			return 0, "", false, err
		}
		var v struct {
			Number  int    `json:"number"`
			URL     string `json:"url"`
			IsDraft bool   `json:"isDraft"`
		}
		if json.Unmarshal([]byte(out), &v) != nil || v.Number == 0 {
			return 0, "", false, err
		}
		return v.Number, v.URL, v.IsDraft, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	url := lastLine(out)
	n, err := prNumber(url)
	return n, url, draft, err
}

func (g GH) Comment(dir string, number int, body string) error {
	_, err := g.run(dir, body+"\n\n"+codehost.Marker, "pr", "comment", strconv.Itoa(number), "--body-file", "-")
	return err
}

func (g GH) MarkReady(dir string, number int) error {
	_, err := g.run(dir, "", "pr", "ready", strconv.Itoa(number))
	return err
}

// HumanComments returns my comments, inline review comments and review bodies
// created after since, minus the tool's own. Other people's are ignored.
func (g GH) HumanComments(dir string, number int, since time.Time) ([]codehost.Comment, error) {
	me, err := g.run(dir, "", "api", "user", "--jq", ".login")
	if err != nil {
		return nil, err
	}
	if me = strings.TrimSpace(me); me == "" {
		return nil, fmt.Errorf("gh did not say who is logged in")
	}
	n := strconv.Itoa(number)
	var all []codehost.Comment
	for _, q := range []struct{ path, jq string }{
		{"repos/{owner}/{repo}/issues/" + n + "/comments", `.[] | {author: .user.login, body, created_at, html_url}`},
		{"repos/{owner}/{repo}/pulls/" + n + "/comments", `.[] | {author: .user.login, body, path, line, created_at, html_url}`},
		{"repos/{owner}/{repo}/pulls/" + n + "/reviews", `.[] | select(.body != "") | {author: .user.login, body, created_at: .submitted_at, html_url}`},
	} {
		out, err := g.run(dir, "", "api", "--paginate", q.path, "--jq", q.jq)
		if err != nil {
			return nil, err
		}
		cs, err := parseComments(out)
		if err != nil {
			return nil, err
		}
		all = append(all, cs...)
	}
	return codehost.FilterHuman(all, me, since), nil
}

func (g GH) Mergeable(dir string, number int) (bool, string, error) {
	out, err := g.run(dir, "", "pr", "view", strconv.Itoa(number), "--json", "mergeable,mergeStateStatus,state")
	if err != nil {
		return false, "", err
	}
	var v struct {
		Mergeable        string `json:"mergeable"`
		MergeStateStatus string `json:"mergeStateStatus"`
		State            string `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return false, "", err
	}
	status := v.State + "/" + v.Mergeable + "/" + v.MergeStateStatus
	return v.State == "OPEN" && v.Mergeable == "MERGEABLE", status, nil
}

func (g GH) SquashMerge(dir string, number int, subject, body string) error {
	_, err := g.run(dir, "", "pr", "merge", strconv.Itoa(number), "--squash", "--subject", subject, "--body", body)
	return err
}

func prNumber(url string) (int, error) {
	i := strings.LastIndex(url, "/pull/")
	if i < 0 {
		return 0, fmt.Errorf("no PR number in %q", url)
	}
	return strconv.Atoi(strings.TrimRight(url[i+len("/pull/"):], "/"))
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func parseComments(jsonLines string) ([]codehost.Comment, error) {
	var out []codehost.Comment
	sc := bufio.NewScanner(strings.NewReader(jsonLines))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var c codehost.Comment
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("parse comment: %w", err)
		}
		out = append(out, c)
	}
	return out, sc.Err()
}
