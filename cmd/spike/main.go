// Command spike is the M0 test run: plan → plan review → plan fix (resumed
// session) → plan review, all as `claude -p` steps driven from Go.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"smc-runner/internal/claude"
)

const verdictSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","decline"]},"summary":{"type":"string"},"comments":{"type":"array","items":{"type":"string"}}},"required":["verdict","summary","comments"]}`

type verdict struct {
	Verdict  string   `json:"verdict"`
	Summary  string   `json:"summary"`
	Comments []string `json:"comments"`
}

var readOnly = []string{"Read", "Grep", "Glob"}

func main() {
	dir := flag.String("dir", "testdata/sample", "repo to plan against")
	taskPath := flag.String("task", "testdata/tasks/SA-1.md", "task file")
	promptsDir := flag.String("prompts", "prompts", "step prompt files")
	outRoot := flag.String("out", "tmp/spike", "where plans and logs go")
	model := flag.String("model", "haiku", "model for every step")
	configDir := flag.String("claude-config-dir", os.Getenv("CLAUDE_CONFIG_DIR"), "CLAUDE_CONFIG_DIR for claude (which account to use)")
	forceDecline := flag.Bool("force-decline", true, "make the first review decline, to exercise the fix step")
	flag.Parse()

	task, err := os.ReadFile(*taskPath)
	must(err)
	out := filepath.Join(*outRoot, time.Now().Format("20060102-150405"))
	must(os.MkdirAll(out, 0o755))
	absDir, err := filepath.Abs(*dir)
	must(err)
	prompt := func(name string) string {
		p, err := filepath.Abs(filepath.Join(*promptsDir, name))
		must(err)
		return p
	}

	runner := claude.Runner{}
	if *configDir != "" {
		runner.Env = map[string]string{"CLAUDE_CONFIG_DIR": *configDir}
	}
	fmt.Printf("claude config dir: %q\nout: %s\n\n", *configDir, out)

	ctx := context.Background()
	n := 0
	run := func(name string, s claude.Step) *claude.Result {
		n++
		s.Dir, s.Model, s.Tools = absDir, *model, readOnly
		s.LogPath = filepath.Join(out, fmt.Sprintf("%02d-%s.jsonl", n, name))
		if s.MaxTurns == 0 {
			s.MaxTurns = 20
		}
		start := time.Now()
		res, err := runner.Run(ctx, s)
		if res != nil {
			report(name, res, time.Since(start))
		}
		if err != nil {
			log.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			log.Fatalf("%s: step failed (%s): %s", name, res.Subtype, res.Text)
		}
		return res
	}

	// 1. Plan (fresh session).
	plan := run("plan", claude.Step{
		SystemPromptFile: prompt("plan.md"),
		Prompt:           "Task:\n\n" + string(task),
	})
	planSession := plan.SessionID
	save(out, "plan-v1.md", plan.Text)

	// 2. Review (fresh session).
	v1 := review(run, prompt("plan-review.md"), task, plan.Text, *forceDecline)
	if v1.Verdict == "approve" {
		fmt.Println("approved on first review; nothing to fix")
		return
	}

	// 3. Fix (resume the planning session).
	fix := run("plan-fix", claude.Step{
		Resume: planSession,
		Prompt: "Your plan was declined. Review feedback:\n\n- " + strings.Join(v1.Comments, "\n- ") +
			"\n\nWrite the full revised plan, same format.",
	})
	if fix.SessionID != planSession {
		fmt.Printf("NOTE: resume changed session id %s → %s\n", planSession, fix.SessionID)
	}
	save(out, "plan-v2.md", fix.Text)

	// 4. Review again (fresh session).
	v2 := review(run, prompt("plan-review.md"), task, fix.Text, false)
	fmt.Printf("final verdict: %s\n", v2.Verdict)
}

func review(run func(string, claude.Step) *claude.Result, sysPrompt string, task []byte, plan string, forceDecline bool) verdict {
	p := "Task:\n\n" + string(task) + "\n\nPlan:\n\n" + plan
	if forceDecline {
		p += "\n\n(Test run: you must decline and give at least one concrete improvement.)"
	}
	res := run("plan-review", claude.Step{SystemPromptFile: sysPrompt, Prompt: p, JSONSchema: verdictSchema})
	var v verdict
	must(res.Decode(&v))
	fmt.Printf("  verdict: %s — %s\n", v.Verdict, v.Summary)
	for _, c := range v.Comments {
		fmt.Printf("    - %s\n", c)
	}
	return v
}

func report(name string, r *claude.Result, d time.Duration) {
	fmt.Printf("[%s] %s turns=%d cost≈$%.4f out_tokens=%d took=%s session=%s\n",
		name, r.Subtype, r.NumTurns, r.CostUSD, r.Usage.OutputTokens, d.Round(time.Second), r.SessionID)
	if rl := r.RateLimit; rl != nil {
		for k, w := range rl.Windows {
			fmt.Printf("  usage %s: %.0f%% (resets %s)\n", k, w.Utilization*100, time.Unix(w.ResetsAt, 0).Format("Jan 2 15:04"))
		}
		fmt.Printf("  overage: %s, using=%v\n", rl.OverageStatus, rl.IsUsingOverage)
	}
	if hit, at := r.LimitHit(); hit {
		fmt.Printf("  USAGE LIMIT HIT, resets %s\n", at)
	}
	if len(r.PermissionDenials) > 0 {
		fmt.Printf("  permission denials: %d\n", len(r.PermissionDenials))
	}
}

func save(dir, name, s string) {
	must(os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644))
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
