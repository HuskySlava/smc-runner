// Package web is the local web page: what needs me, the gantt, approvals,
// logs and reports. It only listens on localhost.
package web

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"smc-runner/internal/config"
	"smc-runner/internal/pipeline"
	"smc-runner/internal/scheduler"
	"smc-runner/internal/state"
)

//go:embed templates/*.html static/*
var files embed.FS

type Server struct {
	Hub   *scheduler.Hub
	Usage *pipeline.Usage

	token string
	tmpl  *template.Template
}

// Handler builds the HTTP handler.
func (s *Server) Handler() (http.Handler, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	s.token = hex.EncodeToString(b)
	t, err := template.New("").Funcs(funcs).ParseFS(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s.tmpl = t

	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.FileServerFS(files))
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /events", s.events)
	mux.HandleFunc("POST /projects", s.addProject)
	mux.HandleFunc("GET /p/{proj}", s.project)
	mux.HandleFunc("GET /p/{proj}/report", s.report)
	mux.HandleFunc("POST /p/{proj}/pause", s.pause)
	mux.HandleFunc("POST /p/{proj}/resume", s.resume)
	mux.HandleFunc("POST /p/{proj}/reviews", s.askReview)
	mux.HandleFunc("GET /p/{proj}/reviews", s.reviews)
	mux.HandleFunc("GET /p/{proj}/reviews/{n}", s.review)
	mux.HandleFunc("GET /p/{proj}/reviews/{n}/log/{file}", s.reviewLog)
	mux.HandleFunc("POST /p/{proj}/reviews/{n}/findings/{id}/{action}", s.findingAction)
	mux.HandleFunc("GET /p/{proj}/t/{id}", s.task)
	mux.HandleFunc("GET /p/{proj}/t/{id}/live", s.live)
	mux.HandleFunc("GET /p/{proj}/t/{id}/plan/{file}", s.planFile)
	mux.HandleFunc("GET /p/{proj}/t/{id}/log/{file}", s.logFile)
	mux.HandleFunc("POST /p/{proj}/t/{id}/{action}", s.action)
	return s.guard(mux), nil
}

