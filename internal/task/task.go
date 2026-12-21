// Package task reads task .md files: a YAML header plus a description body.
package task

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"smc-runner/internal/jira"
)

type Task struct {
	ID        string   `yaml:"id"`
	Title     string   `yaml:"title"`
	Repo      string   `yaml:"repo"`
	DependsOn []string `yaml:"depends_on"`
	Jira      string   `yaml:"jira"` // optional issue key; its text is added to the body
	// A human does the task, not the AI: the body is the instructions, and I
	// mark it done. Repo is optional and only shown.
	Human    bool   `yaml:"human"`
	JiraLink string `yaml:"-"` // a human task's jira key: only a link, never read or moved
	Body     string `yaml:"-"`
	Path     string `yaml:"-"`
	Hash     string `yaml:"-"` // of the file; a change makes an unstarted plan stale
}

// Parse reads one task file.
func Parse(path string, data []byte) (*Task, error) {
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	sum := sha256.Sum256(data)
	rest, ok := bytes.CutPrefix(data, []byte("---\n"))
	if !ok {
		return nil, fmt.Errorf("%s: missing --- header", path)
	}
	head, body, ok := bytes.Cut(rest, []byte("\n---"))
	if !ok {
		return nil, fmt.Errorf("%s: header not closed with ---", path)
	}
	t := &Task{Path: path, Hash: hex.EncodeToString(sum[:8])}
	if err := yaml.Unmarshal(head, t); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	t.Body = strings.TrimSpace(strings.TrimPrefix(string(body), "\n"))
	switch {
	case t.ID == "":
		return nil, fmt.Errorf("%s: id is required", path)
	case t.Title == "":
		return nil, fmt.Errorf("%s: title is required", path)
	case t.Repo == "" && !t.Human:
		return nil, fmt.Errorf("%s: repo is required", path)
	case t.Body == "" && t.Human:
		return nil, fmt.Errorf("%s: a human task needs instructions in its body", path)
	case t.Body == "" && t.Jira == "":
		return nil, fmt.Errorf("%s: description is empty", path)
	}
	if t.Jira != "" {
		if err := jira.CheckKey(t.Jira); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if t.Human {
		// Everything that reads or moves issues goes by Jira: keep it empty.
		t.JiraLink, t.Jira = t.Jira, ""
	}
	return t, nil
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// CheckID refuses an id that can't be a file name, a folder and part of a git
// branch. Parse doesn't use it, so files written by hand before still load.
func CheckID(id string) error {
	switch {
	case id == "":
		return errors.New("the task needs an id")
	case len(id) > 64:
		return errors.New("the task id is longer than 64 characters")
	case !idPattern.MatchString(id), strings.Contains(id, ".."), strings.HasSuffix(id, "."), strings.HasSuffix(id, ".lock"):
		return fmt.Errorf("%q can't be a task id: use letters, digits, - and _, such as CT-12", id)
	}
	return nil
}

// Format writes a task file that Parse reads back the same.
func Format(id, title, repo string, dependsOn []string, body string) ([]byte, error) {
	title = strings.Join(strings.Fields(title), " ")
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	head, err := yaml.Marshal(struct {
		ID        string    `yaml:"id"`
		Title     yaml.Node `yaml:"title"`
		Repo      string    `yaml:"repo"`
		DependsOn []string  `yaml:"depends_on"`
	}{
		ID:    id,
		Title: yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: title},
		Repo:  repo, DependsOn: append([]string{}, dependsOn...), // [] and not null
	})
	if err != nil {
		return nil, err
	}
	data := []byte("---\n" + string(head) + "---\n" + body + "\n")
	t, err := Parse(id+".md", data)
	if err != nil {
		return nil, err
	}
	if t.ID != id || t.Title != title || t.Repo != repo || t.Body != body || !slices.Equal(t.DependsOn, dependsOn) {
		return nil, fmt.Errorf("can't write task %s safely; create its file by hand", id)
	}
	return data, nil
}

// LoadDir reads every *.md in dir, sorted by id. A broken or duplicate file
// is reported in err but does not stop the others from loading, since files
// get edited while the tool runs.
func LoadDir(dir string) ([]*Task, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, err
	}
	seen := map[string]string{}
	var out []*Task
	var errs []error
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		t, err := Parse(p, b)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prev, dup := seen[t.ID]; dup {
			errs = append(errs, fmt.Errorf("duplicate task id %s in %s and %s (second one ignored)", t.ID, prev, p))
			continue
		}
		seen[t.ID] = p
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, errors.Join(errs...)
}

// Text is the task as given to the AI.
func (t *Task) Text() string {
	return fmt.Sprintf("Task %s: %s (repo: %s)\n\n%s", t.ID, t.Title, t.Repo, t.Body)
}
