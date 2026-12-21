package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"smc-runner/internal/config"
	"smc-runner/internal/git"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

const (
	maxReviewPrompt = 200_000 // bytes, with the system prompt
	maxReviewBody   = 2000    // characters of one task's text
	maxFindings     = 20
)

const reviewSchema = `{"type":"object","properties":{"summary":{"type":"string"},"findings":{"type":"array","items":{"type":"object","properties":{` +
	`"title":{"type":"string","description":"1 to 3 words that can name a task"},` +
	`"repo":{"type":"string","description":"the repo's folder name; the one to change if several are involved"},` +
	`"severity":{"type":"string","enum":["high","medium","low"]},` +
	`"files":{"type":"array","description":"files of this repo that prove it; name another repo's files in problem","items":{"type":"object","properties":{` +
	`"path":{"type":"string","description":"relative to the repo's folder"},"line":{"type":"integer"}},"required":["path"]}},` +
	`"tasks":{"type":"array","description":"ids of the tasks involved","items":{"type":"string"}},` +
	`"problem":{"type":"string","description":"what goes wrong and when"},` +
	`"fix":{"type":"string","description":"what to change"}},` +
	`"required":["title","repo","severity","files","tasks","problem","fix"]}}},"required":["summary","findings"]}`

type reviewAnswer struct {
	Summary  string          `json:"summary"`
	Findings []state.Finding `json:"findings"`
}

// isReview tells a review's id from a task's. My pause doesn't hold reviews.
func isReview(id string) bool { return strings.HasPrefix(id, state.ReviewPrefix) }

// Review runs the asked-for review n of the whole project and saves its
// result. A failed review is saved too, and is not an error.
func (e *Engine) Review(ctx context.Context, n int, tasks []*task.Task) error {
	e.setDefaults()
	id := state.ReviewID(n)
	// Before the start: a review that only waits survives a restart, and the
	// checkout is fresh when the step runs.
	if err := e.waitForUsage(ctx, id); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.Store.StartReview(n, e.Proj.Steps[config.StepProjectReview].Model, e.Now()); err != nil {
		return err
	}
	ws := filepath.Join(e.reviewsDir(), fmt.Sprint(n))
	defer e.removeReview(ws) // after saving: a crash in between must not lose a paid answer

	ans, err := e.review(ctx, id, ws, tasks)
	if err == nil {
		if err = e.Store.FinishReview(n, state.ReviewDone, "", ans.Summary, ans.Findings, e.Now()); err == nil {
			e.say("%s: done, %d finding(s)", id, len(ans.Findings))
			return nil
		}
		err = fmt.Errorf("save the findings: %w", err)
	}
	reason := err.Error()
	if ctx.Err() != nil {
		reason = "interrupted"
	}
	e.say("%s: failed: %s", id, reason)
	return e.Store.FinishReview(n, state.ReviewFailed, reason, "", nil, e.Now())
}

