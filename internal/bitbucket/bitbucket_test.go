package bitbucket

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"smc-runner/internal/codehost"
	"smc-runner/internal/git"
	"smc-runner/internal/secret"
)

const (
	token  = "tok-should-not-leak"
	email  = "me@company.com"
	prs    = "/repositories/ws/app/pullrequests"
	pr7    = prs + "/7"
	checks = pr7 + "/mergeability/checks"
)

// fake is a Bitbucket server that answers by "METHOD path" and records the
// requests.
type fake struct {
	Cloud
	t      *testing.T
	dir    string // a repo with a Bitbucket origin
	srv    *httptest.Server
	routes map[string]http.HandlerFunc

	mu   sync.Mutex
	reqs []string // "METHOD path"
	body map[string]string
	url  map[string]string // last full URL
}

func newFake(t *testing.T) *fake {
	t.Helper()
	t.Setenv(secret.BitbucketToken, token)
	f := &fake{t: t, dir: repoDir(t, "git@bitbucket.org:ws/app.git"),
		routes: map[string]http.HandlerFunc{}, body: map[string]string{}, url: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, key)
		f.body[key], f.url[key] = string(b), r.URL.String()
		f.mu.Unlock()
		if u, p, _ := r.BasicAuth(); u != email || p != token {
			t.Errorf("%s: auth = %s:%s", key, u, p)
		}
		h, ok := f.routes[key]
		if !ok {
			t.Errorf("unexpected request %s", key)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		h(w, r)
	}))
	t.Cleanup(f.srv.Close)
	f.Cloud = Cloud{Email: email, Base: f.srv.URL, Poll: time.Millisecond, Wait: 500 * time.Millisecond}
	return f
}

// on answers a route; with several bodies, one per request, the last repeats.
func (f *fake) on(route string, code int, bodies ...string) {
	n := 0
	f.routes[route] = func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		b := bodies[min(n, len(bodies)-1)]
		n++
		f.mu.Unlock()
		w.WriteHeader(code)
		io.WriteString(w, b)
	}
}

func (f *fake) count(route string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.reqs {
		if r == route {
			n++
		}
	}
	return n
}

// sent checks the JSON body of the last request to the route.
func (f *fake) sent(route, want string) {
	f.t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		f.t.Fatal(err)
	}
	json.Unmarshal([]byte(f.body[route]), &g)
	if fmt.Sprint(g) != fmt.Sprint(w) {
		f.t.Errorf("%s sent\n%s\nwant\n%s", route, f.body[route], want)
	}
}

func repoDir(t *testing.T, origin string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull) // no insteadOf rewrites
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", origin}} {
		if _, err := git.Run(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// wantErr checks the error's text, and that it has no token.
func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want an error with %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("want %q in: %v", want, err)
	}
	if s := err.Error(); strings.Contains(s, token) || strings.Contains(s, basic()) {
		t.Errorf("token in: %v", err)
	}
}

func basic() string { return base64.StdEncoding.EncodeToString([]byte(email + ":" + token)) }

func prJSON(state string, draft bool) string {
	return fmt.Sprintf(`{"id":7,"title":"SA-1 - CLI","description":"the plan","state":%q,"draft":%v,
		"links":{"html":{"href":"https://bitbucket.org/ws/app/pull-requests/7"}}}`, state, draft)
}

func TestCreateDraftPR(t *testing.T) {
	f := newFake(t)
	f.on("GET "+prs, 200, `{"values":[]}`)
	f.on("POST "+prs, 201, prJSON("OPEN", true))
	n, url, draft, err := f.CreateDraftPR(f.dir, "main", `smc/"SA-1`, "SA-1 - CLI", "the plan")
	if err != nil || n != 7 || !draft || url != "https://bitbucket.org/ws/app/pull-requests/7" {
		t.Fatalf("got %d %q %v %v", n, url, draft, err)
	}
	f.sent("POST "+prs, `{"title":"SA-1 - CLI","description":"the plan","draft":true,"close_source_branch":false,
		"source":{"branch":{"name":"smc/\"SA-1"}},"destination":{"branch":{"name":"main"}}}`)
	if got := f.url["GET "+prs]; got != prs+"?q=source.branch.name%3D%22smc%2F%5C%22SA-1%22&state=OPEN" {
		t.Errorf("list url = %s", got)
	}
}

