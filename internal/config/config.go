// Package config loads the global config and per-project config, with defaults.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"smc-runner/internal/codehost"
)

// Global is ~/.config/smc-runner/config.yaml (or $XDG_CONFIG_HOME/...).
type Global struct {
	Claude struct {
		Bin string            `yaml:"bin"` // default "claude"
		Env map[string]string `yaml:"env"` // e.g. CLAUDE_CONFIG_DIR: $HOME/.claude-personal
	} `yaml:"claude"`
	Limits struct {
		MaxParallel  int     `yaml:"max_parallel"`   // default 3
		UsagePauseAt float64 `yaml:"usage_pause_at"` // 0..1, default 0.6; 0 = only at the limit itself
	} `yaml:"limits"`
	Notifications struct {
		Enabled   bool `yaml:"enabled"`    // default true
		UsageStep int  `yaml:"usage_step"` // percent, default 5; 0 = no usage notifications
	} `yaml:"notifications"`
	// Optional. The token comes only from the env var SMC_JIRA_TOKEN.
	Jira struct {
		URL   string `yaml:"url"` // e.g. https://company.atlassian.net
		Email string `yaml:"email"`
	} `yaml:"jira"`
	// Optional. The token comes only from the env var SMC_BITBUCKET_TOKEN.
	Bitbucket struct {
		Email string `yaml:"email"` // default: jira.email; read it with BitbucketEmail
	} `yaml:"bitbucket"`
	Projects []string `yaml:"projects"`
}

// BitbucketEmail is the Atlassian account that owns the Bitbucket token.
func (g *Global) BitbucketEmail() string {
	if e := strings.TrimSpace(g.Bitbucket.Email); e != "" {
		return e
	}
	return strings.TrimSpace(g.Jira.Email)
}

// Step configures one AI step.
type Step struct {
	Model        string   `yaml:"model"`
	Prompt       string   `yaml:"prompt"` // file in .smc/prompts/, else the built-in default
	MaxTurns     int      `yaml:"max_turns"`
	MaxBudgetUSD float64  `yaml:"max_budget_usd"`
	AllowedTools []string `yaml:"allowed_tools"` // extra, on top of the step's built-in set
}

// Repo is one repo folder inside the project.
type Repo struct {
	Checks []string `yaml:"checks"` // shell commands run in the worktree after coding
	Host   string   `yaml:"host"`   // "github" or "bitbucket"; default: told from origin
	// Branch this repo's PRs target and merge into; default: the project's base_branch.
	BaseBranch string `yaml:"base_branch"`
	// The steps don't load the repo's own CLAUDE.md and AGENTS.md files: for a
	// repo whose instructions are written for another workflow.
	SkipClaudeMD bool `yaml:"skip_claude_md"`
}

// Project is <project>/.smc/project.yaml.
type Project struct {
	Dir          string          `yaml:"-"`
	BaseBranch   string          `yaml:"base_branch"`   // default "main"; a repo can set its own, read it with Base
	CommitFormat string          `yaml:"commit_format"` // default "{id} - {title} - {summary}"
	Repos        map[string]Repo `yaml:"repos"`
	Steps        map[string]Step `yaml:"steps"` // keys: see StepNames
	Approvals    struct {
		Plan string `yaml:"plan"` // "manual" (default) or "auto"
		Code string `yaml:"code"`
	} `yaml:"approvals"`
	Retries struct {
		PlanReview int `yaml:"plan_review"` // default 3
		CodeFix    int `yaml:"code_fix"`    // default 3
		Conflicts  int `yaml:"conflicts"`   // default 3
	} `yaml:"retries"`
	MaxParallel int `yaml:"max_parallel"` // 0 = only the global limit
	// Where a task's linked Jira issue goes as the task moves; Off = don't move.
	Jira struct {
		StartStatus  string `yaml:"start_status"`  // coding starts; default "In Progress"
		ReviewStatus string `yaml:"review_status"` // the PR is ready for me; default "In Review"
		MergedStatus string `yaml:"merged_status"` // after the merge; default Off
	} `yaml:"jira"`
}

// Base is the branch a repo's PRs target and merge into.
func (p *Project) Base(repo string) string {
	if b := strings.TrimSpace(p.Repos[repo].BaseBranch); b != "" {
		return b
	}
	return p.BaseBranch
}

// Off as a Jira status means: don't move the issue.
const Off = "off"

// Step names.
const (
	StepPlan          = "plan"
	StepPlanReview    = "plan_review"
	StepCode          = "code"
	StepCodeReview    = "code_review"
	StepCommitMessage = "commit_message"
	StepProjectReview = "project_review" // of the whole project, not of a task
)

var StepNames = []string{StepPlan, StepPlanReview, StepCode, StepCodeReview, StepCommitMessage, StepProjectReview}

