package codehost

import (
	"os"
	"strings"
	"testing"

	"smc-runner/internal/git"
)

func TestDetect(t *testing.T) {
	for host, want := range map[string]string{"github.com": GitHub, "bitbucket.org": Bitbucket} {
		for _, prefix := range []string{
			"https://" + host + "/", "https://me@" + host + "/", "https://me:token@" + host + "/",
			host + ":", "git@" + host + ":",
			"ssh://" + host + "/", "ssh://git@" + host + "/", "ssh://git@" + host + ":22/",
			"https://" + strings.ToUpper(host) + "/", "git@" + strings.ToUpper(host) + ":",
		} {
			for _, suffix := range []string{"", ".git"} {
				addr := prefix + "me/repo" + suffix
				if got, err := Detect(addr); err != nil || got != want {
					t.Errorf("%s: got %q %v, want %s", addr, got, err, want)
				}
			}
		}
	}
	for addr, want := range map[string]string{
		"https://www.github.com/me/repo":               GitHub,
		"ssh://git@ssh.github.com:443/me/repo.git":     GitHub,
		"git@ssh.bitbucket.org:me/repo.git":            Bitbucket,
		"ssh://git@altssh.bitbucket.org:443/me/repo":   Bitbucket,
		"ssh://git@altssh.bitbucket.org:443/me/r.git/": Bitbucket,
	} {
		if got, err := Detect(addr); err != nil || got != want {
			t.Errorf("%s: got %q %v, want %s", addr, got, err, want)
		}
	}
}

func TestDetectUnknown(t *testing.T) {
	for addr, want := range map[string]string{
		"git@work-github:me/repo.git":            `"work-github"`,
		"https://github.com.evil.com/me/repo":    `"github.com.evil.com"`,
		"https://gitlab.com/me/repo.git":         `"gitlab.com"`,
		"https://me:s3cret@gitlab.com/me/repo":   `"gitlab.com"`,
		"https://me:s3cret%zz@github.com/me/r":   "can't tell",
		"/srv/github.com:me/repo.git":            "can't tell",
		"../origin.git":                          "can't tell",
		"file:///srv/git/github.com/me/repo.git": "can't tell",
	} {
		got, err := Detect(addr)
		if err == nil {
			t.Errorf("%s: want error, got %q", addr, got)
			continue
		}
		if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "set host: github") {
			t.Errorf("%s: error should say %s and the fix: %v", addr, want, err)
		}
		if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}

func TestName(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull) // no insteadOf rewrites
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if _, err := git.Run(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	if _, err := Name(dir, ""); err == nil {
		t.Error("want error without an origin")
	}
	run("remote", "add", "origin", "git@bitbucket.org:me/repo.git")
	if got, err := Name(dir, ""); err != nil || got != Bitbucket {
		t.Errorf("detected: got %q %v", got, err)
	}
	run("remote", "set-url", "origin", "git@work-github:me/repo.git")
	if got, err := Name(dir, GitHub); err != nil || got != GitHub {
		t.Errorf("alias with override: got %q %v", got, err)
	}
	if _, err := Name(dir, ""); err == nil || !strings.Contains(err.Error(), "work-github") {
		t.Errorf("alias without override: %v", err)
	}
}

func TestRepoPath(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull) // no insteadOf rewrites
	dir := t.TempDir()
	if _, err := git.Run(dir, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if _, err := RepoPath(dir); err == nil {
		t.Error("want error without an origin")
	}
	if _, err := git.Run(dir, "remote", "add", "origin", "x"); err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]string{
		"git@bitbucket.org:me/repo.git":                  "me/repo",
		"git@bitbucket.org:/me/repo":                     "me/repo",
		"git@work-bb:me/repo.git":                        "me/repo",
		"work-bb:me/repo.git/":                           "me/repo",
		"ssh://git@altssh.bitbucket.org:443/me/repo.git": "me/repo",
		"https://me:s3cret@bitbucket.org/me/repo.git":    "me/repo",
		"https://bitbucket.org/me/my.repo/":              "me/my.repo",
		"https://me:s3cret@bitbucket.org/":               "",
		"https://me:s3cret%zz@bitbucket.org/me/repo":     "",
		"/srv/s3cret/repo.git":                           "",
		"file:///srv/s3cret/repo.git":                    "",
	} {
		if _, err := git.Run(dir, "remote", "set-url", "origin", addr); err != nil {
			t.Fatal(err)
		}
		got, err := RepoPath(dir)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%s: got %q %v, want %q", addr, got, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error leaks the address: %v", err)
		}
	}
}

func TestGetUnsupported(t *testing.T) {
	if _, err := (Hosts{}).Get(Bitbucket); err == nil || err.Error() != "bitbucket is not supported yet" {
		t.Fatalf("got %v", err)
	}
}
