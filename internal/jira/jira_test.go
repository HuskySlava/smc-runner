package jira

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/secret"
)

const token = "tok-should-not-leak"

const transitions = `{"transitions":[
	{"id":"11","name":"Start","to":{"name":"In Progress","statusCategory":{"key":"indeterminate"}}},
	{"id":"21","name":"Finish","to":{"name":"Done","statusCategory":{"key":"done"}}},
	{"id":"31","name":"Close","to":{"name":"Done","statusCategory":{"key":"done"}}}]}`

// fakeJira starts a server and a client for it.
func fakeJira(t *testing.T, h http.HandlerFunc) (*Cloud, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Setenv(secret.JiraToken, token)
	c, err := New(srv.URL, "me@company.com")
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestIssue(t *testing.T) {
	desc := `"Line 1\nLine 2"`
	c, srv := fakeJira(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Method + " " + r.URL.String(); got != "GET /rest/api/2/issue/CT-123?fields=summary,description,status" {
			t.Errorf("request = %s", got)
		}
		if u, p, _ := r.BasicAuth(); u != "me@company.com" || p != token {
			t.Errorf("auth = %s:%s", u, p)
		}
		io.WriteString(w, `{"key":"CT-123","fields":{"summary":"Login","description":`+desc+
			`,"status":{"name":"To Do","statusCategory":{"key":"new"}}}}`)
	})
	want := Issue{Key: "CT-123", Summary: "Login", Description: "Line 1\nLine 2",
		Status: Status{Name: "To Do", Category: "new"}, URL: srv.URL + "/browse/CT-123"}
	got, err := c.Issue(context.Background(), "CT-123")
	if err != nil || *got != want {
		t.Fatalf("got %+v %v, want %+v", got, err, want)
	}

	desc, want.Description = "null", ""
	got, err = c.Issue(context.Background(), "CT-123")
	if err != nil || *got != want {
		t.Fatalf("null description: got %+v %v", got, err)
	}
}

func TestTransitions(t *testing.T) {
	c, _ := fakeJira(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Method + " " + r.URL.String(); got != "GET /rest/api/2/issue/CT-123/transitions" {
			t.Errorf("request = %s", got)
		}
		io.WriteString(w, transitions)
	})
	ts, err := c.Transitions(context.Background(), "CT-123")
	if err != nil || len(ts) != 3 {
		t.Fatalf("got %+v %v", ts, err)
	}
	if want := (Transition{ID: "11", Name: "Start", To: Status{Name: "In Progress", Category: "indeterminate"}}); ts[0] != want {
		t.Fatalf("got %+v, want %+v", ts[0], want)
	}
}

func TestMove(t *testing.T) {
	var posts []string
	list := transitions
	c, _ := fakeJira(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != "/rest/api/2/issue/CT-123/transitions" {
			t.Errorf("url = %s", r.URL)
		}
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			posts = append(posts, string(b))
			if ct := r.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("content type = %q", ct)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		io.WriteString(w, list)
	})
	if err := c.Move(context.Background(), "CT-123", "dONE"); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 1 || posts[0] != `{"transition":{"id":"21"}}` {
		t.Fatalf("posts = %v", posts)
	}

	posts = nil
	err := c.Move(context.Background(), "CT-123", "Review")
	if err == nil || !strings.HasSuffix(err.Error(), "can move to: In Progress, Done") || errors.Is(err, ErrUnavailable) {
		t.Fatalf("no match: %v", err)
	}
	list = `{"transitions":[]}`
	err = c.Move(context.Background(), "CT-123", "Done")
	if err == nil || !strings.Contains(err.Error(), "permission") {
		t.Fatalf("no moves: %v", err)
	}
	if len(posts) != 0 {
		t.Fatalf("nothing should be posted: %v", posts)
	}
}

// checkErr checks the error's kind and text, and that it has no token.
func checkErr(t *testing.T, err error, unavailable bool, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("want an error")
	}
	if errors.Is(err, ErrUnavailable) != unavailable {
		t.Errorf("unavailable should be %v: %v", unavailable, err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("want %q in: %v", want, err)
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "<html>") {
		t.Errorf("token or raw body in: %v", err)
	}
}

