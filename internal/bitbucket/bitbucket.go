// Package bitbucket does PR work on Bitbucket Cloud through its REST API.
package bitbucket

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"smc-runner/internal/codehost"
	"smc-runner/internal/secret"
)

const (
	apiBase  = "https://api.bitbucket.org/2.0"
	scopes   = "read:repository:bitbucket, read:pullrequest:bitbucket, write:pullrequest:bitbucket"
	maxPages = 100 // guards against a list that never ends
)

// Cloud implements codehost.Host for Bitbucket Cloud. The repo comes from the
// dir's origin, the token from the environment on each request.
type Cloud struct {
	Email string // Atlassian account that owns the token
	Base  string // default: the real API

	// After an unclear merge: how often to look again, and for how long.
	Poll time.Duration // default 2s
	Wait time.Duration // default 1m
}

var (
	_ codehost.Host        = Cloud{}
	_ codehost.RepoChecker = Cloud{}
)

var client = &http.Client{
	Timeout: 10 * time.Second,
	// Following a redirect could take the token somewhere else.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// apiError is a request that Bitbucket refused or didn't answer.
type apiError struct {
	status int // HTTP status; 0 = no usable response
	msg    string
}

func (e *apiError) Error() string { return "bitbucket: " + e.msg }

// lost reports an error after which the request may still have worked.
func lost(err error) bool {
	var e *apiError
	return errors.As(err, &e) && (e.status == 0 || e.status >= 500)
}

// temporary reports an error that may go away by itself.
func temporary(err error) bool {
	var e *apiError
	return lost(err) || errors.As(err, &e) && e.status == http.StatusTooManyRequests
}

type pullRequest struct {
	ID          int    `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	State       string `json:"state"` // OPEN, MERGED, DECLINED or SUPERSEDED
	Draft       bool   `json:"draft"`
	Links       links  `json:"links"`
	Source      end    `json:"source"`
	Destination end    `json:"destination"`
	Author      user   `json:"author"`
}

type user struct {
	UUID string `json:"uuid"`
}

type links struct {
	HTML struct {
		Href string `json:"href"`
	} `json:"html"`
}

// end is the source or the destination of a PR.
type end struct {
	Branch struct {
		Name string `json:"name"`
	} `json:"branch"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// Check reports whether the email and token are set. It sends nothing.
func (c Cloud) Check() error {
	_, err := c.token()
	return err
}

// CheckRepo reports whether the token can read the repo and its PRs.
func (c Cloud) CheckRepo(dir string) error {
	repo, _, err := c.repo(dir)
	if err != nil {
		return err
	}
	var v map[string]any
	if err := c.do(http.MethodGet, repo, nil, &v); err != nil {
		return err
	}
	return c.do(http.MethodGet, repo+"/pullrequests", nil, &v)
}

func (c Cloud) CreateDraftPR(dir, base, branch, title, body string) (int, string, bool, error) {
	repo, name, err := c.repo(dir)
	if err != nil {
		return 0, "", false, err
	}
	// Restart after creating it: reuse the open PR for the branch.
	quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(branch)
	q := url.Values{"state": {"OPEN"}, "q": {`source.branch.name="` + quoted + `"`}}
	open, err := list[pullRequest](c, repo+"/pullrequests?"+q.Encode())
	if err != nil {
		return 0, "", false, err
	}
	for _, pr := range open {
		from := pr.Source.Repository.FullName
		fork := from != "" && !strings.EqualFold(from, name)
		if pr.State == "OPEN" && pr.Source.Branch.Name == branch && pr.Destination.Branch.Name == base && !fork {
			return pr.ID, pr.Links.HTML.Href, pr.Draft, nil
		}
	}

	var pr pullRequest
	err = c.do(http.MethodPost, repo+"/pullrequests", map[string]any{
		"title":               title,
		"description":         body,
		"source":              branchRef(branch),
		"destination":         branchRef(base),
		"close_source_branch": false, // the pipeline deletes it
		"draft":               true,
	}, &pr)
	if err != nil {
		return 0, "", false, err
	}
	if pr.ID == 0 {
		return 0, "", false, errors.New("bitbucket: the answer to creating the PR has no id; retry to look for the PR again")
	}
	return pr.ID, pr.Links.HTML.Href, pr.Draft, nil
}

func branchRef(name string) any {
	return map[string]any{"branch": map[string]string{"name": name}}
}

func (c Cloud) Comment(dir string, number int, body string) error {
	u, err := c.prURL(dir, number)
	if err != nil {
		return err
	}
	return c.do(http.MethodPost, u+"/comments", map[string]any{
		"content": map[string]string{"raw": body + "\n\n" + codehost.Marker},
	}, nil)
}

func (c Cloud) MarkReady(dir string, number int) error {
	u, err := c.prURL(dir, number)
	if err != nil {
		return err
	}
	pr, err := c.pr(u)
	if err != nil {
		return err
	}
	if pr.State != "OPEN" {
		return fmt.Errorf("bitbucket: the PR is %s, not open", pr.State)
	}
	if !pr.Draft {
		return nil
	}
	// A PUT replaces the PR's fields: send the texts back too.
	return c.do(http.MethodPut, u, map[string]any{
		"title": pr.Title, "description": pr.Description, "draft": false,
	}, nil)
}

// HumanComments returns my general and inline comments created after since,
// minus the tool's own. Other people's are ignored. The PR's author is me: the
// tool opened it with my token (asking for the user needs one more scope).
func (c Cloud) HumanComments(dir string, number int, since time.Time) ([]codehost.Comment, error) {
	u, err := c.prURL(dir, number)
	if err != nil {
		return nil, err
	}
	pr, err := c.pr(u)
	if err != nil {
		return nil, err
	}
	me := pr.Author.UUID
	if me == "" {
		return nil, errors.New("bitbucket: the PR has no author, so there is no telling which comments are mine")
	}
	type comment struct {
		User    user `json:"user"`
		Content struct {
			Raw string `json:"raw"`
		} `json:"content"`
		Inline struct {
			Path string `json:"path"`
			To   int    `json:"to"`   // line in the new file; null = 0
			From int    `json:"from"` // line in the old file; null = 0
		} `json:"inline"`
		CreatedOn time.Time `json:"created_on"`
		Deleted   bool      `json:"deleted"`
		Pending   bool      `json:"pending"`
		Links     links     `json:"links"`
	}
	cs, err := list[comment](c, u+"/comments")
	if err != nil {
		return nil, err
	}
	var all []codehost.Comment
	for _, cm := range cs {
		if cm.Deleted || cm.Pending {
			continue
		}
		line := cm.Inline.To
		if line == 0 {
			line = cm.Inline.From
		}
		all = append(all, codehost.Comment{
			Author: cm.User.UUID, Body: cm.Content.Raw, Path: cm.Inline.Path, Line: line, CreatedAt: cm.CreatedOn, URL: cm.Links.HTML.Href,
		})
	}
	return codehost.FilterHuman(all, me, since), nil
}

const gitCheck = "git_mergeability_check"

type mergeCheck struct {
	Type     string `json:"type"`
	Status   string `json:"status"` // PASSED, FAILED, PENDING, SKIPPED or UNKNOWN
	Blocking bool   `json:"blocking"`
	Reason   any    `json:"reason"` // a string in the git check; not specified for others
}

// why explains a failed check.
func (m mergeCheck) why() string {
	switch {
	case m.Type == gitCheck && m.Reason == "conflicts":
		return "conflicts with the base branch"
	case m.Type == gitCheck && m.Reason == "merge_impossible":
		return "the branches can't be merged"
	case m.Type == "pullrequest_state_check":
		return "the PR's state doesn't allow a merge"
	case m.Type == "current_user_permission_check":
		return "your account may not merge"
	}
	return m.Type
}

// Mergeable gives the status the pipeline relies on: "MERGED" for a merged PR,
// with "UNKNOWN" in it while Bitbucket is still working it out.
func (c Cloud) Mergeable(dir string, number int) (bool, string, error) {
	u, err := c.prURL(dir, number)
	if err != nil {
		return false, "", err
	}
	pr, err := c.pr(u)
	if err != nil {
		return false, "", err
	}
	if pr.State != "OPEN" {
		return false, pr.State, nil
	}
	checks, err := list[mergeCheck](c, u+"/mergeability/checks")
	if err != nil {
		return false, "", err
	}
	var blocked, unknown []string
	gitSeen := false
	for _, m := range checks {
		isGit := m.Type == gitCheck
		gitSeen = gitSeen || isGit
		switch {
		case isGit && (m.Reason == "conflicts" || m.Reason == "merge_impossible"), m.Blocking && m.Status == "FAILED":
			if w := m.why(); !slices.Contains(blocked, w) {
				blocked = append(blocked, w)
			}
		case m.Status == "PASSED", !isGit && (!m.Blocking || m.Status == "SKIPPED"):
		default:
			unknown = append(unknown, m.Type)
		}
	}
	if !gitSeen {
		unknown = append(unknown, gitCheck)
	}
	switch {
	case len(blocked) > 0:
		// "UNKNOWN" would make the pipeline wait, so a check's name can't bring it in.
		return false, "OPEN/BLOCKED: " + strings.ReplaceAll(strings.Join(blocked, ", "), "UNKNOWN", "unknown"), nil
	case len(unknown) > 0:
		return false, "OPEN/UNKNOWN: " + strings.Join(unknown, ", "), nil
	}
	return true, "OPEN/MERGEABLE", nil
}

// SquashMerge sends the merge once. When the answer isn't a clear yes, the
// PR's own state decides, so a PR that did merge is never reported as failed.
func (c Cloud) SquashMerge(dir string, number int, subject, body string) error {
	u, err := c.prURL(dir, number)
	if err != nil {
		return err
	}
	msg := subject
	if body != "" {
		msg += "\n\n" + body
	}
	a, err := c.send(http.MethodPost, u+"/merge", map[string]any{
		"type":                "pullrequest_merge_parameters",
		"message":             msg,
		"merge_strategy":      "squash",
		"close_source_branch": false,
	})
	var ae *apiError
	switch {
	case a.code == http.StatusOK:
		return nil // even if the body got lost
	case a.code == http.StatusAccepted:
		if err := c.waitTask(u+"/merge", a.location); err != nil {
			return c.settle(u, err, 0)
		}
		return nil
	case err == nil:
		return c.settle(u, fmt.Errorf("bitbucket: unexpected answer to the merge (HTTP %d)", a.code), 0)
	case lost(err):
		return c.settle(u, err, c.wait()) // it may still be running
	case !errors.As(err, &ae):
		return err // never sent
	case ae.status == http.StatusConflict:
		err = errors.New("bitbucket: a branch changed meanwhile; retry")
	}
	return c.settle(u, err, 0)
}

// waitTask polls a running merge until it succeeds. location is the Location
// header of the answer from mergeURL.
func (c Cloud) waitTask(mergeURL, location string) error {
	from, err := url.Parse(mergeURL)
	if err != nil {
		return err
	}
	task, err := from.Parse(location)
	if err != nil || location == "" {
		return errors.New("bitbucket: the merge started, but there is no usable address to follow it")
	}
	for deadline := time.Now().Add(c.wait()); time.Now().Before(deadline); time.Sleep(c.poll()) {
		var v struct {
			Status string `json:"task_status"`
		}
		a, err := c.send(http.MethodGet, task.String(), nil)
		if err == nil {
			err = decode(a, &v)
		}
		switch {
		case err != nil && temporary(err), v.Status == "PENDING":
		case err != nil:
			return fmt.Errorf("the merge started but didn't finish: %w", err)
		case v.Status == "SUCCESS":
			return nil
		default:
			return fmt.Errorf("bitbucket: the merge failed: %s", c.reason(a.body))
		}
	}
	return fmt.Errorf("bitbucket: the merge is still running after %s; retry later", c.wait())
}

// settle reads the PR after a merge that failed or is unclear: nil if it did
// merge, reason if not. While the PR is open it keeps looking for up to wait.
func (c Cloud) settle(prURL string, reason error, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		pr, err := c.pr(prURL)
		switch {
		case err == nil && pr.State == "MERGED":
			return nil
		case err == nil && pr.State != "OPEN":
			return fmt.Errorf("%w (the PR is %s)", reason, pr.State)
		case (err == nil || temporary(err)) && time.Now().Before(deadline):
			time.Sleep(c.poll())
		case err != nil:
			return fmt.Errorf("could not confirm whether the PR merged; retry checks first: %w; then: %w", reason, err)
		default:
			return reason
		}
	}
}

func (c Cloud) poll() time.Duration {
	if c.Poll > 0 {
		return c.Poll
	}
	return 2 * time.Second
}

func (c Cloud) wait() time.Duration {
	if c.Wait > 0 {
		return c.Wait
	}
	return time.Minute
}

func (c Cloud) base() string {
	if c.Base != "" {
		return c.Base
	}
	return apiBase
}

// repo returns the API address of the dir's repo, and its name
// (workspace/repo_slug).
func (c Cloud) repo(dir string) (addr, name string, err error) {
	name, err = codehost.RepoPath(dir)
	if err != nil {
		return "", "", err
	}
	parts := strings.Split(name, "/")
	if len(parts) != 2 || slices.ContainsFunc(parts, func(p string) bool { return p == "" || p == "." || p == ".." }) {
		return "", "", errors.New("origin is not a Bitbucket repo address: want git@bitbucket.org:workspace/repo.git")
	}
	return c.base() + "/repositories/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1]), name, nil
}

func (c Cloud) prURL(dir string, number int) (string, error) {
	repo, _, err := c.repo(dir)
	return repo + "/pullrequests/" + strconv.Itoa(number), err
}

// pr reads one PR. An answer without a state is an error: the callers decide
// on it whether the PR merged.
func (c Cloud) pr(prURL string) (pullRequest, error) {
	var pr pullRequest
	err := c.do(http.MethodGet, prURL, nil, &pr)
	if err == nil && pr.State == "" {
		err = &apiError{msg: "the PR came back without a state, try again later"}
	}
	return pr, err
}

// list reads all pages of a list.
func list[T any](c Cloud, u string) ([]T, error) {
	var all []T
	for range maxPages {
		var page struct {
			Values []T    `json:"values"`
			Next   string `json:"next"`
		}
		if err := c.do(http.MethodGet, u, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Values...)
		if page.Next == "" {
			return all, nil
		}
		u = page.Next
	}
	return nil, fmt.Errorf("bitbucket: the list has more than %d pages", maxPages)
}

// do sends a request and decodes the answer into out, if set.
func (c Cloud) do(method, u string, in, out any) error {
	a, err := c.send(method, u, in)
	if err != nil || out == nil {
		return err
	}
	return decode(a, out)
}

func decode(a answer, out any) error {
	if json.Unmarshal(a.body, out) != nil {
		return &apiError{msg: "got something other than the expected JSON, try again later"}
	}
	return nil
}

// answer is what came back; its code is 0 if nothing did.
type answer struct {
	code     int
	location string
	body     []byte // without the token, should the server echo it
}

// send is the only place that sends the token. Any answer other than 2xx is an
// *apiError.
func (c Cloud) send(method, u string, in any) (answer, error) {
	token, err := c.token()
	if err != nil {
		return answer{}, err
	}
	base, err := url.Parse(c.base())
	if err != nil {
		return answer{}, err
	}
	// Next pages and merge tasks are addresses the server gave us.
	if to, err := url.Parse(u); err != nil || to.Scheme != base.Scheme || to.Host != base.Host {
		return answer{}, errors.New("bitbucket: the answer points to an address outside the API; not following it")
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return answer{}, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return answer{}, err
	}
	req.SetBasicAuth(c.Email, token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return answer{}, c.noAnswer(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	a := answer{code: resp.StatusCode, location: resp.Header.Get("Location"), body: []byte(c.scrub(string(b)))}
	if a.code >= 200 && a.code < 300 {
		if err != nil {
			return a, c.noAnswer(err)
		}
		return a, nil
	}
	return a, &apiError{status: a.code, msg: c.explain(a)}
}

// noAnswer explains a request that got no complete answer.
func (c Cloud) noAnswer(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // the address adds nothing
	}
	return &apiError{msg: "unavailable, try again later: " + c.scrub(err.Error())}
}

// explain says what to fix after a refused request.
func (c Cloud) explain(a answer) string {
	switch code := a.code; {
	case code == http.StatusUnauthorized:
		return fmt.Sprintf("login refused (HTTP 401): check bitbucket.email (or jira.email) in the global config and %s; the token may have expired", secret.BitbucketToken)
	case code == http.StatusForbidden:
		return fmt.Sprintf("not allowed (HTTP 403): %s lacks a scope (needs %s), or the account has no access to the repo", secret.BitbucketToken, scopes)
	case code == http.StatusNotFound:
		return "repo or PR not found, or the token can't see it (HTTP 404): check the repo's origin and the account's access"
	case code >= 300 && code < 400:
		return fmt.Sprintf("got a redirect (HTTP %d): the repo may have moved; update its origin", code)
	case code == http.StatusTooManyRequests || code >= 500:
		return fmt.Sprintf("unavailable (HTTP %d), try again later", code)
	default:
		return fmt.Sprintf("request refused (HTTP %d): %s", code, c.reason(a.body))
	}
}

// reason extracts Bitbucket's own explanation from an error body.
func (c Cloud) reason(body []byte) string {
	var v struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	json.Unmarshal(body, &v)
	// Again after decoding: JSON escapes could have hidden the token.
	s := strings.Join(strings.Fields(c.scrub(v.Error.Message)), " ")
	if s == "" {
		return "Bitbucket gave no reason; try the same in the browser"
	}
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}

// token reads the token; the error says what is not set.
func (c Cloud) token() (string, error) {
	t := strings.TrimSpace(os.Getenv(secret.BitbucketToken))
	if t == "" {
		return "", fmt.Errorf("%s is not set: create an API token with scopes for Bitbucket at id.atlassian.com > Security and export it where smc runs", secret.BitbucketToken)
	}
	if c.Email == "" {
		return "", errors.New("the Bitbucket account is not set: add bitbucket.email (or jira.email) to the global config")
	}
	return t, nil
}

// scrub removes the token and the auth header's value from a text.
func (c Cloud) scrub(s string) string {
	t, err := c.token()
	if err != nil {
		return s
	}
	basic := base64.StdEncoding.EncodeToString([]byte(c.Email + ":" + t))
	return strings.NewReplacer(basic, "[token]", t, "[token]").Replace(s)
}
