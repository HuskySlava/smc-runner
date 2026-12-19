package scheduler

import (
	"time"

	"smc-runner/internal/pipeline"
	"smc-runner/internal/state"
)

const heartbeat = 30 * time.Second // how often a running smc says so

// Timeline is what every task was doing and when.
type Timeline struct {
	Tasks map[string][]pipeline.Phase // task id → its phases, oldest first; none before it starts
	Off   []pipeline.Gap              // smc was not running
}

// Timeline builds the project's timeline. It reads every event of every
// task, so call it only where it is shown, and once per page render.
func (p *Project) Timeline() (Timeline, error) {
	p.mu.Lock()
	tasks, process := p.tasks, p.process
	p.mu.Unlock()

	procs, err := p.Store.Processes()
	if err != nil {
		return Timeline{}, err
	}
	events := map[string][]state.Event{}
	waits := map[string][]state.Wait{}
	for _, t := range tasks {
		for _, id := range append([]string{t.ID}, t.DependsOn...) {
			if _, ok := events[id]; ok {
				continue
			}
			if events[id], err = p.Store.AllEvents(id); err != nil {
				return Timeline{}, err
			}
		}
		if waits[t.ID], err = p.Store.Waits(t.ID); err != nil {
			return Timeline{}, err
		}
	}

	now := time.Now()
	for i := range procs {
		if procs[i].ID == process {
			procs[i].Seen = now // that's us; the saved time can be a heartbeat old
		}
	}
	tl := Timeline{Tasks: map[string][]pipeline.Phase{}, Off: pipeline.OffGaps(procs, now)}
	for _, t := range tasks {
		var blockers []pipeline.Blocker
		for _, id := range t.DependsOn {
			blockers = append(blockers, pipeline.Blocker{ID: id, MergedAt: mergedAt(events[id])})
		}
		tl.Tasks[t.ID] = pipeline.Phases(events[t.ID], waits[t.ID], blockers, tl.Off, p.Cfg.Retries.CodeFix, now)
	}
	return tl, nil
}

// mergedAt is when the task was done, or zero.
func mergedAt(ev []state.Event) time.Time {
	for _, e := range ev {
		if e.Kind == "state" && e.Detail == state.Done {
			return e.At
		}
	}
	return time.Time{}
}

// Track records that smc is running the project, until stop is called. The
// time is saved again and again, so the end is known even after a crash.
func (p *Project) Track() (stop func()) {
	id, err := p.Store.StartProcess(time.Now())
	if err != nil {
		p.log.add("error: " + err.Error())
		return func() {}
	}
	p.setProcess(id)
	quit, gone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				p.Store.SeenProcess(id, time.Now())
			}
		}
	}()
	return func() {
		close(quit)
		<-gone
		p.Store.SeenProcess(id, time.Now())
		p.setProcess(0)
	}
}

func (p *Project) setProcess(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.process = id
}