// guard rejects requests that don't come to localhost (DNS rebinding) and
// POSTs without this process's token (other sites posting to localhost).
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "localhost only", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			if subtle.ConstantTimeCompare([]byte(r.FormValue("token")), []byte(s.token)) != 1 {
				http.Error(w, "bad or missing token; reload the page", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type page struct {
	Title   string
	Token   string
	Flash   string
	Error   string
	Crumbs  []crumb
	Data    any
	NeedsMe int
	Wide    bool // use more of a wide window
}

type crumb struct{ Name, URL string }

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, p page) {
	p.Token = s.token
	p.Flash = r.URL.Query().Get("flash")
	if p.Error == "" {
		p.Error = r.URL.Query().Get("error")
	}
	for _, pr := range s.Hub.Projects() {
		for _, v := range pr.Snapshot().Tasks {
			if v.NeedsMe {
				p.NeedsMe++
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, p); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func back(w http.ResponseWriter, r *http.Request, url, flash string, err error) {
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	if err != nil {
		url += sep + "error=" + template.URLQueryEscaper(err.Error())
	} else if flash != "" {
		url += sep + "flash=" + template.URLQueryEscaper(flash)
	}
	http.Redirect(w, r, url, http.StatusSeeOther)
}

// ---- live updates ----

// events tells the page that something changed, and in which projects, until
// the page goes away or smc stops. The page then fetches itself again.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	// First, so nothing that changes after the page sees the stream open is missed.
	sub, stop := s.Hub.Signals.Subscribe()
	defer stop()

	rc := http.NewResponseController(w)
	send := func(text string) error {
		// A browser that doesn't read must not keep the stream forever.
		if err := rc.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		if _, err := w.Write([]byte(text)); err != nil {
			return err
		}
		return rc.Flush()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if send(": connected\n\n") != nil {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.C:
		}
		// No projects: something shared changed, such as usage.
		data, err := json.Marshal(map[string][]string{"projects": sub.Take()})
		if err != nil || send("event: change\ndata: "+string(data)+"\n\n") != nil {
			return
		}
	}
}

// ---- home ----

type inboxItem struct {
	Project string
	View    scheduler.TaskView
}

type homeData struct {
	Inbox    []inboxItem
	Projects []projectSummary
	Errors   map[string]string
	Usage    usageData
	Hits     []pipeline.LimitHit
	Paused   bool // any project is
}

type projectSummary struct {
	Name, Dir                     string
	Total, Done, Running, NeedsMe int
	LoadErr                       string
	Pause                         *state.Pause // nil = not paused
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	var d homeData
	for _, p := range s.Hub.Projects() {
		snap := p.Snapshot()
		sum := projectSummary{Name: snap.Name, Dir: snap.Dir, Total: len(snap.Tasks), Running: snap.Running, LoadErr: snap.LoadErr, Pause: snap.Pause}
		d.Paused = d.Paused || snap.Pause != nil
		for _, v := range snap.Tasks {
			if v.State.State == state.Done {
				sum.Done++
			}
			if v.NeedsMe {
				sum.NeedsMe++
				d.Inbox = append(d.Inbox, inboxItem{Project: snap.Name, View: v})
			}
		}
		d.Projects = append(d.Projects, sum)
	}
	d.Errors = s.Hub.Errors()
	d.Usage, d.Hits = s.usage()
	sort.Slice(d.Hits, func(i, j int) bool { return d.Hits[i].At.After(d.Hits[j].At) })
	s.render(w, r, "home.html", page{Title: "smc", Data: d})
}

func (s *Server) addProject(w http.ResponseWriter, r *http.Request) {
	dir := strings.TrimSpace(r.FormValue("dir"))
	if strings.HasPrefix(dir, "~/") {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, dir[2:])
	}
	if dir == "" {
		back(w, r, "/", "", fmt.Errorf("enter a project folder"))
		return
	}
	p, err := s.Hub.Add(dir)
	if p == nil {
		back(w, r, "/", "", err)
		return
	}
	back(w, r, "/p/"+p.Name, "added "+p.Name, err)
}

// ---- project ----

type projectData struct {
	Snap      scheduler.Snapshot
	Counts    counts
	Usage     usageData
	Banners   []banner
	Gantt     ganttData
	Approvals string
	Review    reviewButton
	NoSpec    bool // the project has no .smc/SPEC.md
}

func (s *Server) projectOr404(w http.ResponseWriter, r *http.Request) *scheduler.Project {
	p := s.Hub.Project(r.PathValue("proj"))
	if p == nil {
		http.NotFound(w, r)
	}
	return p
}

func (s *Server) project(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	snap := p.Snapshot()
	scheduler.SortByDepth(snap.Tasks)
	pg := page{Title: snap.Name, Crumbs: []crumb{{snap.Name, ""}}, Wide: true}
	tl, err := p.Timeline()
	if err != nil {
		pg.Error = "can't load the timeline: " + err.Error() // the tasks still show, without bars
	}
	if len(snap.Log) > 40 {
		snap.Log = snap.Log[len(snap.Log)-40:]
	}
	ap := p.Cfg.Approvals
	now := time.Now()
	d := projectData{Snap: snap, Approvals: "plan " + ap.Plan + ", code " + ap.Code, Counts: countTasks(snap.Tasks),
		Gantt: buildGantt(snap.Name, snap.Tasks, tl, ap.Plan == "auto", ap.Code == "auto", now)}
	d.Usage, _ = s.usage()
	d.Review = newReviewButton(snap.Review, p.Cfg.Steps[config.StepProjectReview].Model, now)
	_, err = os.Stat(config.SpecPath(p.Dir()))
	d.NoSpec = errors.Is(err, os.ErrNotExist)
	if b := pauseBanner(snap, now); b != nil {
		b.Token = s.token
		d.Banners = append(d.Banners, *b)
	}
	if b := limitBanner(snap.Tasks, now); b != nil {
		d.Banners = append(d.Banners, *b)
	}
	if b := reviewBanner(snap); b != nil {
		d.Banners = append(d.Banners, *b)
	}
	pg.Data = d
	s.render(w, r, "project.html", pg)
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request) {
	if p := s.projectOr404(w, r); p != nil {
		back(w, r, "/p/"+p.Name, "", p.Pause()) // no flash: the banner says it
	}
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	if p := s.projectOr404(w, r); p != nil {
		back(w, r, "/p/"+p.Name, "", p.Resume())
	}
}

// ---- task ----

type taskData struct {
	Proj     string
	View     scheduler.TaskView
	Live     *liveData // nil = no step is running
	Plan     string
	Versions []planVersion // newest first
	Runs     []state.Run
	Logs     []string
	Events   []state.Event
	Cost     float64
}

func (s *Server) view(p *scheduler.Project, id string) (scheduler.TaskView, bool) {
	for _, v := range p.Snapshot().Tasks {
		if v.Task.ID == id {
			return v, true
		}
	}
	return scheduler.TaskView{}, false
}

func (s *Server) task(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	id := r.PathValue("id")
	v, ok := s.view(p, id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	d := taskData{Proj: p.Name, View: v, Live: liveNow(p, id)}
	if b, err := os.ReadFile(pipeline.PlanPath(p.Dir(), id)); err == nil {
		d.Plan = string(b)
	}
	d.Versions = planVersions(filepath.Dir(pipeline.PlanPath(p.Dir(), id)))
	d.Runs, _ = p.Store.Runs(id)
	for _, r := range d.Runs {
		d.Cost += r.CostUSD
	}
	if ls, _ := os.ReadDir(pipeline.LogDir(p.Dir(), id)); ls != nil {
		for _, l := range ls {
			d.Logs = append(d.Logs, l.Name())
		}
	}
	d.Events, _ = p.Store.Events(id, 30)
	s.render(w, r, "task.html", page{Title: id + " · " + p.Name,
		Crumbs: []crumb{{p.Name, "/p/" + p.Name}, {id, ""}}, Data: d})
}

type planVersion struct {
	N     int
	File  string
	Why   string
	Text  string
	Lines int
}

func planVersions(dir string) []planVersion {
	fs, _ := filepath.Glob(filepath.Join(dir, "plan-v*.md"))
	var vs []planVersion
	for _, f := range fs {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		v := planVersion{N: planNum(f), File: filepath.Base(f), Text: string(b)}
		v.Lines = strings.Count(strings.TrimRight(v.Text, "\n"), "\n") + 1
		if w, err := os.ReadFile(strings.TrimSuffix(f, ".md") + ".why.txt"); err == nil {
			v.Why = strings.TrimSpace(string(w))
		}
		vs = append(vs, v)
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i].N > vs[j].N })
	return vs
}

func planNum(path string) int {
	var n int
	fmt.Sscanf(strings.TrimPrefix(filepath.Base(path), "plan-v"), "%d", &n)
	return n
}

func (s *Server) action(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	id := r.PathValue("id")
	url := "/p/" + p.Name + "/t/" + id
	msg := strings.TrimSpace(r.FormValue("message"))
	var err error
	var flash string
	switch r.PathValue("action") {
	case "approve", "decline":
		approve := r.PathValue("action") == "approve"
		flash = "declined; the AI will rework it"
		if approve {
			flash = "approved"
		}
		if err = sameGate(p, id, r.FormValue("gate"), r.FormValue("version")); err == nil {
			err = p.Decide(id, approve, msg, r.FormValue("plan"))
		}
	case "done":
		flash = "marked done"
		if err = sameGate(p, id, r.FormValue("gate"), ""); err == nil {
			err = p.MarkDone(id)
		}
	case "retry":
		err, flash = p.Retry(id, msg), "retrying"
	case "cancel":
		err, flash = p.Cancel(id), "cancelled"
	default:
		http.NotFound(w, r)
		return
	}
	back(w, r, url, flash, err)
}

// sameGate refuses a decision made on a page that shows another gate or an
// older plan than the task has now: the page is not reloaded while its tab is
// hidden or I am typing. gate and version are what the form was made for;
// empty = not sent.
func sameGate(p *scheduler.Project, id, gate, version string) error {
	if gate == "" {
		return nil
	}
	st, err := p.Store.Get(id)
	if err != nil {
		return err
	}
	switch {
	case gate != strings.TrimSuffix(st.State, "_approval"):
		return errors.New("the task moved on since this page was loaded; nothing was changed, look again")
	case gate == "plan" && version != "" && version != strconv.Itoa(st.PlanVersion):
		return fmt.Errorf("the plan was rewritten since this page was loaded (it is v%d now); nothing was changed, look again", st.PlanVersion)
	}
	return nil
}

// safeFile returns dir/name if name is a plain file name inside dir.
func safeFile(dir, name string) (string, bool) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return "", false
	}
	path := filepath.Join(dir, name)
	if fi, err := os.Stat(path); err != nil || fi.IsDir() {
		return "", false
	}
	return path, true
}

