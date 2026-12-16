package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeProject(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(SMCDir(dir), 0o755)
	if err := os.WriteFile(filepath.Join(SMCDir(dir), "project.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadProjectDefaults(t *testing.T) {
	p, err := LoadProject(writeProject(t, "repos:\n  backend:\n    checks: [go test ./...]\nsteps:\n  code:\n    model: sonnet\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.BaseBranch != "main" || p.Approvals.Plan != "manual" || p.Retries.CodeFix != 3 {
		t.Fatalf("defaults not applied: %+v", p)
	}
	if p.Steps[StepCode].Model != "sonnet" || p.Steps[StepCode].MaxTurns != 100 {
		t.Fatalf("step override/default wrong: %+v", p.Steps[StepCode])
	}
	if p.Steps[StepCommitMessage].Model != "haiku" {
		t.Fatalf("missing step default")
	}
	if p.Repos["backend"].Checks[0] != "go test ./..." {
		t.Fatalf("repos not read")
	}
}

func TestLoadProjectErrors(t *testing.T) {
	for _, y := range []string{"steps:\n  bogus: {}\n", "approvals:\n  plan: maybe\n", "repos: [\n"} {
		if _, err := LoadProject(writeProject(t, y)); err == nil {
			t.Errorf("want error for %q", y)
		}
	}
	if _, err := LoadProject(t.TempDir()); err == nil {
		t.Errorf("want error for missing project.yaml")
	}
}

func TestLoadGlobalMissing(t *testing.T) {
	g, err := LoadGlobal(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil || g.Claude.Bin != "claude" || g.Limits.UsagePauseAt != 0.6 || g.Limits.MaxParallel != 3 {
		t.Fatalf("got %+v %v", g, err)
	}
}
