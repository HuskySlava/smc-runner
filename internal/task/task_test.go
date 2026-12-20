package task

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	src := "---\nid: SA-1\ntitle: CLI\nrepo: sample\ndepends_on: [SA-0]\n---\nAdd a flag.\n\nMore text.\n"
	tk, err := Parse("SA-1.md", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if tk.ID != "SA-1" || tk.Title != "CLI" || tk.Repo != "sample" || len(tk.DependsOn) != 1 || tk.Body != "Add a flag.\n\nMore text." {
		t.Fatalf("bad task: %+v", tk)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"no header":  "just text",
		"open":       "---\nid: X\n",
		"no id":      "---\ntitle: T\nrepo: r\n---\nbody",
		"no repo":    "---\nid: X\ntitle: T\n---\nbody",
		"empty body": "---\nid: X\ntitle: T\nrepo: r\n---\n\n",
		"lower key":  "---\nid: X\ntitle: T\nrepo: r\njira: ct-1\n---\nbody",
		"number key": "---\nid: X\ntitle: T\nrepo: r\njira: 123\n---\nbody",
	}
	for name, src := range cases {
		if _, err := Parse("x.md", []byte(src)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestParseJiraLinkAllowsEmptyBody(t *testing.T) {
	tk, err := Parse("x.md", []byte("---\nid: X\ntitle: T\nrepo: r\njira: CT-1\n---\n"))
	if err != nil || tk.Jira != "CT-1" || tk.Body != "" {
		t.Fatalf("got %+v %v", tk, err)
	}
}

func TestLoadDirDuplicate(t *testing.T) {
	dir := t.TempDir()
	f := "---\nid: X\ntitle: T\nrepo: r\n---\nbody\n"
	os.WriteFile(filepath.Join(dir, "a.md"), []byte(f), 0o644)
	os.WriteFile(filepath.Join(dir, "b.md"), []byte(f), 0o644)
	os.WriteFile(filepath.Join(dir, "c.md"), []byte("broken"), 0o644)
	ts, err := LoadDir(dir)
	if err == nil || !strings.Contains(err.Error(), "duplicate") || !strings.Contains(err.Error(), "c.md") {
		t.Fatalf("want duplicate and parse errors, got %v", err)
	}
	if len(ts) != 1 {
		t.Fatalf("the valid task should still load, got %d", len(ts))
	}
}

func TestLoadSample(t *testing.T) {
	ts, err := LoadDir("../../testdata/tasks")
	if err != nil || len(ts) != 1 || ts[0].ID != "SA-1" {
		t.Fatalf("got %v %v", ts, err)
	}
}

func TestParseHuman(t *testing.T) {
	tk, err := Parse("H.md", []byte("---\nid: H-1\ntitle: Apply\nhuman: true\njira: BE-12\n---\nRun the migration.\n"))
	if err != nil {
		t.Fatal(err)
	}
	// No repo needed, and the issue is only a link: nothing reads or moves it.
	if !tk.Human || tk.Repo != "" || tk.Jira != "" || tk.JiraLink != "BE-12" || tk.Body != "Run the migration." {
		t.Fatalf("bad human task: %+v", tk)
	}
	if _, err := Parse("H.md", []byte("---\nid: H-1\ntitle: Apply\nhuman: true\njira: BE-12\n---\n")); err == nil {
		t.Fatal("a human task with no instructions must be refused")
	}
}
