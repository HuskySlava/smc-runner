package pipeline

import (
	"context"
	"sort"
	"sync"
	"time"

	"smc-runner/internal/claude"
)

// Usage is the subscription usage seen across every project (they all share
// one Max plan). Safe for concurrent use.
type Usage struct {
	PauseAt float64 // pause new steps at this utilization (0..1); 0 = never

	mu     sync.Mutex
	rate   *claude.RateLimitInfo
	seenAt time.Time
	hits   []LimitHit
}

// LimitHit records a usage limit or pause.
type LimitHit struct {
	At, Until time.Time
	Why       string
}

// Window is one usage window for display.
type Window struct {
	Name        string
	Utilization float64
	ResetsAt    time.Time
}

func (u *Usage) update(rl *claude.RateLimitInfo, now time.Time) {
	if u == nil || rl == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rate, u.seenAt = rl, now
}

func (u *Usage) recordHit(h LimitHit) {
	if u == nil {
		return
	}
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
	if u.rate != nil {
		for name, w := range u.rate.Windows {
			windows = append(windows, Window{Name: name, Utilization: w.Utilization, ResetsAt: time.Unix(w.ResetsAt, 0)})
		}
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].Name < windows[j].Name })
	return windows, append([]LimitHit(nil), u.hits...), u.seenAt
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
