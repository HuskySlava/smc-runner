// Package claude runs one Claude Code step as a `claude -p` subprocess
// and parses its stream-json output.
package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"smc-runner/internal/secret"
)

// Runner knows how to start the claude binary.
type Runner struct {
	Bin string            // path or name of the claude binary; default "claude"
	Env map[string]string // extra env vars, e.g. CLAUDE_CONFIG_DIR
}

// Step is one `claude -p` invocation.
type Step struct {
	Dir              string   // working directory
	Prompt           string   // user prompt
	Model            string   // e.g. "sonnet"; empty = default
	Tools            []string // built-in tools to make available; nil = default set, empty = none
	AllowedTools     []string // tools that run without a permission prompt
	DisallowedTools  []string
	PermissionMode   string // default "dontAsk"
	SystemPrompt     string // appended to the default system prompt
	SystemPromptFile string // appended to the default system prompt
	MaxTurns         int
	MaxBudgetUSD     float64
	JSONSchema       string // structured output schema; result lands in Result.Structured
	Resume           string // session id to resume
	KeepMCP          bool   // keep the user's MCP servers; default is none (--strict-mcp-config)
	// Glob patterns of CLAUDE.md files (and their like) that must not be loaded.
	SkipInstructions []string
	LogPath          string // full stream-json log; empty = no log
}

// maxArgPrompt is the longest prompt passed as an argument. Linux refuses to
// start a command with one argument over 128 KiB, and a prompt can carry a
// long check output or Jira description.
const maxArgPrompt = 100_000

// pipedNote is the prompt argument when the real prompt is piped in instead
// (the documented `cat file | claude -p "query"`).
const pipedNote = "Your whole task is the text given on standard input. Read it and do what it says."

// piped reports whether the prompt goes in through stdin.
func (s Step) piped() bool { return len(s.Prompt) > maxArgPrompt }

// Args builds the claude command-line arguments for the step.
func (s Step) Args() []string {
	a := []string{"-p", "--output-format", "stream-json", "--verbose"}
	mode := s.PermissionMode
	if mode == "" {
		mode = "dontAsk"
	}
	// Nobody can answer a prompt in an unattended run: deny instead of hang.
	a = append(a, "--permission-mode", mode, "--permission-prompts", "none")
	// Without this, recent models log empty thinking. It is documented only for
	// interactive sessions, so the logs must also work without summaries.
	a = append(a, "--settings", s.settings())
	if s.Model != "" {
		a = append(a, "--model", s.Model)
	}
	if s.Tools != nil {
		a = append(a, "--tools", strings.Join(s.Tools, ","))
	}
	if len(s.AllowedTools) > 0 {
		a = append(a, "--allowedTools", strings.Join(s.AllowedTools, ","))
	}
	if len(s.DisallowedTools) > 0 {
		a = append(a, "--disallowedTools", strings.Join(s.DisallowedTools, ","))
	}
	if s.SystemPrompt != "" {
		a = append(a, "--append-system-prompt", s.SystemPrompt)
	}
	if s.SystemPromptFile != "" {
		a = append(a, "--append-system-prompt-file", s.SystemPromptFile)
	}
	if s.MaxTurns > 0 {
		a = append(a, "--max-turns", strconv.Itoa(s.MaxTurns))
	}
	if s.MaxBudgetUSD > 0 {
		a = append(a, "--max-budget-usd", strconv.FormatFloat(s.MaxBudgetUSD, 'f', -1, 64))
	}
	if s.JSONSchema != "" {
		a = append(a, "--json-schema", s.JSONSchema)
	}
	if s.Resume != "" {
		a = append(a, "--resume", s.Resume)
	}
	if !s.KeepMCP {
		a = append(a, "--strict-mcp-config")
	}
	if s.piped() {
		return append(a, "--", pipedNote)
	}
	return append(a, "--", s.Prompt)
}

// settings is the JSON for --settings.
func (s Step) settings() string {
	b, _ := json.Marshal(struct {
		Thinking bool     `json:"showThinkingSummaries"`
		Excludes []string `json:"claudeMdExcludes,omitempty"`
	}{true, s.SkipInstructions})
	return string(b)
}

// Run executes the step and returns its parsed result. err is non-nil when
// the process could not start or produced no result event; check
// Result.IsError and Result.ExitCode for in-run failures.
func (r Runner) Run(ctx context.Context, s Step) (*Result, error) {
	bin := r.Bin
	if bin == "" {
		bin = "claude"
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, s.Args()...)
	cmd.Dir = s.Dir
	cmd.Env = r.env()
	if s.piped() {
		cmd.Stdin = strings.NewReader(s.Prompt)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	var out io.Reader = stdout
	if s.LogPath != "" {
		f, err := os.Create(s.LogPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		out = io.TeeReader(stdout, f)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}

	res := &Result{}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		res.apply(sc.Bytes())
		if res.RateLimit != nil && res.RateLimit.IsUsingOverage && !res.KilledForOverage {
			// Never spend usage credits: stop the run as soon as we see it.
			res.KilledForOverage = true
			cancel()
		}
	}
	scanErr := sc.Err()
	waitErr := cmd.Wait()

	res.Stderr = tail(stderr.String(), 4096)
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
	}
	switch {
	case res.KilledForOverage:
		return res, errors.New("stopped: run started using usage credits")
	case scanErr != nil:
		return res, fmt.Errorf("read output: %w", scanErr)
	case !res.GotResult:
		return res, fmt.Errorf("no result event (exit %d): %s", res.ExitCode, res.Stderr)
	}
	return res, nil
}

// env is the parent environment minus ANTHROPIC_API_KEY (in -p mode a
// present key is always used, which would bill the API instead of the
// subscription) and smc's own secrets, plus Runner.Env. Runner.Env can't
// bring a secret back, by name or by $expansion.
func (r Runner) env() []string {
	var env []string
	for _, kv := range secret.Strip(os.Environ()) {
		k, _, _ := strings.Cut(kv, "=")
		if k == "ANTHROPIC_API_KEY" {
			continue
		}
		if _, override := r.Env[k]; override {
			continue
		}
		env = append(env, kv)
	}
	lookup := func(name string) string {
		if secret.Is(name) {
			return ""
		}
		return os.Getenv(name)
	}
	for k, v := range r.Env {
		if secret.Is(k) {
			continue
		}
		env = append(env, k+"="+os.Expand(v, lookup))
	}
	return env
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