// knownTask reports whether id is a task of the project and a plain name. The
// id becomes a folder name, so anything else could reach other folders.
func knownTask(p *scheduler.Project, id string) bool {
	return p.Task(id) != nil && id == filepath.Base(id) && id != "." && id != ".."
}

func (s *Server) planFile(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	id := r.PathValue("id")
	path, ok := safeFile(filepath.Dir(pipeline.PlanPath(p.Dir(), id)), r.PathValue("file"))
	if !ok || !knownTask(p, id) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeFile(w, r, path)
}

// ---- logs ----

type logEntry struct {
	Kind  string // text, thinking, tool, result, error, info
	Title string
	Body  string
	Input json.RawMessage // a tool call's arguments
}

type logData struct {
	Proj, ID, File string
	Entries        []logEntry
	Raw            string
}

func (s *Server) logFile(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	id := r.PathValue("id")
	if !knownTask(p, id) {
		http.NotFound(w, r)
		return
	}
	s.showLog(w, r, p, pipeline.LogDir(p.Dir(), id), id, []crumb{{id, "/p/" + p.Name + "/t/" + id}})
}

// showLog shows the log file that the address names, from dir only. owner and
// crumbs say whose log it is.
func (s *Server) showLog(w http.ResponseWriter, r *http.Request, p *scheduler.Project, dir, owner string, crumbs []crumb) {
	name := r.PathValue("file")
	path, ok := safeFile(dir, name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("raw") != "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeFile(w, r, path)
		return
	}
	d := logData{Proj: p.Name, ID: owner, File: name}
	if strings.HasSuffix(name, ".jsonl") {
		d.Entries = summarize(path)
	} else {
		b, _ := os.ReadFile(path)
		d.Raw = string(b)
	}
	s.render(w, r, "log.html", page{Title: name + " · " + owner,
		Crumbs: slices.Concat([]crumb{{p.Name, "/p/" + p.Name}}, crumbs, []crumb{{name, ""}}), Data: d})
}