// review checks out every repo in ws, runs the step there and checks its answer.
func (e *Engine) review(ctx context.Context, id, ws string, tasks []*task.Task) (*reviewAnswer, error) {
	repos := e.repoNames()
	if len(repos) == 0 {
		return nil, errors.New("project.yaml has no repos")
	}
	if err := os.MkdirAll(ws, 0o755); err != nil {
		return nil, err
	}
	for _, name := range repos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !filepath.IsLocal(name) { // its checkout would land outside ws
			return nil, fmt.Errorf("repo %s is outside the project folder", name)
		}
		repo := filepath.Join(e.Proj.Dir, name)
		if err := git.Fetch(repo); err != nil {
			return nil, fmt.Errorf("repo %s: %w", name, err)
		}
		if err := git.AddDetached(repo, filepath.Join(ws, name), e.Proj.Base(name)); err != nil {
			return nil, fmt.Errorf("repo %s: %w", name, err)
		}
	}

	sp, err := e.stepPrompt(config.StepProjectReview, "project-review.md")
	if err != nil {
		return nil, err
	}
	in, err := e.reviewInput(repos, tasks)
	if err != nil {
		return nil, err
	}
	prompt, err := in.prompt(maxReviewPrompt - len(sp))
	if err != nil {
		return nil, err
	}
	st := e.stepCfg(config.StepProjectReview, sp, &task.Task{}, ws)
	st.Tools = []string{"Read", "Grep", "Glob", "Bash"}
	st.PermissionMode = "dontAsk"
	st.JSONSchema = reviewSchema
	st.Prompt = prompt
	for _, cmd := range []string{"log", "show", "diff"} {
		st.AllowedTools = append(st.AllowedTools, "Bash(git "+cmd+" *)")
		for _, name := range repos { // ws itself is no repo
			st.AllowedTools = append(st.AllowedTools, "Bash(git -C "+name+" "+cmd+" *)")
		}
	}
	for _, name := range repos {
		if e.Proj.Repos[name].SkipClaudeMD {
			st.SkipInstructions = append(st.SkipInstructions, filepath.Join(ws, name, "**"))
		}
	}
	res, err := e.run(ctx, id, config.StepProjectReview, st)
	if err != nil {
		if modelUnavailable(err.Error()) {
			err = fmt.Errorf("%w; set steps.project_review.model in project.yaml", err)
		}
		return nil, err
	}
	ans := &reviewAnswer{}
	if err := res.Decode(ans); err != nil {
		return nil, fmt.Errorf("%s gave no usable answer: %w", config.StepProjectReview, err)
	}
	ans.Findings = e.checkFindings(id, ws, ans.Findings)
	return ans, nil
}

