package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// read returns the projects of the waiting signal, or "none".
func read(sub *Subscriber) string {
	synctest.Wait()
	select {
	case <-sub.C:
		return strings.Join(sub.Take(), " ")
	default:
		return "none"
	}
}

func TestSignalsGroupBursts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Signals
		s.Send("early") // nobody listens
		sub, stop := s.Subscribe()
		defer stop()
		for i := range 100 {
			s.Send([]string{"web", "app"}[i%2])
			time.Sleep(time.Millisecond)
		}
		time.Sleep(99 * time.Millisecond)
		if got := read(sub); got != "none" {
			t.Fatalf("before 200ms: %s", got)
		}
		time.Sleep(time.Millisecond)
		if got := read(sub); got != "app web" {
			t.Fatalf("the burst: %q", got)
		}
		time.Sleep(time.Second)
		if got := read(sub); got != "none" {
			t.Fatalf("a burst is one signal, got another: %q", got)
		}

		s.Send("app")
		time.Sleep(signalEvery)
		if got := read(sub); got != "app" {
			t.Fatalf("the next change: %q", got)
		}
		s.Send("")
		time.Sleep(signalEvery)
		if got := read(sub); got != "" {
			t.Fatalf("something shared: %q", got)
		}
	})
}

func TestSignalsNeverWaitForAReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Signals
		slow, stopSlow := s.Subscribe()
		defer stopSlow()
		sub, stop := s.Subscribe()
		defer stop()
		var all []string
		for i := range 9 {
			name := fmt.Sprintf("p%d", i)
			all = append(all, name)
			start := time.Now()
			for range 1000 {
				s.Send(name)
			}
			if d := time.Since(start); d != 0 {
				t.Fatalf("sending waited %s", d)
			}
			time.Sleep(signalEvery)
			if got := read(sub); got != name {
				t.Fatalf("the other subscriber got %q, want %s", got, name)
			}
		}
		if got := read(slow); got != strings.Join(all, " ") {
			t.Fatalf("a late read: %q", got)
		}
		if got := read(slow); got != "none" {
			t.Fatalf("after the late read: %q", got)
		}
	})
}

func TestSignalsStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Signals
		sub, stop := s.Subscribe()
		_, stopOther := s.Subscribe() // keeps the signals going
		defer stopOther()
		s.Send("app")
		stop()
		s.Send("app")
		time.Sleep(time.Second)
		if got := read(sub); got != "none" {
			t.Fatalf("after stop: %q", got)
		}
	})
}
