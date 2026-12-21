package scheduler

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"smc-runner/internal/config"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// ReviewView is where the project's reviews are, as the UI sees them.
type ReviewView struct {
	Open  *state.Review     // asked for or running; nil = none
	Wait  *pipeline.Waiting // what Open waits for; nil = nothing
	Last  *state.Review     // the newest finished one; nil = none
	Found int               // how many findings Last has
}

// Result says how Last ended, to go after its name.
func (v ReviewView) Result() string {
	switch {
	case v.Last.Status == state.ReviewFailed:
		return "failed"
	case v.Found == 0:
		return "found nothing"
	case v.Found == 1:
		return "found 1 thing"
	}
	return fmt.Sprintf("found %d things", v.Found)
}

func (p *Project) viewReview() ReviewView {
	var v ReviewView
	reviews, err := p.Store.Reviews()
	if err != nil {
		return v // Tick reads them too and reports the error
	}
	for i := range reviews {
		switch r := &reviews[i]; r.Status {
		case state.ReviewAsked, state.ReviewRunning:
			v.Open = r
		default:
			v.Last = r
		}
	}
	if v.Open != nil {
		v.Wait = p.Engine.Waiting(state.ReviewID(v.Open.Number))
	}
	if v.Last != nil {
		fs, err := p.Store.Findings(v.Last.Number)
		if err != nil {
			v.Last = nil // else it would say "found nothing"
		}
		v.Found = len(fs)
	}
	return v
}

// AskReview asks for a review of the whole project, also while it is paused.
func (p *Project) AskReview() error {
	if _, err := p.Store.AskReview(p.now()); err != nil {
		return err
	}
	p.Wake()
	return nil
}

var idPrefix = regexp.MustCompile(`^(.+?)-R?\d`)

// DefaultTaskID suggests an id for the task made from finding k of review n,
// with the prefix that most of the project's tasks have.
func DefaultTaskID(tasks []*task.Task, n, k int) string {
	count := map[string]int{}
	best := ""
	for _, t := range tasks {
		m := idPrefix.FindStringSubmatch(t.ID)
		if m == nil || task.CheckID(m[1]) != nil {
			continue
		}
		count[m[1]]++
	}
	for pre, c := range count {
		if c > count[best] || c == count[best] && pre < best {
			best = pre
		}
	}
	if best == "" {
		best = "TASK"
	}
	return fmt.Sprintf("%s-R%d-%d", best, n, k)
}

// MakeTask writes the task file for an open finding. dependsOn is a list of
// ids, separated by commas or spaces.
func (p *Project) MakeTask(findingID int64, id, title, repo, dependsOn string) error {
	p.makeMu.Lock()
	defer p.makeMu.Unlock()
	f, err := p.Store.Finding(findingID)
	switch {
	case err != nil:
		return err
	case f == nil:
		return errors.New("there is no such finding")
	case f.Status != state.FindingOpen:
		return errors.New("the finding is not open any more; look again")
	}
	if err := task.CheckID(id); err != nil {
		return err
	}
	var deps []string
	for _, d := range strings.Fields(strings.ReplaceAll(dependsOn, ",", " ")) {
		if !slices.Contains(deps, d) {
			deps = append(deps, d)
		}
	}
	data, err := task.Format(id, title, repo, deps, findingBody(f))
	if err != nil {
		return err
	}
	dir := filepath.Join(config.SMCDir(p.Dir()), "tasks")
	path := filepath.Join(dir, id+".md")
	// The same file: smc stopped after writing it, before the finding was linked.
	if old, err := os.ReadFile(path); err != nil || !bytes.Equal(old, data) {
		if err := p.checkNewTask(path, data); err != nil {
			return err
		}
		if err := writeNew(dir, path, data); err != nil {
			return err
		}
	}
	if err := p.Store.SetFindingTask(findingID, id); err != nil {
		return err
	}
	p.reload() // so the page can link to the task right away
	p.Wake()
	return nil
}

// checkNewTask refuses a task whose id is taken or that couldn't be scheduled.
func (p *Project) checkNewTask(path string, data []byte) error {
	t, err := task.Parse(path, data)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s already exists", filepath.Base(path))
	}
	tasks, _ := p.loadTasks() // the project's page reports broken files
	for _, o := range tasks {
		if strings.EqualFold(o.ID, t.ID) { // the same file on macOS
			return fmt.Errorf("task %s already exists", o.ID)
		}
	}
	known, err := p.Store.List()
	if err != nil {
		return err
	}
	for _, o := range known {
		if strings.EqualFold(o.ID, t.ID) { // the new task would go on where the old one stopped
			return fmt.Errorf("there was a task %s before; use another id", o.ID)
		}
	}
	if why := Problems(p.Cfg, append(tasks, t))[t.ID]; why != "" {
		return fmt.Errorf("task %s can't be scheduled: %s", t.ID, why)
	}
	return nil
}

// writeNew writes a file in one step, so the loop never reads half of it. It
// never replaces one.
func writeNew(dir, path string, data []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".new-task-*") // not .md: the loop leaves it alone
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	return os.Link(tmp.Name(), path)
}

func findingBody(f *state.Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "What is wrong:\n\n%s\n\nWhere (in `%s`):\n\n", strings.TrimSpace(f.Problem), f.Repo)
	for _, file := range f.Files {
		fmt.Fprintf(&b, "- %s\n", file)
	}
	fmt.Fprintf(&b, "\nWhat to change:\n\n%s\n\nFound by project review %d.", strings.TrimSpace(f.Fix), f.Review)
	return b.String()
}
