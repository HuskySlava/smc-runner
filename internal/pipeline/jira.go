package pipeline

import (
	"context"
	"errors"
	"strings"
	"time"

	"smc-runner/internal/jira"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

const (
	JiraEvery = 5 * time.Minute  // how often a planned task's issue is looked at again
	JiraRetry = 30 * time.Second // wait between tries while planning waits for Jira
)

// Jira reads and moves issues; see jira.Client.
type Jira interface {
	Issue(ctx context.Context, key string) (*jira.Issue, error)
	Transitions(ctx context.Context, key string) ([]jira.Transition, error)
	Move(ctx context.Context, key, status string) error
}

func (e *Engine) readJira(ctx context.Context, key string) (*jira.Issue, error) {
	if e.Jira == nil {
		return nil, errors.New("jira is not configured")
	}
	return e.Jira.Issue(ctx, key)
}

// jiraCopy is the issue as saved for a task linked to key.
func jiraCopy(key string, is *jira.Issue, at time.Time) *state.JiraIssue {
	return &state.JiraIssue{Key: key, Title: is.Summary, Description: is.Description,
		Status: is.Status.Name, URL: is.URL, ReadAt: at}
}

// CheckJira reads the task's issue and saves what it saw. A failed read is
// part of the result; an error means the tool itself failed (store, ctx).
func (e *Engine) CheckJira(ctx context.Context, t *task.Task) (*state.JiraCheck, error) {
	c := &state.JiraCheck{Key: t.Jira, At: e.Now()}
	is, err := e.readJira(ctx, t.Jira)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.Err, c.Temporary = err.Error(), errors.Is(err, jira.ErrUnavailable)
		prev, err := e.Store.JiraCheck(t.ID)
		if err != nil {
			return nil, err
		}
		if prev.Key == c.Key {
			c.Issue = prev.Issue
		}
	} else {
		c.Issue = jiraCopy(t.Jira, is, c.At)
	}
	return c, e.Store.PutJiraCheck(t.ID, c)
}

// pinJira reads the issue and saves the copy that every later step uses.
// waiting is true while Jira is unreachable and there is no copy to use.
func (e *Engine) pinJira(ctx context.Context, t *task.Task, s *state.Task) (waiting bool, err error) {
	if t.Jira == "" {
		s.Jira = nil
		return false, nil
	}
	prev, err := e.Store.JiraCheck(t.ID)
	if err != nil {
		return false, err
	}
	waited := JiraWaiting(t, s, prev)
	c, err := e.CheckJira(ctx, t)
	if err != nil {
		return false, err
	}
	// Also after a failed read: an old copy left here would look stale forever.
	s.Jira = c.Issue
	if c.Err == "" {
		return false, nil
	}
	if !c.Temporary {
		return false, stuck("%s", c.Err)
	}
	if s.Jira != nil {
		return false, nil
	}
	if !waited {
		e.say("%s: waiting for Jira: %s", t.ID, c.Err)
		e.Store.Event(t.ID, "jira", "waiting for Jira: "+c.Err)
	}
	return true, nil
}

// taskText is the task as given to the AI: the file, plus the saved copy of
// its Jira issue.
func taskText(t *task.Task, s *state.Task) string {
	if s.Jira == nil {
		return t.Text()
	}
	desc := strings.TrimSpace(s.Jira.Description)
	if desc == "" {
		desc = "(no description)"
	}
	// Quoted, so headings in the issue can't pass for parts of the prompt.
	issue := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace("Title: " + s.Jira.Title + "\n\n" + desc)
	return strings.TrimRight(t.Text(), "\n") + "\n\n## From Jira: " + s.Jira.Key +
		"\nCopied from the Jira issue this task links to. If it disagrees with the task file above, the task file wins.\n\n> " +
		strings.ReplaceAll(issue, "\n", "\n> ")
}

// JiraDue reports whether it's time to look at a planned task's issue again.
func JiraDue(t *task.Task, s *state.Task, c *state.JiraCheck, now time.Time) bool {
	if t.Jira == "" || s.Jira == nil || s.State == state.Done || s.State == state.Cancelled {
		return false
	}
	if inPlanning(s) && s.Jira.Key != t.Jira {
		return false // the key was edited: the re-plan reads the new issue
	}
	return c.Key != t.Jira || now.Sub(c.At) >= JiraEvery
}

// JiraWaiting is true while planning can't start because Jira is unreachable.
func JiraWaiting(t *task.Task, s *state.Task, c *state.JiraCheck) bool {
	return t.Jira != "" && s.State == state.Planning && c.Key == t.Jira && c.Temporary && c.Issue == nil
}

// JiraBlocked returns a Jira error that I must fix before the task is coded.
func JiraBlocked(t *task.Task, s *state.Task, c *state.JiraCheck) string {
	if s.Jira == nil || s.State == state.NeedsMe || !inPlanning(s) {
		return ""
	}
	return jiraError(t, c)
}

// JiraErrorLate is like JiraBlocked, but after coding started. Only the status
// is needed then, so it doesn't stop the task.
func JiraErrorLate(t *task.Task, s *state.Task, c *state.JiraCheck) string {
	if !codingStarted(s) {
		return ""
	}
	return jiraError(t, c)
}

// jiraError returns the latest error for the current key if it won't fix itself.
func jiraError(t *task.Task, c *state.JiraCheck) string {
	if t.Jira == "" || c.Key != t.Jira || c.Temporary {
		return ""
	}
	return c.Err
}

// JiraChangedLate reports an issue edited after coding started; like a late
// task file edit, it is not applied.
func JiraChangedLate(t *task.Task, s *state.Task, c *state.JiraCheck) bool {
	return codingStarted(s) && jiraEdited(t, s, c)
}

// jiraEdited is true if the issue's text differs from the copy the steps use.
// The status doesn't count.
func jiraEdited(t *task.Task, s *state.Task, c *state.JiraCheck) bool {
	if s.Jira == nil || c.Issue == nil || s.Jira.Key != t.Jira || c.Key != t.Jira {
		return false
	}
	return s.Jira.Title != c.Issue.Title || s.Jira.Description != c.Issue.Description
}
