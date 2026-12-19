package notify

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestCommandPassesTextAsArguments(t *testing.T) {
	title := `smc: "x" 'y' $(id) ` + "`id`" + ` \ & <b>`
	for _, body := range []string{
		`"; do shell script "id`, "$(id) `id` $HOME", `back\slash \"`, "-e --help", "two\nlines", "emoji 🎉 → ü",
	} {
		name, args, err := command("darwin", title, body)
		if err != nil || name != "osascript" || !slices.Equal(args, []string{"-e", script, title, body}) {
			t.Errorf("darwin: %s %q %v", name, args, err)
		}
		name, args, err = command("linux", title, body)
		if err != nil || name != "notify-send" || !slices.Equal(args, []string{"--", title, body}) {
			t.Errorf("linux: %s %q %v", name, args, err)
		}
	}
}

func TestCommandCleansText(t *testing.T) {
	_, args, err := command("linux", "smc\x00a", "b\x1b\r\n\xffc")
	if err != nil || !slices.Equal(args, []string{"--", "smc a", "b  \n\uFFFDc"}) {
		t.Fatalf("got %q %v", args, err)
	}
}

func TestCommandUnsupportedOS(t *testing.T) {
	if _, _, err := command("windows", "smc", "x"); err == nil {
		t.Fatal("want an error")
	}
}

type notifierFunc func(title, body string) error

func (f notifierFunc) Send(title, body string) error { return f(title, body) }

func TestAsyncNeverBlocks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hang := make(chan struct{})
	defer close(hang)
	a := NewAsync(ctx, notifierFunc(func(string, string) error { <-hang; return nil }), t.Logf)
	sent := make(chan struct{})
	go func() {
		for range 100 {
			a.Send("smc", "x")
		}
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("Send blocked")
	}
}

func TestAsyncLogsOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tried := make(chan string)
	logs := make(chan string, 10)
	a := NewAsync(ctx, notifierFunc(func(_, body string) error {
		tried <- body
		return errors.New("no desktop")
	}), func(format string, _ ...any) { logs <- format })
	for _, b := range []string{"1", "2", "3", "4"} {
		a.Send("smc", b)
	}
	// Once the 4th is tried, the first three failures are handled.
	for _, want := range []string{"1", "2", "3", "4"} {
		select {
		case got := <-tried:
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("it should keep trying after a failure")
		}
	}
	if len(logs) != 1 {
		t.Fatalf("logged %d times, want 1", len(logs))
	}
}
