package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"smc-runner/internal/secret"
)

func TestJiraIssue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("smc jira must only read, got %s", r.Method)
		}
		if strings.HasSuffix(r.URL.Path, "/transitions") {
			io.WriteString(w, `{"transitions":[{"id":"1","name":"Start","to":{"name":"In Progress"}},{"id":"2","name":"Finish","to":{"name":"Done"}}]}`)
			return
		}
		io.WriteString(w, `{"key":"CT-123","fields":{"summary":"Login","description":"Add a page.","status":{"name":"To Do","statusCategory":{"key":"new"}}}}`)
	}))
	defer srv.Close()
	t.Setenv(secret.JiraToken, "tok-should-not-leak")
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("jira:\n  url: "+srv.URL+"\n  email: me@company.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := jiraIssue(cfg, "CT-123", &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"CT-123 - Login", "To Do (new)", srv.URL + "/browse/CT-123", "Add a page.", "In Progress, Done"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("want %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "tok-should-not-leak") {
		t.Errorf("token printed:\n%s", out.String())
	}
}

func TestJiraIssueNotConfigured(t *testing.T) {
	err := jiraIssue(filepath.Join(t.TempDir(), "nope.yaml"), "CT-123", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "jira is not configured") {
		t.Fatalf("got %v", err)
	}
}