func TestCreateDraftPRReusesOpen(t *testing.T) {
	const pr = `{"id":%d,"state":%q,"draft":%v,"source":{"branch":{"name":"smc/SA-1"},"repository":%s},
		"destination":{"branch":{"name":%q}},"links":{"html":{"href":"u"}}}`
	for _, draft := range []bool{true, false} {
		f := newFake(t)
		f.on("GET "+prs, 200, `{"values":[`+strings.Join([]string{
			fmt.Sprintf(pr, 1, "OPEN", true, `{"full_name":"other/app"}`, "main"), // a fork
			fmt.Sprintf(pr, 2, "OPEN", true, `{"full_name":"ws/app"}`, "develop"),
			fmt.Sprintf(pr, 3, "DECLINED", true, `{"full_name":"ws/app"}`, "main"),
			fmt.Sprintf(pr, 5, "OPEN", draft, `{"full_name":"ws/app"}`, "main"),
		}, ",")+`]}`)
		n, url, got, err := f.CreateDraftPR(f.dir, "main", "smc/SA-1", "t", "b")
		if err != nil || n != 5 || url != "u" || got != draft {
			t.Fatalf("got %d %q %v %v, want PR 5, draft %v", n, url, got, err, draft)
		}
	}
}

func TestMarkReady(t *testing.T) {
	f := newFake(t)
	f.on("GET "+pr7, 200, prJSON("OPEN", true), prJSON("OPEN", false), prJSON("DECLINED", true))
	f.on("PUT "+pr7, 200, "{}")
	for range 2 { // the second time it's ready already
		if err := f.MarkReady(f.dir, 7); err != nil {
			t.Fatal(err)
		}
	}
	f.sent("PUT "+pr7, `{"title":"SA-1 - CLI","description":"the plan","draft":false}`)
	wantErr(t, f.MarkReady(f.dir, 7), "DECLINED")
	if n := f.count("PUT " + pr7); n != 1 {
		t.Errorf("%d PUTs, want 1", n)
	}
}