func TestErrorKinds(t *testing.T) {
	const page = "<html>log in</html>"
	for _, tc := range []struct {
		name        string
		code        int
		body        string
		unavailable bool
		want        string
	}{
		{"401", 401, page, false, "SMC_JIRA_TOKEN"},
		{"403", 403, page, false, "permission"},
		{"404", 404, `{"errorMessages":["Issue does not exist"]}`, false, "check the key"},
		{"429", 429, "", true, "429"},
		{"503 with a page", 503, page, true, "503"},
		{"login page", 200, page, false, "jira.url"},
		{"redirect", 302, "", false, "jira.url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			c, _ := fakeJira(t, func(w http.ResponseWriter, r *http.Request) {
				hits++
				if tc.code == 302 {
					w.Header().Set("Location", "/login")
				}
				w.WriteHeader(tc.code)
				io.WriteString(w, tc.body)
			})
			_, err := c.Issue(context.Background(), "CT-123")
			checkErr(t, err, tc.unavailable, tc.want)
			if hits != 1 {
				t.Errorf("hits = %d, want 1", hits)
			}
		})
	}
}

func TestMoveRefused(t *testing.T) {
	code, body := 400, `{"errorMessages":["Not now"],"errors":{"resolution":"is required"}}`
	c, _ := fakeJira(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(code)
			io.WriteString(w, body)
			return
		}
		io.WriteString(w, transitions)
	})
	checkErr(t, c.Move(context.Background(), "CT-123", "Done"), false, "Not now; resolution: is required")
	code, body = 400, "<html>bad</html>"
	checkErr(t, c.Move(context.Background(), "CT-123", "Done"), false, "no reason")
	code, body = 200, "<html>log in</html>"
	checkErr(t, c.Move(context.Background(), "CT-123", "Done"), false, "not confirmed")
}

func TestUnreachable(t *testing.T) {
	c, srv := fakeJira(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Issue(ctx, "CT-123")
	checkErr(t, err, false, "canceled")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("want context.Canceled: %v", err)
	}

	if c.http.Timeout != 10*time.Second {
		t.Errorf("timeout = %s", c.http.Timeout)
	}
	c.http.Timeout = 50 * time.Millisecond
	_, err = c.Issue(context.Background(), "CT-123")
	checkErr(t, err, true, "jira.url")

	srv.Close()
	_, err = c.Issue(context.Background(), "CT-123")
	checkErr(t, err, true, "jira.url")
}

func TestBadKeys(t *testing.T) {
	c, _ := fakeJira(t, func(_ http.ResponseWriter, r *http.Request) { t.Errorf("request sent: %s", r.URL) })
	for _, key := range []string{"", "ct-123", "CT", "CT-", "CT-0", "CT-12/../x", "CT-1?a=b", "CT-1\n"} {
		_, err := c.Issue(context.Background(), key)
		checkErr(t, err, false, "like CT-123")
		checkErr(t, c.Move(context.Background(), key, "Done"), false, "like CT-123")
	}
}

func TestCheckKey(t *testing.T) {
	for _, key := range []string{"CT-1", "CT-123", "A1_B-90"} {
		if err := CheckKey(key); err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
	for _, key := range []string{"", "ct-1", "123", "CT-0", "CT-1 ", "CT-1\n"} {
		checkErr(t, CheckKey(key), false, "like CT-123")
	}
}

func TestNew(t *testing.T) {
	const site, me = "https://company.atlassian.net", "me@company.com"
	for _, tc := range []struct{ name, url, email, token, want string }{
		{"no block", "", "", token, "jira: block"},
		{"no url", "", me, token, "jira.url"},
		{"no email", site, "", token, "jira.email"},
		{"no token", site, me, " ", "SMC_JIRA_TOKEN"},
		{"http", "http://company.atlassian.net", me, token, "https://"},
		{"no scheme", "company.atlassian.net", me, token, "jira.url"},
		{"path", site + "/browse", me, token, "only the site address"},
		{"query", site + "?a=b", me, token, "only the site address"},
		{"userinfo", "https://me:" + token + "@company.atlassian.net", me, token, "only the site address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(secret.JiraToken, tc.token)
			_, err := New(tc.url, tc.email)
			checkErr(t, err, false, tc.want)
		})
	}

	t.Setenv(secret.JiraToken, " "+token+"\n")
	for in, want := range map[string]string{
		site + "/":               site,
		"http://localhost:8080/": "http://localhost:8080",
		"http://127.0.0.1:8080":  "http://127.0.0.1:8080",
	} {
		c, err := New(in, me)
		if err != nil || c.base != want || c.token != token {
			t.Errorf("New(%q): %v, want base %s and a trimmed token", in, err, want)
		}
	}
}