// summarize turns a stream-json log into readable steps.
func summarize(path string) []logEntry {
	f, err := os.Open(path)
	if err != nil {
		return []logEntry{{Kind: "error", Title: "can't open", Body: err.Error()}}
	}
	defer f.Close()
	var out []logEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		out = append(out, parseLine(sc.Bytes())...)
	}
	return out
}

// parseLine returns the steps in one line of a stream-json log: none if the
// line is unknown or broken.
func parseLine(line []byte) []logEntry {
	var e struct {
		Type, Subtype string
		Model         string   `json:"model"`
		Tools         []string `json:"tools"`
		Message       struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		Result    string  `json:"result"`
		IsError   bool    `json:"is_error"`
		NumTurns  int     `json:"num_turns"`
		Cost      float64 `json:"total_cost_usd"`
		Duration  int64   `json:"duration_ms"`
		Error     string  `json:"error"`
		Attempt   int     `json:"attempt"`
		RateLimit *struct {
			Status string `json:"status"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(line, &e) != nil {
		return nil
	}
	var out []logEntry
	switch e.Type {
	case "system":
		switch e.Subtype {
		case "init":
			out = append(out, logEntry{Kind: "info", Title: "start · " + e.Model, Body: "tools: " + strings.Join(e.Tools, ", ")})
		case "api_retry":
			out = append(out, logEntry{Kind: "error", Title: fmt.Sprintf("API retry %d", e.Attempt), Body: e.Error})
		}
	case "assistant", "user":
		var items []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			Content  json.RawMessage `json:"content"`
			IsError  bool            `json:"is_error"`
		}
		if json.Unmarshal(e.Message.Content, &items) != nil {
			return nil
		}
		for _, it := range items {
			switch it.Type {
			case "text":
				if strings.TrimSpace(it.Text) != "" {
					out = append(out, logEntry{Kind: "text", Title: "Claude", Body: it.Text})
				}
			case "thinking":
				// Empty when Claude Code sends no summary.
				if strings.TrimSpace(it.Thinking) != "" {
					out = append(out, logEntry{Kind: "thinking", Title: "thinking", Body: it.Thinking})
				}
			case "tool_use":
				out = append(out, logEntry{Kind: "tool", Title: it.Name, Body: toolInput(it.Input), Input: it.Input})
			case "tool_result":
				body := toolResult(it.Content)
				kind := "result"
				if it.IsError {
					kind = "error"
				}
				out = append(out, logEntry{Kind: kind, Title: "result", Body: clip(body, 1500)})
			}
		}
	case "result":
		title := fmt.Sprintf("done · %s · %d turns · %s · ≈$%.3f", e.Subtype, e.NumTurns,
			(time.Duration(e.Duration) * time.Millisecond).Round(time.Second), e.Cost)
		kind := "info"
		if e.IsError {
			kind = "error"
		}
		out = append(out, logEntry{Kind: kind, Title: title, Body: clip(e.Result, 4000)})
	}
	return out
}

func toolInput(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	for _, k := range []string{"command", "file_path", "pattern", "path"} {
		if v, ok := m[k].(string); ok {
			rest := ""
			if k == "pattern" {
				if p, ok := m["path"].(string); ok {
					rest = "  in " + p
				}
			}
			return v + rest
		}
	}
	b, _ := json.Marshal(m)
	return clip(string(b), 600)
}

func toolResult(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return string(raw)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n… (cut; see raw log)"
}

// ---- report ----

type stepStat struct {
	Step        string
	Runs, Turns int
	Time        time.Duration
	Cost        float64
}

type taskReport struct {
	View    scheduler.TaskView
	Steps   []stepStat
	Retries int
	Time    time.Duration
	Cost    float64
	Turns   int
}

type reportData struct {
	Proj        string
	Tasks       []taskReport
	ByStep      []stepStat
	Time        time.Duration
	Cost        float64
	Turns, Done int
}

func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	snap := p.Snapshot()
	d := reportData{Proj: p.Name}
	all := map[string]*stepStat{}
	count := func(m map[string]*stepStat, run state.Run) {
		st := m[run.Step]
		if st == nil {
			st = &stepStat{Step: run.Step}
			m[run.Step] = st
		}
		st.Runs++
		st.Turns += run.Turns
		st.Time += time.Duration(run.DurationMS) * time.Millisecond
		st.Cost += run.CostUSD
	}
	for _, v := range snap.Tasks {
		tr := taskReport{View: v}
		runs, _ := p.Store.Runs(v.Task.ID)
		per := map[string]*stepStat{}
		for _, run := range runs {
			count(per, run)
			count(all, run)
			tr.Time += time.Duration(run.DurationMS) * time.Millisecond
			tr.Cost += run.CostUSD
			tr.Turns += run.Turns
		}
		for _, st := range per {
			tr.Steps = append(tr.Steps, *st)
			tr.Retries += st.Runs - 1
		}
		sort.Slice(tr.Steps, func(i, j int) bool { return stepOrder(tr.Steps[i].Step) < stepOrder(tr.Steps[j].Step) })
		d.Tasks = append(d.Tasks, tr)
		d.Time += tr.Time
		d.Cost += tr.Cost
		d.Turns += tr.Turns
		if v.State.State == state.Done {
			d.Done++
		}
	}
	reviews, _ := p.Store.Reviews() // of the whole project: they belong to no task
	for _, rv := range reviews {
		runs, _ := p.Store.Runs(state.ReviewID(rv.Number))
		for _, run := range runs {
			count(all, run)
			d.Time += time.Duration(run.DurationMS) * time.Millisecond
			d.Cost += run.CostUSD
			d.Turns += run.Turns
		}
	}
	for _, st := range all {
		d.ByStep = append(d.ByStep, *st)
	}
	sort.Slice(d.ByStep, func(i, j int) bool { return stepOrder(d.ByStep[i].Step) < stepOrder(d.ByStep[j].Step) })
	s.render(w, r, "report.html", page{Title: "report · " + p.Name,
		Crumbs: []crumb{{p.Name, "/p/" + p.Name}, {"report", ""}}, Data: d})
}

func stepOrder(s string) int {
	for i, n := range []string{"plan", "plan_review", "code", "code_review", "resolve", "commit_message", "project_review"} {
		if n == s {
			return i
		}
	}
	return 99
}
