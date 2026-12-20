// Package codehost is what the tool needs from a code host (GitHub,
// Bitbucket), and how it tells which one a repo uses.
package codehost

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"smc-runner/internal/git"
)

// Marker tags comments the tool posts, so they are never read back as my
// feedback (the tool posts as me, so the author can't tell them apart).
const Marker = "<!-- smc-runner -->"

// Host names, as written in project.yaml.
const (
	GitHub    = "github"
	Bitbucket = "bitbucket"
)

// Comment is a PR comment from me.
type Comment struct {
	Author    string    `json:"author"` // login or account id, as the host names it
	Body      string    `json:"body"`
	Path      string    `json:"path"` // set for inline review comments
	Line      int       `json:"line"`
	CreatedAt time.Time `json:"created_at"`
	URL       string    `json:"html_url"`
}

// Host is what the pipeline needs from a code host.
type Host interface {
	// Check reports whether the host can be used: tools installed, logged in.
	Check() error
	// CreateDraftPR opens a draft PR, or a normal one where drafts are not
	// available (free private repos); draft says which.
	CreateDraftPR(dir, base, branch, title, body string) (number int, url string, draft bool, err error)
	Comment(dir string, number int, body string) error
	MarkReady(dir string, number int) error
	HumanComments(dir string, number int, since time.Time) ([]Comment, error)
	Mergeable(dir string, number int) (ok bool, status string, err error)
	SquashMerge(dir string, number int, subject, body string) error
}

// RepoChecker is implemented by hosts that can also check access to one repo.
type RepoChecker interface {
	CheckRepo(dir string) error
}

// Hosts maps host names to their clients.
type Hosts map[string]Host

// Get returns the client for a host name.
func (h Hosts) Get(name string) (Host, error) {
	if c, ok := h[name]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("%s is not supported yet", name)
}

// Name returns the name of the host a repo uses: the override from
// project.yaml if set, else the one its origin points to.
func Name(repoDir, override string) (string, error) {
	if override != "" {
		return override, nil
	}
	origin, err := git.Run(repoDir, "remote", "get-url", "origin")
	if err != nil {
		return "", fmt.Errorf("read origin: %w", err)
	}
	return Detect(origin)
}

const fix = "(set host: github or host: bitbucket for the repo in project.yaml)"

// Detect tells the host name from an origin address. Errors never carry the
// whole address: it can hold a token, and they are shown on the web page.
func Detect(origin string) (string, error) {
	host, _ := split(origin)
	host = strings.ToLower(host)
	switch host {
	case "github.com", "www.github.com", "ssh.github.com":
		return GitHub, nil
	case "bitbucket.org", "ssh.bitbucket.org", "altssh.bitbucket.org":
		return Bitbucket, nil
	case "":
		return "", errors.New("can't tell the code host from origin " + fix)
	}
	return "", fmt.Errorf("unknown code host %q %s", host, fix)
}

// RepoPath returns the repo's path on its host (like "me/repo"), taken from
// origin. Like Detect, its errors never carry the address.
func RepoPath(dir string) (string, error) {
	origin, err := git.Run(dir, "remote", "get-url", "origin")
	if err != nil {
		return "", fmt.Errorf("read origin: %w", err)
	}
	host, path := split(origin)
	path = strings.Trim(strings.TrimSuffix(strings.Trim(path, "/"), ".git"), "/")
	if host == "" || path == "" {
		return "", errors.New("can't tell the repo from origin: want an address like git@host:owner/repo.git")
	}
	return path, nil
}

// split takes the host and path out of a URL or a [user@]host:path address;
// both are "" if there is no host (a local path).
func split(origin string) (host, path string) {
	if strings.Contains(origin, "://") {
		u, err := url.Parse(origin)
		if err != nil || u.Hostname() == "" {
			return "", ""
		}
		return u.Hostname(), u.Path
	}
	host, path, ok := strings.Cut(origin, ":")
	if !ok || strings.Contains(host, "/") {
		return "", ""
	}
	return host[strings.LastIndex(host, "@")+1:], path
}

// FilterHuman keeps only my own comments made after since, minus the tool's.
// They reach the coding AI as orders from the task's owner, and others can
// comment too (on a public repo, anyone).
func FilterHuman(cs []Comment, me string, since time.Time) []Comment {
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
