package claude

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smc-runner/internal/secret"
)

const okStream = `{"type":"system","subtype":"init","session_id":"s-1","model":"claude-haiku-5-5"}
{"type":"assistant","message":{"content":[]},"session_id":"s-1"}
not json at all
{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":500,"error_status":529,"error":"overloaded","session_id":"s-1"}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1797459600,"rateLimitType":"five_hour","overageStatus":"rejected","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.08,"resetsAt":1797459600,"status":"allowed"}}},"session_id":"s-1"}
{"type":"result","subtype":"success","is_error":false,"result":"{\"verdict\":\"decline\"}","structured_output":{"verdict":"decline","comments":["too vague"]},"session_id":"s-1","total_cost_usd":0.0041,"num_turns":2,"duration_ms":1551,"terminal_reason":"completed","usage":{"input_tokens":2,"output_tokens":189,"cache_creation_input_tokens":20354,"cache_read_input_tokens":0},"permission_denials":[]}
`

func TestArgs(t *testing.T) {
	s := Step{
		Prompt:           "do it",
		Model:            "haiku",
		Tools:            []string{"Read", "Grep"},
		SystemPromptFile: "p.md",
		MaxTurns:         5,
		MaxBudgetUSD:     0.5,
		JSONSchema:       `{"type":"object"}`,
		Resume:           "s-1",
	}
	got := strings.Join(s.Args(), " ")
	want := `-p --output-format stream-json --verbose --permission-mode dontAsk --permission-prompts none --settings {"showThinkingSummaries":true} --model haiku --tools Read,Grep --append-system-prompt-file p.md --max-turns 5 --max-budget-usd 0.5 --json-schema {"type":"object"} --resume s-1 --strict-mcp-config -- do it`
	if got != want {
		t.Fatalf("args\n got: %s\nwant: %s", got, want)
	}

	none := Step{Prompt: "x", Tools: []string{}, KeepMCP: true}.Args()
	if i := slices.Index(none, "--tools"); i < 0 || none[i+1] != "" {
		t.Fatalf("empty Tools should pass --tools \"\": %v", none)
	}
	if slices.Contains(none, "--strict-mcp-config") {
		t.Fatalf("KeepMCP should drop --strict-mcp-config")
	}
	if i := slices.Index(none, "--settings"); i < 0 || none[i+1] != `{"showThinkingSummaries":true}` {
		t.Fatalf("every step should ask for thinking summaries: %v", none)
	}
	skip := Step{Prompt: "x", SkipInstructions: []string{"/w/**"}}.Args()
	if i := slices.Index(skip, "--settings"); i < 0 || skip[i+1] != `{"showThinkingSummaries":true,"claudeMdExcludes":["/w/**"]}` {
		t.Fatalf("skipped instruction files should be in the settings: %v", skip)
	}
}

func TestApply(t *testing.T) {
	r := &Result{}
	for _, l := range strings.Split(okStream, "\n") {
		r.apply([]byte(l))
	}
	if !r.GotResult || r.SessionID != "s-1" || r.Subtype != "success" || r.NumTurns != 2 {
		t.Fatalf("bad result: %+v", r)
	}
	if r.Usage.OutputTokens != 189 || r.CostUSD != 0.0041 {
		t.Fatalf("bad usage/cost: %+v %v", r.Usage, r.CostUSD)
	}
	if len(r.Retries) != 1 || r.Retries[0].Error != "overloaded" {
		t.Fatalf("bad retries: %+v", r.Retries)
	}
	if w := r.RateLimit.Windows["five_hour"]; w.Utilization != 0.08 {
		t.Fatalf("bad rate limit: %+v", r.RateLimit)
	}
	var v struct {
		Verdict  string   `json:"verdict"`
		Comments []string `json:"comments"`
	}
	if err := r.Decode(&v); err != nil || v.Verdict != "decline" || len(v.Comments) != 1 {
		t.Fatalf("decode: %v %+v", err, v)
	}
	if hit, _ := r.LimitHit(); hit {
		t.Fatalf("limit should not be hit")
	}
}

func TestLimitHit(t *testing.T) {
	r := &Result{}
	r.apply([]byte(`{"type":"system","subtype":"api_retry","attempt":1,"error":"rate_limit","error_status":429,"usage_limit":{"resets_at":1797459600,"rate_limit_type":"five_hour"}}`))
	if hit, at := r.LimitHit(); !hit || at.Unix() != 1797459600 {
		t.Fatalf("want hit at reset, got %v %v", hit, at)
	}

	r = &Result{IsError: true, Text: "You've hit your session limit · resets 3:45pm"}
	if hit, _ := r.LimitHit(); !hit {
		t.Fatalf("want hit from result text")
	}
}

