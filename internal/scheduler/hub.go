package scheduler

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"smc-runner/internal/config"
)

// Hub runs every project in one process. They share the usage gate and the
// global slot limit (one Max subscription).
type Hub struct {
	GlobalPath string
	Shared     Shared
	Notices    *Notices // desktop notifications; nil = off
	Signals    Signals  // something changed, for open web pages

	watched  chan struct{} // closed when watch ends; nil without Notices
	mu       sync.Mutex
	projects []*Project
	cancel   map[*Project]context.CancelFunc
	done     map[*Project]chan struct{}
	ctx      context.Context
	errs     map[string]string // project dir → why it couldn't open
}

// Start opens and runs the given project folders. Folders that fail to
// open are reported by Errors and retried on Add.
func (h *Hub) Start(ctx context.Context, dirs []string) {
	h.mu.Lock()
	h.ctx = ctx
	h.cancel = map[*Project]context.CancelFunc{}
	h.done = map[*Project]chan struct{}{}
	h.errs = map[string]string{}
	h.mu.Unlock()
	h.Shared.Changed = h.Signals.Send
	if h.Shared.Usage != nil {
		h.Shared.Usage.OnChange = func() { h.Signals.Send("") }
	}
	for _, d := range dirs {
		if _, err := h.open(d); err != nil {
			h.mu.Lock()
			h.errs[d] = err.Error()
			h.mu.Unlock()
		}
	}
	if h.Notices != nil {
		h.watched = make(chan struct{})
		go h.watch(ctx)
	}
}

// watch looks for things to notify about until ctx ends. It runs apart from
// the schedulers so it can't slow them down.
func (h *Hub) watch(ctx context.Context) {
	defer close(h.watched)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, p := range h.Projects() {
			h.Notices.observe(p.Snapshot(), time.Now())
		}
		h.Notices.flush(time.Now())
	}
}

// Add starts a project folder and saves it to the global config.
func (h *Hub) Add(dir string) (*Project, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, p := range h.Projects() {
		if p.Dir() == abs {
			return nil, fmt.Errorf("%s is already added", abs)
		}
	}
	p, err := h.open(abs)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	delete(h.errs, abs)
	h.mu.Unlock()
	h.Signals.Send(p.Name)
	if h.GlobalPath != "" {
		if err := config.AddProject(h.GlobalPath, abs); err != nil {
			return p, fmt.Errorf("started, but could not save to %s: %w", h.GlobalPath, err)
		}
	}
	return p, nil
}

func (h *Hub) open(dir string) (*Project, error) {
	p, err := Open(dir, h.Shared)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	names := map[string]bool{}
	for _, o := range h.projects {
		names[o.Name] = true
	}
	base := p.Name
	for i := 2; names[p.Name]; i++ {
		p.Name = fmt.Sprintf("%s-%d", base, i)
	}
	if h.Notices != nil {
		h.Notices.observe(p.Snapshot(), time.Now()) // the starting point, before anything moves
	}
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	h.projects = append(h.projects, p)
	h.cancel[p], h.done[p] = cancel, done
	go func() {
		p.Run(ctx)
		close(done)
	}()
	return p, nil
}

// Projects lists running projects, sorted by name.
func (h *Hub) Projects() []*Project {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := append([]*Project(nil), h.projects...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Project finds a project by name.
func (h *Hub) Project(name string) *Project {
	for _, p := range h.Projects() {
		if p.Name == name {
			return p
		}
	}
	return nil
}

// Errors lists project folders that failed to open.
func (h *Hub) Errors() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	for k, v := range h.errs {
		out[k] = v
	}
	return out
}

// Wait waits for every project to stop (after the ctx given to Start ends)
// and closes their stores.
func (h *Hub) Wait() {
	if h.watched != nil {
		<-h.watched // it reads the stores
	}
	for _, p := range h.Projects() {
		h.mu.Lock()
		done := h.done[p]
		h.mu.Unlock()
		<-done
		p.Close()
	}
}
