// Package task reads task .md files: a YAML header plus a description body.
package task

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type Task struct {
	ID        string   `yaml:"id"`
	Title     string   `yaml:"title"`
	Repo      string   `yaml:"repo"`
	DependsOn []string `yaml:"depends_on"`
	Body      string   `yaml:"-"`
	Path      string   `yaml:"-"`
}

// Parse reads one task file.
func Parse(path string, data []byte) (*Task, error) {
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	rest, ok := bytes.CutPrefix(data, []byte("---\n"))
	if !ok {
		return nil, fmt.Errorf("%s: missing --- header", path)
	}
	head, body, ok := bytes.Cut(rest, []byte("\n---"))
	if !ok {
		return nil, fmt.Errorf("%s: header not closed with ---", path)
	}
	t := &Task{Path: path}
	if err := yaml.Unmarshal(head, t); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	t.Body = strings.TrimSpace(strings.TrimPrefix(string(body), "\n"))
	switch {
	case t.ID == "":
		return nil, fmt.Errorf("%s: id is required", path)
	case t.Title == "":
		return nil, fmt.Errorf("%s: title is required", path)
	case t.Repo == "":
		return nil, fmt.Errorf("%s: repo is required", path)
	case t.Body == "":
		return nil, fmt.Errorf("%s: description is empty", path)
	}
	return t, nil
}

// LoadDir reads every *.md in dir, sorted by id. Ids must be unique.
func LoadDir(dir string) ([]*Task, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, err
	}
	seen := map[string]string{}
	var out []*Task
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		t, err := Parse(p, b)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[t.ID]; dup {
			return nil, fmt.Errorf("duplicate task id %s in %s and %s", t.ID, prev, p)
		}
		seen[t.ID] = p
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Text is the task as given to the AI.
func (t *Task) Text() string {
	return fmt.Sprintf("Task %s: %s (repo: %s)\n\n%s", t.ID, t.Title, t.Repo, t.Body)
}
