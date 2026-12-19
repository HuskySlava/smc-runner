// Package notify shows desktop notifications on macOS and Linux.
package notify

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode"
)

const timeout = 5 * time.Second

// Notifier shows one notification.
type Notifier interface {
	Send(title, body string) error
}

// Desktop notifies through the system's own command: osascript on macOS,
// notify-send on Linux. Titles must not start with "-" (osascript would read
// them as an option).
type Desktop struct{}

func (Desktop) Send(title, body string) error {
	name, args, err := command(runtime.GOOS, title, body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("no answer in %s", timeout)
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return fmt.Errorf("%s: %w: %s", name, err, msg)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// script takes the texts as arguments, so they are never parsed as code.
const script = `on run argv
display notification (item 2 of argv) with title (item 1 of argv)
end run`

// command builds the command that shows a notification on goos.
func command(goos, title, body string) (name string, args []string, err error) {
	title, body = clean(title), clean(body)
	switch goos {
	case "darwin":
		return "osascript", []string{"-e", script, title, body}, nil
	case "linux":
		return "notify-send", []string{"--", title, body}, nil
	}
	return "", nil, fmt.Errorf("notifications are unsupported on %s", goos)
}

// clean drops what can't be passed or shown: broken UTF-8 and control
// characters (a NUL makes exec fail).
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

type message struct{ title, body string }

// Async is a Notifier that never blocks: one goroutine delivers in order.
type Async struct{ queue chan message }

// NewAsync delivers through n until ctx ends. Only the first failure is
// logged; later messages are still tried.
func NewAsync(ctx context.Context, n Notifier, logf func(format string, a ...any)) *Async {
	a := &Async{queue: make(chan message, 16)}
	go func() {
		logged := false
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-a.queue:
				if err := n.Send(m.title, m.body); err != nil && !logged {
					logged = true
					logf("notifications don't work (logged once): %v", err)
				}
			}
		}
	}()
	return a
}

// Send queues the message. It is dropped if too many already wait.
func (a *Async) Send(title, body string) error {
	select {
	case a.queue <- message{title, body}:
		return nil
	default:
		return errors.New("too many notifications waiting; dropped")
	}
}