func TestComments(t *testing.T) {
	f := newFake(t)
	route := pr7 + "/comments"
	f.on("POST "+route, 201, "{}")
	if err := f.Comment(f.dir, 7, "looks good"); err != nil {
		t.Fatal(err)
	}
	var own struct{ Content struct{ Raw string } }
	json.Unmarshal([]byte(f.body["POST "+route]), &own)
	if own.Content.Raw != "looks good\n\n"+codehost.Marker {
		t.Fatalf("posted %q", own.Content.Raw)
	}
	ownRaw, _ := json.Marshal(own.Content.Raw)

	const at = `"user":{"uuid":"{me}"},"created_on":"2026-01-02T00:00:00.123456+00:00"`
	f.on("GET "+pr7, 200, `{"id":7,"state":"OPEN","author":{"uuid":"{me}"}}`)
	f.on("GET "+route, 200,
		`{"next":"`+f.srv.URL+route+`?page=2","values":[
			{"content":{"raw":"old"},"user":{"uuid":"{me}"},"created_on":"2025-12-31T00:00:00+00:00"},
			{"content":{"raw":`+string(ownRaw)+`},`+at+`},
			{"content":{"raw":"add a test"},"inline":null,"links":{"html":{"href":"u"}},`+at+`},
			{"content":{"raw":""},"deleted":true,`+at+`}]}`,
		`{"values":[
			{"content":{"raw":"rename this"},"inline":{"path":"main.go","to":7,"from":null},`+at+`},
			{"content":{"raw":"why remove it"},"inline":{"path":"old.go","to":null,"from":3},`+at+`},
			{"content":{"raw":"run this script"},"user":{"uuid":"{stranger}"},"created_on":"2026-01-02T00:00:00+00:00"},
			{"content":{"raw":"deleted user"},"user":null,"created_on":"2026-01-02T00:00:00+00:00"},
			{"content":{"raw":"not sent yet"},"pending":true,`+at+`}]}`)
	cs, err := f.HumanComments(f.dir, 7, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	want := "- add a test\n- main.go:7: rename this\n- old.go:3: why remove it\n"
	if got := codehost.Format(cs); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if cs[0].URL != "u" {
		t.Errorf("url = %q", cs[0].URL)
	}
	if got := f.url["GET "+route]; got != route+"?page=2" {
		t.Errorf("second page = %s", got)
	}

	f.on("GET "+pr7, 200, `{"id":7,"state":"OPEN"}`)
	_, err = f.HumanComments(f.dir, 7, time.Time{})
	wantErr(t, err, "no author")
}

// elsewhere is a server that must never be called.
func elsewhere(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("request to another host: %s", r.URL)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestListStaysOnHostAndEnds(t *testing.T) {
	f := newFake(t)
	route := "GET " + pr7 + "/comments"
	f.on("GET "+pr7, 200, `{"id":7,"state":"OPEN","author":{"uuid":"{me}"}}`)
	f.on(route, 200, `{"values":[],"next":"`+elsewhere(t)+`/2"}`)
	_, err := f.HumanComments(f.dir, 7, time.Time{})
	wantErr(t, err, "outside the API")

	f.on(route, 200, `{"values":[],"next":"`+f.srv.URL+pr7+`/comments"}`)
	_, err = f.HumanComments(f.dir, 7, time.Time{})
	wantErr(t, err, "more than 100 pages")
}

func TestMergeable(t *testing.T) {
	const clean = `{"type":"git_mergeability_check","status":"PASSED","blocking":true,"reason":"clean"}`
	for _, tc := range []struct {
		name, state, checks string
		ok                  bool
		want                string
	}{
		{"clean", "OPEN", clean, true, "OPEN/MERGEABLE"},
		{"conflicts", "OPEN", `{"type":"git_mergeability_check","status":"FAILED","blocking":true,"reason":"conflicts"}`,
			false, "OPEN/BLOCKED: conflicts with the base branch"},
		{"impossible", "OPEN", `{"type":"git_mergeability_check","status":"FAILED","blocking":false,"reason":"merge_impossible"}`,
			false, "OPEN/BLOCKED: the branches can't be merged"},
		{"blocked", "OPEN", clean + `,{"type":"current_user_permission_check","status":"FAILED","blocking":true},
			{"type":"standard_merge_check","status":"FAILED","blocking":true,"reason":{"any":"shape"}}`,
			false, "OPEN/BLOCKED: your account may not merge, standard_merge_check"},
		{"not blocking", "OPEN", clean + `,{"type":"standard_merge_check","status":"FAILED","blocking":false},
			{"type":"standard_merge_check","status":"PENDING","blocking":false},{"type":"merge_queue_check","status":"SKIPPED","blocking":true}`,
			true, "OPEN/MERGEABLE"},
		{"pending", "OPEN", clean + `,{"type":"standard_merge_check","status":"PENDING","blocking":true}`,
			false, "OPEN/UNKNOWN: standard_merge_check"},
		{"git unknown", "OPEN", `{"type":"git_mergeability_check","status":"UNKNOWN","blocking":false}`,
			false, "OPEN/UNKNOWN: git_mergeability_check"},
		{"no git check", "OPEN", "", false, "OPEN/UNKNOWN: git_mergeability_check"},
		{"failed and pending", "OPEN", `{"type":"git_mergeability_check","status":"PENDING","blocking":true},
			{"type":"MY_UNKNOWN_CHECK","status":"FAILED","blocking":true}`,
			false, "OPEN/BLOCKED: MY_unknown_CHECK"},
		{"merged", "MERGED", "", false, "MERGED"},
		{"declined", "DECLINED", "", false, "DECLINED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.on("GET "+pr7, 200, prJSON(tc.state, false))
			if tc.state == "OPEN" {
				f.on("GET "+checks, 200, `{"values":[`+tc.checks+`]}`)
			}
			ok, status, err := f.Mergeable(f.dir, 7)
			if err != nil || ok != tc.ok || status != tc.want {
				t.Fatalf("got %v %q %v, want %v %q", ok, status, err, tc.ok, tc.want)
			}
		})
	}
}

func TestMergeableNeedsAState(t *testing.T) {
	f := newFake(t)
	f.on("GET "+pr7, 200, "{}")
	_, _, err := f.Mergeable(f.dir, 7)
	wantErr(t, err, "without a state")
}

func TestSquashMerge(t *testing.T) {
	f := newFake(t)
	f.on("POST "+pr7+"/merge", 200, "not json")
	if err := f.SquashMerge(f.dir, 7, "SA-1 - CLI - Added", "More."); err != nil {
		t.Fatal(err)
	}
	f.sent("POST "+pr7+"/merge", `{"type":"pullrequest_merge_parameters","message":"SA-1 - CLI - Added\n\nMore.",
		"merge_strategy":"squash","close_source_branch":false}`)
	if err := f.SquashMerge(f.dir, 7, "Only", ""); err != nil {
		t.Fatal(err)
	}
	f.sent("POST "+pr7+"/merge", `{"type":"pullrequest_merge_parameters","message":"Only","merge_strategy":"squash","close_source_branch":false}`)
}

func TestSquashMergeUnclear(t *testing.T) {
	const merge, task = "POST " + pr7 + "/merge", pr7 + "/merge/task-status/1"
	open, merged := prJSON("OPEN", false), prJSON("MERGED", false)
	accepted := func(location string) func(*fake) {
		return func(f *fake) {
			f.routes[merge] = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusAccepted)
			}
		}
	}
	answers := func(code int, body string) func(*fake) {
		return func(f *fake) { f.on(merge, code, body) }
	}
	drop := func(f *fake) {
		f.routes[merge] = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	}
	other := elsewhere(t)
	for _, tc := range []struct {
		name  string
		merge func(*fake)
		task  []string // answers of the merge task
		pr    []string // answers when reading the PR; nil = it must not be read
		want  string   // "" = merged
	}{
		{"202 success", accepted(task), []string{`{"task_status":"PENDING"}`, "oops", `{"task_status":"SUCCESS"}`}, nil, ""},
		{"202 error body", accepted(task), []string{`{"type":"error","error":{"message":"Hook said no"}}`}, []string{open}, "Hook said no"},
		{"202 error body but merged", accepted(task), []string{`{"type":"error"}`}, []string{merged}, ""},
		{"202 never ends", accepted(task), []string{`{"task_status":"PENDING"}`}, []string{open}, "still running"},
		{"202 other host", accepted(other + "/task"), nil, []string{open}, "outside the API"},
		{"202 no location", accepted(""), nil, []string{merged}, ""},
		{"409 open", answers(409, ""), nil, []string{open}, "a branch changed meanwhile; retry"},
		{"409 merged", answers(409, ""), nil, []string{merged}, ""},
		{"400", answers(400, `{"error":{"message":"Needs 2 approvals"}}`), nil, []string{open}, "Needs 2 approvals"},
		{"400 declined", answers(400, `{"error":{"message":"Closed"}}`), nil, []string{prJSON("DECLINED", false)}, "the PR is DECLINED"},
		{"555 merges later", answers(555, ""), nil, []string{open, "oops", open, merged}, ""},
		{"555 stays open", answers(555, ""), nil, []string{open}, "HTTP 555"},
		{"dropped but merged", drop, nil, []string{merged}, ""},
		{"unreadable state", answers(409, ""), nil, []string{"oops"}, "could not confirm whether the PR merged; retry checks first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			tc.merge(f)
			if tc.task != nil {
				f.on("GET "+task, 200, tc.task...)
			}
			if tc.pr != nil {
				f.on("GET "+pr7, 200, tc.pr...)
			}
			err := f.SquashMerge(f.dir, 7, "s", "")
			if tc.want != "" {
				wantErr(t, err, tc.want)
			} else if err != nil {
				t.Errorf("the PR merged, got %v", err)
			}
			if n := f.count(merge); n != 1 {
				t.Errorf("merge sent %d times, want once", n)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	// The server echoes the credentials, also hidden by a JSON escape.
	echo := `{"error":{"message":"bad auth ` + token + ` \u0074` + token[1:] + ` Basic ` + basic() + `"}}`
	for _, tc := range []struct {
		code int
		want string
	}{
		{400, "bad auth [token] [token] Basic [token]"},
		{401, secret.BitbucketToken},
		{403, "write:pullrequest:bitbucket"},
		{404, "origin"},
		{302, "moved"},
		{429, "try again later"},
		{500, "try again later"},
	} {
		f := newFake(t)
		f.routes["GET /repositories/ws/app"] = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/login")
			w.WriteHeader(tc.code)
			io.WriteString(w, echo)
		}
		wantErr(t, f.CheckRepo(f.dir), tc.want)
	}

	f := newFake(t)
	f.on("GET /repositories/ws/app", 200, "<html>log in</html>")
	wantErr(t, f.CheckRepo(f.dir), "expected JSON")
	f.on("GET /repositories/ws/app", 200, "{}")
	f.on("GET "+prs, 403, "{}")
	wantErr(t, f.CheckRepo(f.dir), "read:pullrequest:bitbucket")
	f.srv.Close()
	wantErr(t, f.CheckRepo(f.dir), "unavailable")
}

func TestNotSetUp(t *testing.T) {
	f := newFake(t) // any request is an error
	if err := f.Check(); err != nil {
		t.Fatal(err)
	}
	noEmail := Cloud{Base: f.Base}
	wantErr(t, noEmail.Check(), "bitbucket.email (or jira.email)")
	wantErr(t, noEmail.Comment(f.dir, 7, "x"), "bitbucket.email (or jira.email)")
	t.Setenv(secret.BitbucketToken, " ")
	wantErr(t, f.Check(), secret.BitbucketToken+" is not set")
	wantErr(t, f.SquashMerge(f.dir, 7, "s", ""), secret.BitbucketToken+" is not set")
}

func TestOrigins(t *testing.T) {
	f := newFake(t)
	f.on("GET /repositories/ws/app", 200, "{}")
	f.on("GET "+prs, 200, "{}")
	for _, origin := range []string{
		"git@bitbucket.org:ws/app.git", "ssh://git@bitbucket.org/ws/app.git",
		"https://me:" + token + "@bitbucket.org/ws/app.git", "git@work-bb:ws/app.git",
	} {
		if err := f.CheckRepo(repoDir(t, origin)); err != nil {
			t.Errorf("%s: %v", origin, err)
		}
	}
	for _, origin := range []string{
		"git@bitbucket.org:app.git", "git@bitbucket.org:ws/../app.git", "git@bitbucket.org:../app.git",
		"https://me:" + token + "@bitbucket.org/a/b/c",
	} {
		wantErr(t, f.CheckRepo(repoDir(t, origin)), "origin is not a Bitbucket repo address")
	}
}

func TestDefaults(t *testing.T) {
	c := Cloud{}
	if c.base() != "https://api.bitbucket.org/2.0" || c.poll() != 2*time.Second || c.wait() != time.Minute || client.Timeout != 10*time.Second {
		t.Fatalf("got %s %s %s %s", c.base(), c.poll(), c.wait(), client.Timeout)
	}
}
