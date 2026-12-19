// Package jira reads and moves Jira Cloud issues through the REST API.
package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"smc-runner/internal/secret"
)

// ErrUnavailable marks errors worth retrying later: network, timeout, 429 and
// 5xx. Any other error needs a fix first.
var ErrUnavailable = errors.New("jira is unavailable, try again later")

// Status is an issue status.
type Status struct {
	Name     string
	Category string // "new", "indeterminate" or "done"
}

// Issue is a Jira issue.
type Issue struct {
	Key         string
	Summary     string
	Description string // plain text; empty when not set
	Status      Status
	URL         string // browser link
}

// Transition is a move Jira allows from the issue's current status.
type Transition struct {
	ID   string
	Name string
	To   Status
}

// Client is what smc needs from Jira.
type Client interface {
	Issue(ctx context.Context, key string) (*Issue, error)
	Transitions(ctx context.Context, key string) ([]Transition, error)
	// Move moves the issue to the status with this name, ignoring case. After
	// ErrUnavailable the move may still have happened: re-read the issue.
	Move(ctx context.Context, key, status string) error
}

// Cloud implements Client for Jira Cloud.
type Cloud struct {
	base  string // scheme://host
	email string
	token string
	http  *http.Client
}

var _ Client = (*Cloud)(nil)

// New builds a client from the jira: settings of the global config. The token
// comes only from the environment.
func New(rawURL, email string) (*Cloud, error) {
	rawURL, email = strings.TrimSpace(rawURL), strings.TrimSpace(email)
	switch {
	case rawURL == "" && email == "":
		return nil, errors.New("jira is not configured: add a jira: block with url and email to the global config")
	case rawURL == "":
		return nil, errors.New("jira.url is missing in the global config, e.g. https://company.atlassian.net")
	case email == "":
		return nil, errors.New("jira.email is missing in the global config: set it to your Atlassian account email")
	}
	base, err := baseURL(rawURL)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(os.Getenv(secret.JiraToken))
	if token == "" {
		return nil, fmt.Errorf("%s is not set: create an API token at id.atlassian.com > Security and export it where smc runs", secret.JiraToken)
	}
	return &Cloud{base: base, email: email, token: token, http: &http.Client{
		Timeout: 10 * time.Second,
		// A redirect means a login page or a wrong url, never an API answer.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// baseURL checks the configured url. Its errors don't echo the value, which
// could hold credentials.
func baseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("jira.url in the global config must be only the site address, like https://company.atlassian.net")
	}
	ip := net.ParseIP(u.Hostname())
	local := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", errors.New("jira.url in the global config must start with https://, like https://company.atlassian.net")
	}
	return u.Scheme + "://" + u.Host, nil
}

type apiStatus struct {
	Name     string `json:"name"`
	Category struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

func (s apiStatus) status() Status { return Status{Name: s.Name, Category: s.Category.Key} }

// Issue reads one issue.
func (c *Cloud) Issue(ctx context.Context, key string) (*Issue, error) {
	// v2, not v3: v2 returns the description as plain text.
	var v struct {
		Key    string `json:"key"`
		Fields struct {
			Summary     string    `json:"summary"`
			Description string    `json:"description"` // null leaves it empty
			Status      apiStatus `json:"status"`
		} `json:"fields"`
	}
	if err := c.do(ctx, http.MethodGet, key, "?fields=summary,description,status", nil, &v); err != nil {
		return nil, err
	}
	return &Issue{
		Key:         v.Key,
		Summary:     v.Fields.Summary,
		Description: v.Fields.Description,
		Status:      v.Fields.Status.status(),
		URL:         c.base + "/browse/" + v.Key,
	}, nil
}

// Transitions lists the moves allowed now.
func (c *Cloud) Transitions(ctx context.Context, key string) ([]Transition, error) {
	var v struct {
		Transitions []struct {
			ID   string    `json:"id"`
			Name string    `json:"name"`
			To   apiStatus `json:"to"`
		} `json:"transitions"`
	}
	if err := c.do(ctx, http.MethodGet, key, "/transitions", nil, &v); err != nil {
		return nil, err
	}
	var out []Transition
	for _, t := range v.Transitions {
		out = append(out, Transition{ID: t.ID, Name: t.Name, To: t.To.status()})
	}
	return out, nil
}

// Move implements Client.
func (c *Cloud) Move(ctx context.Context, key, status string) error {
	ts, err := c.Transitions(ctx, key)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(ts, func(t Transition) bool { return strings.EqualFold(t.To.Name, status) })
	if i < 0 {
		if len(ts) == 0 {
			return fmt.Errorf("jira %s can't move to %q: no moves are allowed; check that the jira.email account has permission to move it", key, status)
		}
		return fmt.Errorf("jira %s can't move to %q; it can move to: %s", key, status, strings.Join(Targets(ts), ", "))
	}
	body, err := json.Marshal(map[string]any{"transition": map[string]string{"id": ts[i].ID}})
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, key, "/transitions", body, nil)
}

