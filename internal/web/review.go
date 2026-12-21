package web

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
	"smc-runner/internal/task"
)

// reviewButton is the "Review project" button on the project page.
type reviewButton struct {
	Text string
	Hint string // shown on hover
	Busy bool   // a review is asked for or running
}

func newReviewButton(v scheduler.ReviewView, model string, now time.Time) reviewButton {
	b := reviewButton{Text: "Review project",
		Hint: "Reads the whole project and reports what the per-task reviews missed (" + model + ")"}
	if v.Open == nil {
		return b
	}
	b.Busy = true
	if v.Wait != nil {
		b.Text = "Review waits: " + stepWaitText(v.Wait, now)
	} else {
		b.Text = "Reviewing… " + reviewTime(*v.Open, now)
	}
	return b
}

// reviewTime says how long a review took, or takes so far.
func reviewTime(r state.Review, now time.Time) string {
	if !r.Ended.IsZero() {
		return r.Ended.Sub(r.Started).Round(time.Second).String()
	}
	since := r.Started
	if since.IsZero() {
		since = r.Asked
	}
	d := now.Sub(since).Truncate(time.Minute)
	if d < time.Minute {
		return "<1m"
	}
	return strings.TrimSuffix(d.String(), "0s")
}

// reviewRow is a review as the pages show it.
type reviewRow struct {
	state.Review
	Class string // a colour family from app.css
	Time  string
	Found int
}

func newReviewRow(r state.Review, found int, now time.Time) reviewRow {
	class := "run"
	switch r.Status {
	case state.ReviewDone:
		class = "ok"
	case state.ReviewFailed:
		class = "bad"
	}
	return reviewRow{Review: r, Class: class, Time: reviewTime(r, now), Found: found}
}

func (s *Server) askReview(w http.ResponseWriter, r *http.Request) {
	if p := s.projectOr404(w, r); p != nil {
		back(w, r, "/p/"+p.Name, "", p.AskReview()) // no flash: the button says it
	}
}

type reviewsData struct {
	Proj    string
	Reviews []reviewRow // newest first
}

func (s *Server) reviews(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	pg := page{Title: "reviews · " + p.Name, Crumbs: []crumb{{p.Name, "/p/" + p.Name}, {"reviews", ""}}}
	d := reviewsData{Proj: p.Name}
	all, err := p.Store.Reviews()
	now := time.Now()
	for _, rv := range slices.Backward(all) {
		fs, ferr := p.Store.Findings(rv.Number)
		err = cmp.Or(err, ferr)
		d.Reviews = append(d.Reviews, newReviewRow(rv, len(fs), now))
	}
	if err != nil {
		pg.Error = "can't load the reviews: " + err.Error()
	}
	pg.Data = d
	s.render(w, r, "reviews.html", pg)
}

// reviewOr404 returns the review whose number is in the address.
func (s *Server) reviewOr404(w http.ResponseWriter, r *http.Request) (*scheduler.Project, *state.Review) {
	p := s.projectOr404(w, r)
	if p == nil {
		return nil, nil
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		http.NotFound(w, r)
		return nil, nil
	}
	rv, err := p.Store.Review(n)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, nil
	}
	if rv == nil {
		http.NotFound(w, r)
		return nil, nil
	}
	return p, rv
}

type reviewData struct {
	Proj      string
	Review    reviewRow
	Wait      string // what it waits for; empty = nothing
	Logs      []string
	Groups    []findingGroup // most severe first, without the dismissed ones
	Dismissed []findingView
	Repos     []string // to choose from for a new task
}

type findingGroup struct {
	Severity string
	Findings []findingView
}

type findingView struct {
	state.Finding
	N         int // its place in the review, from 1
	Involved  []taskLink
	Made      taskLink // the task made from it, if TaskID is set
	DefaultID string   // for a new task
}

// taskLink is a task's id with its page. URL is empty if there is no such
// task: the AI may name one that never was, and a file can be removed.
type taskLink struct{ ID, URL string }