var stepDefaults = map[string]Step{
	StepPlan:          {Model: "opus", MaxTurns: 40, MaxBudgetUSD: 5},
	StepPlanReview:    {Model: "opus", MaxTurns: 30, MaxBudgetUSD: 3},
	StepCode:          {Model: "opus", MaxTurns: 100, MaxBudgetUSD: 15},
	StepCodeReview:    {Model: "opus", MaxTurns: 40, MaxBudgetUSD: 5},
	StepCommitMessage: {Model: "haiku", MaxTurns: 3, MaxBudgetUSD: 0.2},
	StepProjectReview: {Model: "fable", MaxTurns: 60, MaxBudgetUSD: 10},
}

// GlobalPath is where the global config lives.
func GlobalPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "smc-runner", "config.yaml")
}

// LoadGlobal reads the global config; a missing file gives defaults.
func LoadGlobal(path string) (*Global, error) {
	g := &Global{}
	// Set before reading, so an explicit false or 0 is kept.
	g.Notifications.Enabled, g.Notifications.UsageStep = true, 5
	g.Limits.UsagePauseAt = 0.6
	if err := readYAML(path, g); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if g.Notifications.UsageStep < 0 {
		return nil, fmt.Errorf("%s: notifications.usage_step must be 0 or more, got %d", path, g.Notifications.UsageStep)
	}
	if g.Claude.Bin == "" {
		g.Claude.Bin = "claude"
	}
	if g.Limits.MaxParallel <= 0 {
		g.Limits.MaxParallel = 3
	}
	if p := g.Limits.UsagePauseAt; p < 0 || p > 1 {
		return nil, fmt.Errorf("%s: limits.usage_pause_at must be from 0 to 1 (0.6 = 60%%), got %v", path, p)
	}
	return g, nil
}

// SMCDir is the project's working folder.
func SMCDir(projectDir string) string { return filepath.Join(projectDir, ".smc") }

// SpecPath is the project's spec. I write it; smc only reads it.
func SpecPath(projectDir string) string { return filepath.Join(SMCDir(projectDir), "SPEC.md") }

// LoadProject reads <dir>/.smc/project.yaml and fills defaults.
func LoadProject(dir string) (*Project, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	p := &Project{}
	if err := readYAML(filepath.Join(SMCDir(abs), "project.yaml"), p); err != nil {
		return nil, err
	}
	p.Dir = abs
	if p.BaseBranch == "" {
		p.BaseBranch = "main"
	}
	if p.CommitFormat == "" {
		p.CommitFormat = "{id} - {title} - {summary}"
	}
	if p.Approvals.Plan == "" {
		p.Approvals.Plan = "manual"
	}
	if p.Approvals.Code == "" {
		p.Approvals.Code = "manual"
	}
	if p.Retries.PlanReview <= 0 {
		p.Retries.PlanReview = 3
	}
	if p.Retries.CodeFix <= 0 {
		p.Retries.CodeFix = 3
	}
	if p.Retries.Conflicts <= 0 {
		p.Retries.Conflicts = 3
	}
	p.Jira.StartStatus = jiraStatus(p.Jira.StartStatus, "In Progress")
	p.Jira.ReviewStatus = jiraStatus(p.Jira.ReviewStatus, "In Review")
	p.Jira.MergedStatus = jiraStatus(p.Jira.MergedStatus, Off)
	if p.Steps == nil {
		p.Steps = map[string]Step{}
	}
	for name, d := range stepDefaults {
		s := p.Steps[name]
		if s.Model == "" {
			s.Model = d.Model
		}
		if s.MaxTurns == 0 {
			s.MaxTurns = d.MaxTurns
		}
		if s.MaxBudgetUSD == 0 {
			s.MaxBudgetUSD = d.MaxBudgetUSD
		}
		p.Steps[name] = s
	}
	for name := range p.Steps {
		if _, ok := stepDefaults[name]; !ok {
			return nil, fmt.Errorf("project.yaml: unknown step %q", name)
		}
	}
	for _, v := range []string{p.Approvals.Plan, p.Approvals.Code} {
		if v != "manual" && v != "auto" {
			return nil, fmt.Errorf("project.yaml: approvals must be manual or auto, got %q", v)
		}
	}
	for name, r := range p.Repos {
		if r.Host != "" && r.Host != codehost.GitHub && r.Host != codehost.Bitbucket {
			return nil, fmt.Errorf("project.yaml: repo %s: host must be github or bitbucket, got %q", name, r.Host)
		}
	}
	return p, nil
}

func jiraStatus(v, def string) string {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return def
	case strings.EqualFold(v, Off):
		return Off
	}
	return v
}

func readYAML(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// AddProject appends dir to the projects list in the global config file,
// keeping the rest of the file (and its comments) as is.
func AddProject(path, dir string) error {
	var doc yaml.Node
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: top level is not a mapping", path)
	}
	var list *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "projects" {
			list = root.Content[i+1]
		}
	}
	if list == nil {
		list = &yaml.Node{Kind: yaml.SequenceNode}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "projects"}, list)
	}
	if list.Kind != yaml.SequenceNode {
		list.Kind, list.Tag, list.Value, list.Content = yaml.SequenceNode, "", "", nil
	}
	for _, n := range list.Content {
		if n.Value == dir {
			return nil
		}
	}
	list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: dir})
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}
