// Package github does PR work through the `gh` CLI and its login.
package github

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Marker tags comments the tool posts, so they are never read back as my
// feedback (the tool posts as me, so the author can't tell them apart).
const Marker = "<!-- smc-runner -->"

// Comment is a PR comment from me.
type Comment struct {
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	Path      string    `json:"path"` // set for inline review comments
	Line      int       `json:"line"`
	CreatedAt time.Time `json:"created_at"`
	URL       string    `json:"html_url"`
}

// Host is what the pipeline needs from a code host. Bitbucket can implement
// it later.
type Host interface {
	// CreateDraftPR opens a draft PR, or a normal one where drafts are not
	// available (free private repos); draft says which.
	CreateDraftPR(dir, base, branch, title, body string) (number int, url string, draft bool, err error)
	Comment(dir string, number int, body string) error
	MarkReady(dir string, number int) error
	HumanComments(dir string, number int, since time.Time) ([]Comment, error)
	Mergeable(dir string, number int) (ok bool, status string, err error)
	SquashMerge(dir string, number int, subject, body string) error
}

// GH implements Host with the gh CLI. Commands run in the repo or worktree
// dir, so gh picks the repo from its git remote.
type GH struct {
	Bin string // default "gh"
}

func (g GH) run(dir, stdin string, args ...string) (string, error) {
	bin := g.Bin
	if bin == "" {
		bin = "gh"
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gh %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (g GH) CreateDraftPR(dir, base, branch, title, body string) (int, string, bool, error) {
	args := []string{"pr", "create", "--base", base, "--head", branch, "--title", title, "--body-file", "-"}
	draft := true
	out, err := g.run(dir, body, append(args, "--draft")...)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "draft") {
		draft = false
		out, err = g.run(dir, body, args...)
	}
	if err != nil && strings.Contains(err.Error(), "already exists") {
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
	_, err := g.run(dir, body+"\n\n"+Marker, "pr", "comment", strconv.Itoa(number), "--body-file", "-")
	return err
}

func (g GH) MarkReady(dir string, number int) error {
	_, err := g.run(dir, "", "pr", "ready", strconv.Itoa(number))
	return err
}

// HumanComments returns my comments, inline review comments and review bodies
// created after since, minus the tool's own. Other people's are ignored.
func (g GH) HumanComments(dir string, number int, since time.Time) ([]Comment, error) {
	me, err := g.run(dir, "", "api", "user", "--jq", ".login")
	if err != nil {
		return nil, err
	}
	if me = strings.TrimSpace(me); me == "" {
		return nil, fmt.Errorf("gh did not say who is logged in")
	}
	n := strconv.Itoa(number)
	var all []Comment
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
	return filterHuman(all, me, since), nil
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

func parseComments(jsonLines string) ([]Comment, error) {
	var out []Comment
	sc := bufio.NewScanner(strings.NewReader(jsonLines))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var c Comment
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("parse comment: %w", err)
		}
		out = append(out, c)
	}
	return out, sc.Err()
}

// filterHuman keeps only my own comments. They reach the coding AI as orders
// from the task's owner, and on a public repo anyone can comment.
func filterHuman(cs []Comment, me string, since time.Time) []Comment {
	var out []Comment
	for _, c := range cs {
		if !strings.EqualFold(c.Author, me) || strings.Contains(c.Body, Marker) || !c.CreatedAt.After(since) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// Format renders comments as feedback for the AI.
func Format(cs []Comment) string {
	var b strings.Builder
	for _, c := range cs {
		if c.Path != "" {
			fmt.Fprintf(&b, "- %s:%d: %s\n", c.Path, c.Line, c.Body)
		} else {
			fmt.Fprintf(&b, "- %s\n", c.Body)
		}
	}
	return b.String()
}
