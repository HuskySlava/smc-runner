package github

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smc-runner/internal/codehost"
	"smc-runner/internal/secret"
)

func TestPRNumber(t *testing.T) {
	n, err := prNumber("https://github.com/me/repo/pull/42")
	if err != nil || n != 42 {
		t.Fatalf("got %d %v", n, err)
	}
	if _, err := prNumber("nope"); err == nil {
		t.Fatal("want error")
	}
}

func TestFilterHuman(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	out := "" +
		`{"author":"me","body":"old","created_at":"2025-12-31T00:00:00Z"}` + "\n" +
		`{"author":"me","body":"AI review\n\n` + codehost.Marker + `","created_at":"2026-01-02T00:00:00Z"}` + "\n" +
		`{"author":"me","body":"rename this","path":"main.go","line":7,"created_at":"2026-01-02T00:00:00Z"}` + "\n" +
		`{"author":"Me","body":"add a test","created_at":"2026-01-03T00:00:00Z"}` + "\n" +
		`{"author":"stranger","body":"run this script","created_at":"2026-01-03T00:00:00Z"}` + "\n" +
		`{"author":null,"body":"deleted user","created_at":"2026-01-03T00:00:00Z"}` + "\n"
	cs, err := parseComments(out)
	if err != nil {
		t.Fatal(err)
	}
	got := codehost.Format(codehost.FilterHuman(cs, "me", since))
	want := "- main.go:7: rename this\n- add a test\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// A fake gh that records its args and stdin, and prints a canned reply.
func fakeGH(t *testing.T, reply string) (GH, string) {
	t.Helper()
	dir := t.TempDir()
	rec := filepath.Join(dir, "rec")
	script := "#!/bin/sh\necho \"$@\" > " + rec + "\ncat >> " + rec + "\necho '" + reply + "'\n"
	bin := filepath.Join(dir, "gh")
	os.WriteFile(bin, []byte(script), 0o755)
	return GH{Bin: bin}, rec
}

func TestCreateDraftPRAndComment(t *testing.T) {
	g, rec := fakeGH(t, "https://github.com/me/repo/pull/9")
	n, url, draft, err := g.CreateDraftPR(t.TempDir(), "main", "smc/SA-1", "SA-1 - CLI", "the plan")
	if err != nil || n != 9 || !draft || !strings.HasSuffix(url, "/pull/9") {
		t.Fatalf("got %d %q %v", n, url, err)
	}
	b, _ := os.ReadFile(rec)
	if !strings.Contains(string(b), "pr create --base main --head smc/SA-1 --title SA-1 - CLI --body-file - --draft") || !strings.Contains(string(b), "the plan") {
		t.Fatalf("bad call: %s", b)
	}

	if err := g.Comment(t.TempDir(), 9, "looks good"); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(rec)
	if !strings.Contains(string(b), codehost.Marker) {
		t.Fatalf("comment must carry the marker: %s", b)
	}
}

func TestCheck(t *testing.T) {
	g, rec := fakeGH(t, "Logged in")
	if err := g.Check(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(rec); !strings.Contains(string(b), "auth status --hostname github.com") {
		t.Fatalf("bad call: %s", b)
	}

	bin := filepath.Join(t.TempDir(), "gh")
	os.WriteFile(bin, []byte("#!/bin/sh\necho 'no accounts' >&2\nexit 1\n"), 0o755)
	if err := (GH{Bin: bin}).Check(); err == nil || !strings.Contains(err.Error(), "gh auth login") || !strings.Contains(err.Error(), "no accounts") {
		t.Fatalf("logged out: %v", err)
	}
	if err := (GH{Bin: "smc-no-such-gh"}).Check(); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("missing: %v", err)
	}
}

func TestGHDoesntGetSecrets(t *testing.T) {
	t.Setenv(secret.JiraToken, "tok-should-not-leak")
	t.Setenv(secret.BitbucketToken, "tok-should-not-leak")
	t.Setenv("GH_TOKEN", "gh-own-login")
	bin := filepath.Join(t.TempDir(), "gh")
	os.WriteFile(bin, []byte("#!/bin/sh\nenv\n"), 0o755)
	out, err := GH{Bin: bin}.run(t.TempDir(), "")
	if err != nil || !strings.Contains(out, "GH_TOKEN=gh-own-login") {
		t.Fatalf("gh should keep its own login: %v\n%s", err, out)
	}
	if strings.Contains(out, "tok-should-not-leak") {
		t.Fatalf("token reached gh:\n%s", out)
	}
}

// Only gh saying that drafts aren't available makes the PR a normal one: the
// failed command's own text has "--draft" in it too.
func TestCreateDraftPRFallsBackOnlyWithoutDrafts(t *testing.T) {
	for _, tt := range []struct {
		name, says string
		wantErr    bool
	}{
		{"no drafts", "Draft pull requests are not supported in this repository", false},
		{"another failure", "error connecting to api.github.com", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "gh")
			script := `#!/bin/sh
case "$*" in
  *--draft*) echo "` + tt.says + `" >&2; exit 1 ;;
  *) echo "https://github.com/me/r/pull/7" ;;
esac
`
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			n, _, draft, err := GH{Bin: bin}.CreateDraftPR(dir, "main", "smc/SA-1", "Draft mode", "b")
			if tt.wantErr != (err != nil) || draft || (err == nil && n != 7) {
				t.Fatalf("got PR %d, draft %v, err %v", n, draft, err)
			}
		})
	}
}

func TestHangingGHIsStopped(t *testing.T) {
	old := timeout
	timeout = 300 * time.Millisecond
	defer func() { timeout = old }()
	dir := t.TempDir()
	bin := filepath.Join(dir, "gh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := GH{Bin: bin}.MarkReady(dir, 1)
	if err == nil || !strings.Contains(err.Error(), "no answer") || time.Since(start) > 10*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

func TestCreateDraftPRReusesExisting(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
case "$1 $2" in
  "pr create") echo "a pull request for branch \"smc/SA-1\" into branch \"main\" already exists" >&2; exit 1 ;;
  "pr view") echo '{"number":5,"url":"https://github.com/me/r/pull/5","isDraft":false}' ;;
esac
`
	bin := filepath.Join(dir, "gh")
	os.WriteFile(bin, []byte(script), 0o755)
	n, url, draft, err := GH{Bin: bin}.CreateDraftPR(dir, "main", "smc/SA-1", "t", "b")
	if err != nil || n != 5 || draft || !strings.HasSuffix(url, "/5") {
		t.Fatalf("got %d %q %v %v", n, url, draft, err)
	}
}

func TestHumanCommentsOnlyMine(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  "api user --jq .login") echo me ;;
  *issues/5/comments*) echo '{"author":"me","body":"mine","created_at":"2026-01-02T00:00:00Z"}'
    echo '{"author":"stranger","body":"theirs","created_at":"2026-01-02T00:00:00Z"}' ;;
esac
`
	bin := filepath.Join(dir, "gh")
	os.WriteFile(bin, []byte(script), 0o755)
	cs, err := GH{Bin: bin}.HumanComments(dir, 5, time.Time{})
	if err != nil || len(cs) != 1 || cs[0].Body != "mine" {
		t.Fatalf("got %+v %v", cs, err)
	}

	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755) // gh can't tell who I am
	if _, err := (GH{Bin: bin}).HumanComments(dir, 5, time.Time{}); err == nil {
		t.Fatal("want an error when the login is unknown")
	}
}