// modelUnavailable guesses from the error text, which is not a documented
// contract: a wrong guess only costs the hint.
func modelUnavailable(msg string) bool {
	msg = strings.ToLower(msg)
	if !strings.Contains(msg, "model") {
		return false
	}
	for _, s := range []string{"not found", "not_found", "not exist", "not have access", "not available"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (e *Engine) repoNames() []string { return slices.Sorted(maps.Keys(e.Proj.Repos)) }

func (e *Engine) reviewsDir() string { return filepath.Join(config.SMCDir(e.Proj.Dir), "review") }

// CleanReviews removes the workspaces a stopped smc left behind. Call it only
// while no review runs.
func (e *Engine) CleanReviews() {
	e.setDefaults()
	left, _ := os.ReadDir(e.reviewsDir()) // no folder = no review yet
	for _, d := range left {
		e.removeReview(filepath.Join(e.reviewsDir(), d.Name()))
	}
}

// removeReview removes a review's workspace, whatever is there of it.
func (e *Engine) removeReview(ws string) {
	for _, name := range e.repoNames() {
		if !filepath.IsLocal(name) {
			continue // never made, and the path leads out of ws
		}
		if err := git.RemoveDetached(filepath.Join(e.Proj.Dir, name), filepath.Join(ws, name)); err != nil {
			e.say("warning: remove the review checkout of %s: %v", name, err)
		}
	}
	if err := os.RemoveAll(ws); err != nil {
		e.say("warning: remove %s: %v", ws, err)
	}
}

// ---- the prompt ----

type reviewInput struct {
	repos  []reviewRepo
	spec   string // empty = none
	tasks  []reviewTask
	known  []state.Finding // oldest first
	before bool            // an earlier review finished
}

type reviewRepo struct{ name, base string }

type reviewTask struct {
	*task.Task
	state    string
	merged   bool // false for a human task, which is done but not merged
	mergedAt time.Time
	fresh    bool // merged since the last finished review
}

func (e *Engine) reviewInput(repos []string, tasks []*task.Task) (*reviewInput, error) {
	in := &reviewInput{}
	for _, name := range repos {
		in.repos = append(in.repos, reviewRepo{name, e.Proj.Base(name)})
	}
	spec, err := os.ReadFile(config.SpecPath(e.Proj.Dir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	in.spec = strings.TrimSpace(string(spec))
	reviews, err := e.Store.Reviews()
	if err != nil {
		return nil, err
	}
	var last time.Time
	for _, r := range reviews {
		if r.Status == state.ReviewDone {
			in.before, last = true, r.Started // a later merge may not have been in its checkout
		}
	}
	for _, t := range tasks {
		s, err := e.Store.Get(t.ID)
		if err != nil {
			return nil, err
		}
		rt := reviewTask{Task: t, state: s.State}
		if s.State == state.Done && !t.Human {
			ev, err := e.Store.AllEvents(t.ID)
			if err != nil {
				return nil, err
			}
			rt.merged, rt.mergedAt = true, MergedAt(ev)
			rt.fresh = !in.before || rt.mergedAt.After(last)
		}
		in.tasks = append(in.tasks, rt)
	}
	in.known, err = e.Store.KnownFindings()
	return in, err
}

// reviewCuts is what is left out of the prompt to keep it short.
type reviewCuts struct {
	bodies int // task texts, in cutOrder
	known  int // known findings, the oldest first
	spec   int // bytes at the end of the spec
}

// prompt builds the prompt in fewer than limit bytes. It leaves out as little
// as it can: first task texts, then known findings, then the end of the spec.
func (in *reviewInput) prompt(limit int) (string, error) {
	order := in.cutOrder()
	var cut reviewCuts
	fits := func() bool { return len(in.render(order, cut)) < limit }
	for _, c := range []struct {
		n   *int
		max int
	}{{&cut.bodies, len(order)}, {&cut.known, len(in.known)}, {&cut.spec, len(in.spec)}} {
		if fits() {
			break
		}
		*c.n = sort.Search(c.max, func(i int) bool { *c.n = i; return fits() })
	}
	if !fits() {
		return "", fmt.Errorf("the task list is too long for one review: the prompt can't be cut to %d bytes", limit)
	}
	return in.render(order, cut), nil
}

// cutOrder lists the tasks that have a text, the first to lose it in front:
// the merged ones by time, then the rest by id.
func (in *reviewInput) cutOrder() []int {
	var order []int
	for i, t := range in.tasks {
		if t.Body != "" {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(i, j int) int {
		a, b := in.tasks[i], in.tasks[j]
		switch {
		case a.merged && b.merged:
			return a.mergedAt.Compare(b.mergedAt)
		case a.merged:
			return -1
		case b.merged:
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return order
}

func (in *reviewInput) render(order []int, cut reviewCuts) string {
	var b strings.Builder
	b.WriteString("Review this project. The current directory has one folder per repo:\n")
	for _, r := range in.repos {
		fmt.Fprintf(&b, "- %s (branch %s)\n", r.name, r.base)
	}
	b.WriteString("\nThe current directory itself is not a git repo. For a repo's history, run `git -C <folder> log`, `git -C <folder> show` or `git -C <folder> diff`.\n")

	var left []string
	if cut.bodies > 0 {
		left = append(left, fmt.Sprintf("the texts of the %d oldest tasks", cut.bodies))
	}
	if cut.known > 0 {
		left = append(left, fmt.Sprintf("the %d oldest known findings", cut.known))
	}
	if cut.spec > 0 {
		left = append(left, "the end of the spec")
	}
	if len(left) > 0 {
		fmt.Fprintf(&b, "\nLeft out below, because the project is too large for one prompt: %s.\n", strings.Join(left, ", "))
	}

	b.WriteString("\n## The spec\n\n")
	if in.spec == "" {
		b.WriteString("The project has no spec.\n")
	} else {
		fmt.Fprintf(&b, "<spec>\n%s\n</spec>\n", cutBytes(in.spec, len(in.spec)-cut.spec))
	}

	b.WriteString("\n## The tasks\n\n")
	switch {
	case len(in.tasks) == 0:
		b.WriteString("There are none.\n")
	case !in.before:
		b.WriteString("No earlier review finished, so every merged task is new to you.\n")
	}
	noBody := map[int]bool{}
	for _, i := range order[:cut.bodies] {
		noBody[i] = true
	}
	for i, t := range in.tasks {
		fmt.Fprintf(&b, "\n### %s: %s\n", t.ID, t.Title)
		if t.Human {
			b.WriteString("- a human task: a person does it, not the AI\n")
		}
		if t.Repo != "" {
			fmt.Fprintf(&b, "- repo: %s\n", t.Repo)
		}
		fmt.Fprintf(&b, "- state: %s\n", t.state)
		switch {
		case t.fresh:
			b.WriteString("- merged since the last finished review: yes\n")
		case t.merged:
			b.WriteString("- merged since the last finished review: no, before it\n")
		}
		if len(t.DependsOn) > 0 {
			fmt.Fprintf(&b, "- depends_on: %s\n", strings.Join(t.DependsOn, ", "))
		}
		switch {
		case noBody[i]:
			b.WriteString("- text: left out\n")
		case t.Body != "":
			fmt.Fprintf(&b, "<text>\n%s\n</text>\n", cutRunes(t.Body, maxReviewBody))
		}
	}

	b.WriteString("\n## Known findings (don't repeat them)\n\n")
	if len(in.known) == 0 {
		b.WriteString("There are none.\n")
	}
	for _, f := range in.known[cut.known:] {
		status := f.Status
		if status == state.FindingTask {
			status = "made into task " + f.TaskID
		}
		var files []string
		for _, file := range f.Files {
			files = append(files, file.String())
		}
		fmt.Fprintf(&b, "- %s (repo %s, %s): %s\n", f.Title, f.Repo, status, strings.Join(files, ", "))
	}
	return b.String()
}

// cutBytes keeps at most n bytes of s, and no half character.
func cutBytes(s string, n int) string {
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "\n… (cut)"
}

// cutRunes keeps at most n characters of s.
func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "\n… (cut)"
}

// ---- the answer ----

// Severities of findings, the worst first.
var Severities = []string{"high", "medium", "low"}

// checkFindings keeps what holds up against the checkouts in ws, at most
// maxFindings, most severe first.
func (e *Engine) checkFindings(id, ws string, fs []state.Finding) []state.Finding {
	var out []state.Finding
	for _, f := range fs {
		f.Title = strings.Join(strings.Fields(f.Title), " ") // one line, wherever it is shown
		if _, ok := e.Proj.Repos[f.Repo]; !ok {
			e.say("%s: dropped finding %q: repo %q is not in project.yaml", id, f.Title, f.Repo)
			continue
		}
		var files []state.FindingFile
		for _, file := range f.Files {
			p, ok := findFile(ws, f.Repo, file.Path)
			if !ok {
				e.say("%s: finding %q: dropped file %q: not in %s", id, f.Title, file.Path, f.Repo)
				continue
			}
			files = append(files, state.FindingFile{Path: p, Line: max(file.Line, 0)})
		}
		if len(files) == 0 {
			e.say("%s: dropped finding %q: no file is left that proves it", id, f.Title)
			continue
		}
		f.Files = files
		if !slices.Contains(Severities, f.Severity) {
			f.Severity = "low"
		}
		sum := sha256.Sum256([]byte(f.Repo + "\x00" + strings.ToLower(f.Title) + "\x00" + files[0].Path))
		f.Key = hex.EncodeToString(sum[:8])
		out = append(out, f)
	}
	slices.SortStableFunc(out, func(a, b state.Finding) int {
		return slices.Index(Severities, a.Severity) - slices.Index(Severities, b.Severity)
	})
	for i := maxFindings; i < len(out); i++ {
		e.say("%s: dropped finding %q (%s): over the limit of %d", id, out[i].Title, out[i].Severity, maxFindings)
	}
	return out[:min(len(out), maxFindings)]
}

// findFile returns name relative to the repo's checkout, if it is a file there.
// The step works one folder up and reads by full path, so it may name files
// that way too.
func findFile(ws, repo, name string) (string, bool) {
	root, err := os.OpenRoot(filepath.Join(ws, repo)) // no way out, also not through a symlink
	if err != nil {
		return "", false
	}
	defer root.Close()
	name = path.Clean(strings.TrimPrefix(name, ws+"/"))
	for _, p := range []string{name, strings.TrimPrefix(name, repo+"/")} {
		if fi, err := root.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p, true
		}
	}
	return "", false
}
