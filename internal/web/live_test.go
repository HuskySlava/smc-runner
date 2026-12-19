package web

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/claude"
	"smc-runner/internal/state"
)

// Log lines as Claude writes them.
func logLine(typ string, item map[string]any) string {
	b, _ := json.Marshal(map[string]any{"type": typ, "message": map[string]any{"content": []any{item}}})
	return string(b) + "\n"
}

func toolLine(name string, input map[string]any) string {
	return logLine("assistant", map[string]any{"type": "tool_use", "name": name, "input": input})
}

func textLine(text string) string {
	return logLine("assistant", map[string]any{"type": "text", "text": text})
}

func thinkingLine(text string) string {
	return logLine("assistant", map[string]any{"type": "thinking", "thinking": text, "signature": "sig-secret"})
}

func resultLine(text string, isError bool) string {
	return logLine("user", map[string]any{"type": "tool_result", "content": text, "is_error": isError})
}

func TestLiveText(t *testing.T) {
	type in = map[string]any
	for _, tt := range []struct{ name, line, want string }{
		{"read", toolLine("Read", in{"file_path": "/w/internal/web/web.go"}), "reads internal/web/web.go"},
		{"edit", toolLine("Edit", in{"file_path": "/w/a.css", "old_string": "x"}), "edits a.css"},
		{"write", toolLine("Write", in{"file_path": "/w/new.go", "content": "x"}), "writes new.go"},
		{"bash", toolLine("Bash", in{"command": "go test /w/internal/web"}), "runs go test /w/internal/web"},
		{"bash with more lines", toolLine("Bash", in{"command": "a\n\tb  c\n"}), "runs a b c"},
		{"grep", toolLine("Grep", in{"pattern": "func .*", "path": "/w/internal"}), "searches for func .* in internal"},
		{"grep everywhere", toolLine("Grep", in{"pattern": "x"}), "searches for x"},
		{"grep in the worktree", toolLine("Grep", in{"pattern": "x", "path": "/w"}), "searches for x"},
		{"glob", toolLine("Glob", in{"pattern": "**/*.go", "path": "/w/cmd"}), "looks for files **/*.go in cmd"},
		{"glob in the worktree", toolLine("Glob", in{"pattern": "*.go", "path": "."}), "looks for files *.go"},
		{"no input", toolLine("Read", in{}), "Read"},
		{"other tool", toolLine("WebFetch", in{"url": "https://example.com"}), "WebFetch"},
		{"text", textLine("The tests pass,\nnow the README"), "says: The tests pass, now the README"},
		{"long text", textLine(strings.Repeat("ż", 200)), "says: " + strings.Repeat("ż", 154) + "…"},
		{"thinking", thinkingLine("The test is wrong,\n\nnot the code"), "thinks: The test is wrong, not the code"},
		{"long thinking", thinkingLine(strings.Repeat("ż", 200)), "thinks: " + strings.Repeat("ż", 152) + "…"},
		{"error", resultLine("no such file", true), "error: no such file"},
		{"empty error", resultLine("", true), "error: result"},
		{"retry", `{"type":"system","subtype":"api_retry","attempt":2,"error":"overloaded"}`, "error: API retry 2: overloaded"},
		{"result", resultLine("ok", false), ""},
		{"start", `{"type":"system","subtype":"init","model":"opus"}`, ""},
		{"end", `{"type":"result","subtype":"success","result":"done"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			es := parseLine([]byte(tt.line))
			if len(es) != 1 {
				t.Fatalf("entries: %+v", es)
			}
			if got, ok := liveText(es[0], "/w"); got != tt.want || ok != (tt.want != "") {
				t.Fatalf("got %q %v, want %q", got, ok, tt.want)
			}
		})
	}
}

func TestEmptyThinking(t *testing.T) {
	for _, text := range []string{"", " \n\t"} {
		if got := parseLine([]byte(thinkingLine(text))); len(got) != 0 {
			t.Errorf("thinking %q: %+v", text, got)
		}
	}
	line := `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"","signature":"sig-secret"},{"type":"text","text":"hi"}]}}`
	if got := parseLine([]byte(line)); len(got) != 1 || got[0].Kind != "text" || got[0].Body != "hi" {
		t.Errorf("empty thinking, then text: %+v", got)
	}
}

func TestRelPath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, link := filepath.Join(root, "real"), filepath.Join(root, "link")
	os.Mkdir(real, 0o755)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ dir, path, want string }{
		{"/w", "/w/a/b.go", "a/b.go"},
		{"/w", "/etc/hosts", "/etc/hosts"},
		{"/w", "/w", "."},
		{"/w", "/w-other/a.go", "/w-other/a.go"},
		{"/w", "a/b.go", "a/b.go"},
		{link, filepath.Join(link, "a.go"), "a.go"},
		{link, filepath.Join(real, "a.go"), "a.go"},
	} {
		if got := relPath(tt.dir, tt.path); got != tt.want {
			t.Errorf("relPath(%q, %q) = %q, want %q", tt.dir, tt.path, got, tt.want)
		}
	}
}

func TestTailLogHalfWrittenLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.jsonl")
	if got := tailLog(path); got != nil {
		t.Fatalf("missing file: %+v", got)
	}
	first, second := textLine("one"), textLine("two")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, half := range []string{second[:20], strings.TrimSuffix(second, "\n")} {
		write(first + half)
		if got := tailLog(path); len(got) != 1 || got[0].Body != "one" || got[0].Offset != 0 {
			t.Fatalf("with %q: %+v", half, got)
		}
	}
	for _, more := range []string{"", textLine("three")} {
		write(first + second + more)
		if got := tailLog(path); len(got) < 2 || got[1].Body != "two" || got[1].Offset != int64(len(first)) || got[1].Index != 0 {
			t.Fatalf("completed: %+v", got)
		}
	}
}

func TestTailLogReadsOnlyTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const at = 40 << 20 // a sparse file: takes no real space
	f.WriteString(textLine("early"))
	if _, err := f.WriteAt([]byte("\n"+textLine("late")), at-1); err != nil {
		t.Fatal(err)
	}
	if got := tailLog(path); len(got) != 1 || got[0].Body != "late" || got[0].Offset != at {
		t.Fatalf("got %+v", got)
	}
}

func TestTailLogLooksPastBigResults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.jsonl")
	filler := strings.Repeat(resultLine(strings.Repeat("y", 1000), false), 5000) // so 4 MB isn't the whole file
	big := resultLine(strings.Repeat("x", 3<<19), false)
	for name, end := range map[string]string{"big": big, "big, then small": big + resultLine("ok", false)} {
		if err := os.WriteFile(path, []byte(filler+textLine("look")+end), 0o644); err != nil {
			t.Fatal(err)
		}
		var said []tailEntry
		for _, e := range tailLog(path) {
			if shown(e.logEntry) {
				said = append(said, e)
			}
		}
		if len(said) != 1 || said[0].Body != "look" || said[0].Offset != int64(len(filler)) {
			t.Fatalf("%s: %+v", name, said)
		}
	}
}

// liveClaude writes a log, tells the test, and works until it is let go.
type liveClaude struct {
	started chan claude.Step
	finish  chan struct{}
}

func (c *liveClaude) Run(ctx context.Context, st claude.Step) (*claude.Result, error) {
	log := toolLine("Read", map[string]any{"file_path": filepath.Join(st.Dir, "<script>.go")}) +
		textLine("<script>alert(1)</script>") + resultLine("secret result", false) + resultLine("denied", true) +
		thinkingLine("<script>hmm</script>") + thinkingLine("")
	if err := os.WriteFile(st.LogPath, []byte(log), 0o644); err != nil {
		return nil, err
	}
	select {
	case c.started <- st:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-c.finish:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return stubClaude{}.Run(ctx, st)
}

func TestLiveOnTaskPage(t *testing.T) {
	cl := &liveClaude{started: make(chan claude.Step), finish: make(chan struct{})}
	_, h, hub := setupWith(t, cl)
	for i, step := range []string{"plan", "plan review"} {
		var st claude.Step
		select {
		case st = <-cl.started:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never started", step)
		}
		file := filepath.Base(st.LogPath)
		if !strings.HasPrefix(file, fmt.Sprintf("%02d-", i+1)) {
			t.Fatalf("%s: log %s", step, file)
		}
		for _, path := range []string{"/p/shop/t/A/live", "/p/shop/t/A"} {
			code, body := get(t, h, path)
			for _, want := range []string{
				"Now: " + step + " · running for", `data-file="` + file + `"`, `href="/p/shop/t/A/log/` + file + `"`, `data-key="0.0"`,
				"<span>reads &lt;script&gt;.go</span>", "<span>says: &lt;script&gt;alert(1)&lt;/script&gt;</span>", "<span>error: denied</span>",
				"<span>thinks: &lt;script&gt;hmm&lt;/script&gt;</span>",
			} {
				if code != 200 || !strings.Contains(body, want) {
					t.Fatalf("%s %s: missing %q (%d):\n%s", step, path, want, code, body)
				}
			}
			if strings.Contains(body, "<script>") || strings.Contains(body, "secret result") {
				t.Fatalf("%s %s: not escaped, or shows a result:\n%s", step, path, body)
			}
			if strings.Count(body, "thinks:") != 1 || strings.Contains(body, "sig-secret") {
				t.Fatalf("%s %s: shows empty thinking, or a signature:\n%s", step, path, body)
			}
		}
		cl.finish <- struct{}{}
	}

	// At the gate nothing runs; the old logs are still there.
	waitState(t, hub, "A", state.PlanApproval)
	if code, body := get(t, h, "/p/shop/t/A/live"); code != 204 || body != "" {
		t.Fatalf("live at the gate: %d %s", code, body)
	}
	_, body := get(t, h, "/p/shop/t/A")
	if strings.Contains(body, "now-lines") || !strings.Contains(body, `data-url="/p/shop/t/A/live" hidden></section>`) || !strings.Contains(body, "01-plan.jsonl") {
		t.Fatalf("page at the gate:\n%s", body)
	}
	for _, path := range []string{"/p/shop/t/NOPE/live", "/p/nope/t/A/live"} {
		if code, _ := get(t, h, path); code != 404 {
			t.Fatalf("%s: %d", path, code)
		}
	}
}
