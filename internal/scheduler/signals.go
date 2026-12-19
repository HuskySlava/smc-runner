package scheduler

import (
	"maps"
	"slices"
	"sync"
	"time"
)

// signalEvery is how long a burst of changes is collected into one signal.
const signalEvery = 200 * time.Millisecond

// Signals tells open web pages that something changed. Sending never waits
// for a reader. The zero value is ready to use.
type Signals struct {
	mu      sync.Mutex // guards the subscribers too; never call out while holding it
	subs    map[*Subscriber]bool
	pending map[string]bool // projects in the current burst; nil = no timer is running
}

// Subscriber gets signals on C. One it hasn't read yet is merged with the next.
type Subscriber struct {
	C <-chan struct{}

	c        chan struct{} // C, with room for one signal
	signals  *Signals
	projects map[string]bool // changed since the last Take
}

// Send says that something changed in the project; "" means something shared,
// such as usage.
func (s *Signals) Send(project string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.subs) == 0 {
		return
	}
	if s.pending == nil {
		s.pending = map[string]bool{}
		time.AfterFunc(signalEvery, s.flush)
	}
	s.pending[project] = true
}

// flush passes the burst on to every subscriber.
func (s *Signals) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		maps.Copy(sub.projects, s.pending)
		select {
		case sub.c <- struct{}{}:
		default: // it has an unread signal already
		}
	}
	s.pending = nil
}

// Subscribe starts getting signals, until stop is called.
func (s *Signals) Subscribe() (sub *Subscriber, stop func()) {
	c := make(chan struct{}, 1)
	sub = &Subscriber{C: c, c: c, signals: s, projects: map[string]bool{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subs == nil {
		s.subs = map[*Subscriber]bool{}
	}
	s.subs[sub] = true
	return sub, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.subs, sub)
	}
}

// Take returns the projects that changed since the last Take, sorted. It is
// empty, never nil, if only something shared changed.
func (sub *Subscriber) Take() []string {
	sub.signals.mu.Lock()
	defer sub.signals.mu.Unlock()
	select {
	case <-sub.c: // a signal that came just now is part of this Take
	default:
	}
	delete(sub.projects, "")
	names := slices.AppendSeq([]string{}, maps.Keys(sub.projects))
	slices.Sort(names)
	clear(sub.projects)
	return names
}
