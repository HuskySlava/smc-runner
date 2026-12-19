package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"smc-runner/internal/scheduler"
)

const (
	liveLines = 50  // live.js keeps as many
	liveWidth = 160 // characters in a line
)

// liveData is what Claude is doing right now on a task.
type liveData struct {
	Step  string
	File  string // the log's name
	URL   string // the log's page
	Time  time.Duration
	Lines []liveLine
}

type liveLine struct {
	Key  string // "offset.index" in the log; only grows, so live.js knows what is new
	Text string
	Bad  bool
}

// liveNow returns what the task's running step is doing, or nil if none runs.
func liveNow(p *scheduler.Project, id string) *liveData {
	c, ok := p.Engine.Current(id)
	if !ok {
		return nil
	}
	file := filepath.Base(c.LogPath)
	d := &liveData{Step: c.Step, File: file, URL: "/p/" + p.Name + "/t/" + id + "/log/" + file, Time: time.Since(c.Start)}
	for _, e := range tailLog(c.LogPath) {
		if text, ok := liveText(e.logEntry, c.Dir); ok {
			d.Lines = append(d.Lines, liveLine{Key: fmt.Sprintf("%d.%d", e.Offset, e.Index), Text: text, Bad: e.Kind == "error"})
		}
	}
	if len(d.Lines) > liveLines {
		d.Lines = d.Lines[len(d.Lines)-liveLines:]
	}
	return d
}

// live sends the "now" section of the task page, or 204 if no step runs.
func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	p := s.projectOr404(w, r)
	if p == nil {
		return
	}
	id := r.PathValue("id")
	if p.Task(id) == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	d := liveNow(p, id)
	if d == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "live", d); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type tailEntry struct {
	logEntry
	Offset int64 // where its line starts in the file
	Index  int   // its place among the line's entries
}

// tailLog returns the entries at the end of a log that is being written. It
// reads only the end of the file, and further back only if there is nothing to
// show in it: one tool result can be many MB.
func tailLog(path string) []tailEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil // not written yet
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	var out []tailEntry
	for _, window := range []int64{1 << 20, 4 << 20, 16 << 20} {
		start := max(0, fi.Size()-window)
		buf := make([]byte, fi.Size()-start)
		n, _ := f.ReadAt(buf, start)
		out = parseTail(buf[:n], start)
		if start == 0 || slices.ContainsFunc(out, func(e tailEntry) bool { return shown(e.logEntry) }) {
			break
		}
	}
	return out
}

// parseTail parses the complete lines in buf, which was read from offset start.
func parseTail(buf []byte, start int64) []tailEntry {
	pos := 0
	if start > 0 { // most likely in the middle of a line
		pos = bytes.IndexByte(buf, '\n') + 1
		if pos == 0 {
			return nil
		}
	}
	var out []tailEntry
	for {
		n := bytes.IndexByte(buf[pos:], '\n')
		if n < 0 {
			return out // the rest is still being written
		}
		for i, e := range parseLine(buf[pos : pos+n]) {
			out = append(out, tailEntry{logEntry: e, Offset: start + int64(pos), Index: i})
		}
		pos += n + 1
	}
}

// shown reports whether the live log has a line for e.
func shown(e logEntry) bool {
	return e.Kind == "tool" || e.Kind == "text" || e.Kind == "thinking" || e.Kind == "error"
}

// liveText says in one short line what e does. dir is the step's folder. ok is
// false for entries the live log leaves out.
func liveText(e logEntry, dir string) (text string, ok bool) {
	if !shown(e) {
		return "", false
	}
	switch e.Kind {
	case "tool":
		text = toolText(e, dir)
	case "text":
		text = "says: " + e.Body
	case "thinking":
		text = "thinks: " + e.Body
	case "error":
		switch {
		case e.Body == "":
			text = "error: " + e.Title
		case e.Title == "result":
			text = "error: " + e.Body
		default:
			text = "error: " + e.Title + ": " + e.Body
		}
	}
	return trunc(liveWidth, text), true
}

func toolText(e logEntry, dir string) string {
	var m map[string]any
	json.Unmarshal(e.Input, &m) // broken input: only the name is shown
	arg := func(k string) string { s, _ := m[k].(string); return s }
	path, pattern := arg("file_path"), arg("pattern")
	in := ""
	if p := arg("path"); p != "" {
		if p = relPath(dir, p); filepath.Clean(p) != "." {
			in = " in " + p
		}
	}
	switch {
	case e.Title == "Read" && path != "":
		return "reads " + relPath(dir, path)
	case e.Title == "Edit" && path != "":
		return "edits " + relPath(dir, path)
	case e.Title == "Write" && path != "":
		return "writes " + relPath(dir, path)
	case e.Title == "Bash" && arg("command") != "":
		return "runs " + arg("command")
	case e.Title == "Grep" && pattern != "":
		return "searches for " + pattern + in
	case e.Title == "Glob" && pattern != "":
		return "looks for files " + pattern + in
	}
	return e.Title
}

// relPath makes path relative to dir if it is inside it.
func relPath(dir, path string) string {
	if !filepath.IsAbs(path) {
		return path
	}
	dirs := []string{dir}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dirs = append(dirs, real) // Claude may report resolved paths
	}
	for _, d := range dirs {
		if rel, err := filepath.Rel(d, path); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return path
}