// Targets returns the distinct status names the transitions lead to.
func Targets(ts []Transition) []string {
	var out []string
	for _, t := range ts {
		if !slices.Contains(out, t.To.Name) {
			out = append(out, t.To.Name)
		}
	}
	return out
}

var keyRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]+-[1-9][0-9]*$`)

// CheckKey says what is wrong with a malformed issue key.
func CheckKey(key string) error {
	if !keyRE.MatchString(key) {
		return fmt.Errorf("bad jira key %q: want uppercase letters, a dash and a number, like CT-123", key)
	}
	return nil
}

// do sends one request about an issue; suffix goes after the key in the URL.
// A GET decodes the answer into out, a POST expects 204.
func (c *Cloud) do(ctx context.Context, method, key, suffix string, body []byte, out any) error {
	if err := CheckKey(key); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/rest/api/2/issue/"+key+suffix, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.email, c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return sendError(ctx, key, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return sendError(ctx, key, err)
	}

	switch code := resp.StatusCode; {
	case code == http.StatusTooManyRequests || code >= 500:
		return fmt.Errorf("%w: %s: HTTP %d", ErrUnavailable, key, code)
	case code >= 300 && code < 400:
		return fmt.Errorf("jira %s: got a redirect (HTTP %d) instead of an answer: check jira.url in the global config", key, code)
	case code == http.StatusUnauthorized:
		return fmt.Errorf("jira %s: login refused (HTTP 401): check jira.email in the global config and %s (wrong, expired or revoked token)", key, secret.JiraToken)
	case code == http.StatusForbidden:
		return fmt.Errorf("jira %s: the jira.email account has no permission for this (HTTP 403): ask a Jira admin for access", key)
	case code == http.StatusNotFound:
		return fmt.Errorf("jira %s: not found (HTTP 404): check the key, that the jira.email account can see the issue, and that %s is still valid", key, secret.JiraToken)
	case code >= 400:
		return fmt.Errorf("jira %s: request refused (HTTP %d): %s", key, code, reasons(b))
	case method == http.MethodPost:
		if code != http.StatusNoContent {
			return fmt.Errorf("jira %s: the move was not confirmed (HTTP %d, want 204): check the issue in Jira and jira.url in the global config", key, code)
		}
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("jira %s: got something other than Jira's JSON, probably a login page: check jira.url in the global config", key)
	}
	return nil
}

// sendError explains a request that got no complete answer.
func sendError(ctx context.Context, key string, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("jira %s: %w", key, context.Canceled)
	}
	return fmt.Errorf("%w (if it keeps failing, check jira.url in the global config): %w", ErrUnavailable, err)
}

// reasons extracts Jira's own explanation from an error body.
func reasons(body []byte) string {
	var v struct {
		Messages []string          `json:"errorMessages"`
		Errors   map[string]string `json:"errors"`
	}
	json.Unmarshal(body, &v)
	out := v.Messages
	for _, k := range slices.Sorted(maps.Keys(v.Errors)) {
		out = append(out, k+": "+v.Errors[k])
	}
	if len(out) == 0 {
		return "Jira gave no reason; try the same in the browser"
	}
	return strings.Join(out, "; ")
}