// fakeClaude writes a script that prints the given stream and exits.
func fakeClaude(t *testing.T, stream string, exit int) string {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, "stream.jsonl")
	if err := os.WriteFile(data, []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\necho \"$CLAUDE_CONFIG_DIR|${ANTHROPIC_API_KEY:-unset}|${SMC_JIRA_TOKEN:-unset}|${SMC_BITBUCKET_TOKEN:-unset}\" >&2\ncat " + data + "\nexit " + string(rune('0'+exit)) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestRun(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-not-leak")
	t.Setenv(secret.JiraToken, "tok-should-not-leak")
	t.Setenv(secret.BitbucketToken, "tok-should-not-leak")
	log := filepath.Join(t.TempDir(), "step.jsonl")
	r := Runner{Bin: fakeClaude(t, okStream, 0), Env: map[string]string{"CLAUDE_CONFIG_DIR": "/cfg"}}

	res, err := r.Run(context.Background(), Step{Prompt: "x", LogPath: log})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "s-1" || res.ExitCode != 0 {
		t.Fatalf("bad result: %+v", res)
	}
	if got := strings.TrimSpace(res.Stderr); got != "/cfg|unset|unset|unset" {
		t.Fatalf("env not passed/stripped correctly: %q", got)
	}
	b, _ := os.ReadFile(log)
	if string(b) != okStream {
		t.Fatalf("log should hold the full stream")
	}
}

// A prompt too long for one argument goes in through stdin.
func TestLongPromptIsPiped(t *testing.T) {
	dir := t.TempDir()
	bin, got := filepath.Join(dir, "claude"), filepath.Join(dir, "stdin")
	script := "#!/bin/sh\ncat > " + got + "\necho '{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"ok\"}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("0123456789", maxArgPrompt/10) + "!"
	for _, prompt := range []string{"short", long} {
		s := Step{Dir: dir, Prompt: prompt}
		args := s.Args()
		res, err := Runner{Bin: bin}.Run(context.Background(), s)
		if err != nil || res.Text != "ok" {
			t.Fatalf("run: %+v %v", res, err)
		}
		in, _ := os.ReadFile(got)
		if prompt == long {
			if args[len(args)-1] != pipedNote || string(in) != long {
				t.Fatalf("long prompt: last argument %.40q, %d bytes on stdin", args[len(args)-1], len(in))
			}
		} else if args[len(args)-1] != prompt || len(in) != 0 {
			t.Fatalf("short prompt: last argument %q, stdin %q", args[len(args)-1], in)
		}
	}
}

func TestEnvCantBringSecretsBack(t *testing.T) {
	t.Setenv("SMC_TEST_PLAIN", "plain")
	for _, name := range []string{secret.JiraToken, secret.BitbucketToken} {
		t.Setenv(name, "tok-should-not-leak")
	}
	env := Runner{Env: map[string]string{
		secret.JiraToken:      "tok-should-not-leak",
		secret.BitbucketToken: "tok-should-not-leak",
		"A":                   "$SMC_JIRA_TOKEN",
		"B":                   "x${SMC_BITBUCKET_TOKEN}y",
		"C":                   "$SMC_TEST_PLAIN/c",
	}}.env()
	s := strings.Join(env, "\n")
	for _, bad := range []string{"tok-should-not-leak", secret.JiraToken, secret.BitbucketToken} {
		if strings.Contains(s, bad) {
			t.Fatalf("%s in env:\n%s", bad, s)
		}
	}
	for _, want := range []string{"A=", "B=xy", "C=plain/c"} {
		if !slices.Contains(env, want) {
			t.Errorf("want %q in %v", want, env)
		}
	}
}

func TestRunNoResult(t *testing.T) {
	r := Runner{Bin: fakeClaude(t, `{"type":"system","subtype":"init","session_id":"s-2"}`+"\n", 1)}
	res, err := r.Run(context.Background(), Step{Prompt: "x"})
	if err == nil || res.ExitCode != 1 {
		t.Fatalf("want error and exit 1, got %v %+v", err, res)
	}
}

func TestRunStopsOnOverage(t *testing.T) {
	stream := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":true},"session_id":"s-3"}` + "\n" +
		`{"type":"result","subtype":"success","result":"spent credits","session_id":"s-3"}` + "\n"
	r := Runner{Bin: fakeClaude(t, stream, 0)}
	res, err := r.Run(context.Background(), Step{Prompt: "x"})
	if err == nil || !res.KilledForOverage {
		t.Fatalf("want overage stop, got %v %+v", err, res)
	}
}