func (s *Server) review(w http.ResponseWriter, r *http.Request) {
	p, rv := s.reviewOr404(w, r)
	if p == nil {
		return
	}
	now := time.Now()
	name := fmt.Sprintf("review %d", rv.Number)
	pg := page{Title: name + " · " + p.Name,
		Crumbs: []crumb{{p.Name, "/p/" + p.Name}, {"reviews", "/p/" + p.Name + "/reviews"}, {name, ""}}}
	var fs []state.Finding
	if rv.Status == state.ReviewDone { // it may have ended since it was read: then the page reloads
		var err error
		if fs, err = p.Store.Findings(rv.Number); err != nil {
			pg.Error = "can't load the findings: " + err.Error()
		}
	}
	d := reviewData{Proj: p.Name, Review: newReviewRow(*rv, len(fs), now), Repos: slices.Sorted(maps.Keys(p.Cfg.Repos))}
	if wait := p.Engine.Waiting(state.ReviewID(rv.Number)); wait != nil {
		d.Wait = stepWaitText(wait, now)
	}
	logs, _ := os.ReadDir(pipeline.LogDir(p.Dir(), state.ReviewID(rv.Number))) // no folder = no log yet
	for _, l := range logs {
		d.Logs = append(d.Logs, l.Name())
	}
	d.Groups, d.Dismissed = groupFindings(viewFindings(p, fs))
	pg.Data = d
	s.render(w, r, "review.html", pg)
	if !rv.Ended.IsZero() {
		p.Store.SeeReview(rv.Number, now) // if this fails, the banner stays: no harm
	}
}

func viewFindings(p *scheduler.Project, fs []state.Finding) []findingView {
	var tasks []*task.Task
	for _, v := range p.Snapshot().Tasks {
		tasks = append(tasks, v.Task)
	}
	link := func(id string) taskLink {
		l := taskLink{ID: id}
		if p.Task(id) != nil {
			l.URL = "/p/" + p.Name + "/t/" + id
		}
		return l
	}
	var out []findingView
	for i, f := range fs {
		v := findingView{Finding: f, N: i + 1, Made: link(f.TaskID), DefaultID: scheduler.DefaultTaskID(tasks, f.Review, i+1)}
		for _, id := range f.Tasks {
			v.Involved = append(v.Involved, link(id))
		}
		out = append(out, v)
	}
	return out
}

// groupFindings groups by severity, most severe first and unknown ones last,
// and sets the dismissed ones apart.
func groupFindings(views []findingView) (groups []findingGroup, dismissed []findingView) {
	order := slices.Clone(pipeline.Severities)
	by := map[string][]findingView{}
	for _, v := range views {
		if v.Status == state.FindingDismissed {
			dismissed = append(dismissed, v)
			continue
		}
		if !slices.Contains(order, v.Severity) {
			order = append(order, v.Severity)
		}
		by[v.Severity] = append(by[v.Severity], v)
	}
	for _, sev := range order {
		if len(by[sev]) > 0 {
			groups = append(groups, findingGroup{Severity: sev, Findings: by[sev]})
		}
	}
	return groups, dismissed
}

func (s *Server) reviewLog(w http.ResponseWriter, r *http.Request) {
	p, rv := s.reviewOr404(w, r)
	if p == nil {
		return
	}
	// The folder comes from the number, never from the text of the address.
	name, base := fmt.Sprintf("review %d", rv.Number), "/p/"+p.Name+"/reviews"
	s.showLog(w, r, p, pipeline.LogDir(p.Dir(), state.ReviewID(rv.Number)), name,
		[]crumb{{"reviews", base}, {name, fmt.Sprintf("%s/%d", base, rv.Number)}})
}

func (s *Server) findingAction(w http.ResponseWriter, r *http.Request) {
	p, rv := s.reviewOr404(w, r)
	if p == nil {
		return
	}
	url := fmt.Sprintf("/p/%s/reviews/%d", p.Name, rv.Number)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := p.Store.Finding(id)
	if err != nil {
		back(w, r, url, "", err)
		return
	}
	if f == nil || f.Review != rv.Number {
		http.NotFound(w, r)
		return
	}
	value := func(k string) string { return strings.TrimSpace(r.FormValue(k)) }
	var flash string
	switch r.PathValue("action") {
	case "task":
		flash = "made task " + value("id")
		err = p.MakeTask(id, value("id"), value("title"), value("repo"), value("depends_on"))
	case "dismiss":
		err, flash = p.Store.DismissFinding(id, value("note")), "dismissed"
	case "reopen":
		err, flash = p.Store.ReopenFinding(id), "reopened"
	default:
		http.NotFound(w, r)
		return
	}
	back(w, r, url, flash, err)
}
