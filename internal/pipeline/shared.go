package pipeline

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"smc-runner/internal/claude"
)

// Usage is the subscription usage seen across every project (they all share
// one Max plan). Safe for concurrent use.
type Usage struct {
	PauseAt float64 // pause new steps at this utilization (0..1); 0 = never

	// Optional hooks, set before use. They are called with the lock held, to
	// keep their order: they must not block or call back into Usage.
	OnReading func([]Window)        // new usage numbers
	OnPause   func(until time.Time) // work pauses; again only if until moves much later
	OnResume  func()                // the last waiting task went on

	// OnChange, if set, is called after what Snapshot returns changed. Set it
	// before use. The lock is not held.
	OnChange func()

	mu     sync.Mutex
	rate   *claude.RateLimitInfo
	seenAt time.Time
	hits   []LimitHit

	waiters   int       // tasks in the current pause
	announced time.Time // the until given to OnPause
	resumed   bool      // a waiter left because its wait was over
}

// pauseMoved is how much later a pause must end to be announced again.
const pauseMoved = 20 * time.Minute

// LimitHit records a usage limit or pause.
type LimitHit struct {
	At, Until time.Time
	Why       string
}

// Window is one usage window for display.
type Window struct {
	Name        string // Claude Code's key; see WindowName
	Utilization float64
	ResetsAt    time.Time
}

// WindowName is how a usage window is called on the pages and in the progress
// lines. key is Claude Code's name for it.
func WindowName(key string) string {
	switch key {
	case "five_hour":
		return "5-hour limit"
	case "seven_day":
		return "Weekly"
	}
	return strings.ReplaceAll(key, "_", " ")
}

// changed calls OnChange. Defer it before taking the lock, so that it runs
// after unlocking.
func (u *Usage) changed() {
	if u.OnChange != nil {
		u.OnChange()
	}
}

func (u *Usage) update(rl *claude.RateLimitInfo, now time.Time) {
	if u == nil || rl == nil {
		return
	}
	defer u.changed()
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rate, u.seenAt = rl, now
	if u.OnReading != nil {
		u.OnReading(u.windows())
	}
}

// enter adds a task to the current pause, or starts one.
func (u *Usage) enter(until time.Time) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.waiters++
	if u.waiters == 1 || until.After(u.announced.Add(pauseMoved)) {
		u.announced = until
		if u.OnPause != nil {
			u.OnPause(until)
		}
	}
}

// leave takes a task out of the pause; ok is false if it was stopped while
// waiting. The pause ends with its last task.
func (u *Usage) leave(ok bool) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.waiters--
	u.resumed = u.resumed || ok
	if u.waiters > 0 {
		return
	}
	if u.resumed && u.OnResume != nil {
		u.OnResume()
	}
	u.announced, u.resumed = time.Time{}, false
}

func (u *Usage) recordHit(h LimitHit) {
	if u == nil {
		return
	}
	defer u.changed()
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hits = append(u.hits, h)
	if len(u.hits) > 50 {
		u.hits = u.hits[len(u.hits)-50:]
	}
}

// Snapshot returns the last seen windows and limit hits.
func (u *Usage) Snapshot() (windows []Window, hits []LimitHit, seenAt time.Time) {
	if u == nil {
		return nil, nil, time.Time{}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.windows(), append([]LimitHit(nil), u.hits...), u.seenAt
}

// windows lists the last seen windows by name. Call with the lock held.
func (u *Usage) windows() []Window {
	if u.rate == nil {
		return nil
	}
	var out []Window
	for name, w := range u.rate.Windows {
		out = append(out, Window{Name: name, Utilization: w.Utilization, ResetsAt: time.Unix(w.ResetsAt, 0)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// pauseUntil returns when the busiest window over the pause level resets,
// or zero if there is room.
func (u *Usage) pauseUntil(now time.Time) (time.Time, string) {
	if u == nil || u.PauseAt <= 0 {
		return time.Time{}, ""
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.rate == nil {
		return time.Time{}, ""
	}
	var until time.Time
	var why string
	for name, w := range u.rate.Windows {
		reset := time.Unix(w.ResetsAt, 0)
		if w.Utilization >= u.PauseAt && reset.After(now) && reset.After(until) {
			until, why = reset, name
		}
	}
	return until, why
}

// clear forgets the usage after a pause: unknown until the next step reports.
func (u *Usage) clear() {
	if u == nil {
		return
	}
	defer u.changed()
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rate = nil
}

// Limiter caps how many AI steps run at once.
type Limiter chan struct{}

func NewLimiter(n int) Limiter {
	if n <= 0 {
		return nil
	}
	return make(Limiter, n)
}

func (l Limiter) acquire(ctx context.Context) error {
	if l == nil {
		return nil
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l Limiter) release() {
	if l != nil {
		<-l
	}
}

// InUse is how many slots are taken.
func (l Limiter) InUse() int { return len(l) }

// Cap is the limit (0 = none).
func (l Limiter) Cap() int { return cap(l) }
