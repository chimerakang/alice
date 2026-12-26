package app

import (
	"context"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// fleetDiffShareFor is how long a page's read of a task's differences also
// answers the other requests the same page makes.
const fleetDiffShareFor = 5 * time.Second

// fleetDiffRead is one read of a task's differences, in flight or finished.
type fleetDiffRead struct {
	done chan struct{} // closed when diff and err are set
	diff fleet.TaskDiff
	err  error
	at   time.Time // when it finished; zero while in flight
}

// SharedDiff is a task's differences for a page that only shows them. One
// view of a task asks for them several times at once: the patch, the
// delivery summary, the buttons of the list behind it. Each read is several
// git commands, seconds each on a busy host, so those requests share one
// read, and one finished within fleetDiffShareFor answers the next. A
// command that acts on a task does not come here: it reads afresh.
func (f *FleetService) SharedDiff(ctx context.Context, taskID string) (fleet.TaskDiff, error) {
	return f.shareDiff(ctx, taskID, f.Commander.TaskDiff)
}

func (f *FleetService) shareDiff(ctx context.Context, taskID string, read func(context.Context, string) (fleet.TaskDiff, error)) (fleet.TaskDiff, error) {
	f.diffMu.Lock()
	now := time.Now()
	for id, r := range f.diffReads {
		if !r.at.IsZero() && now.Sub(r.at) >= fleetDiffShareFor {
			delete(f.diffReads, id)
		}
	}
	r := f.diffReads[taskID]
	// A failed read is not kept: the next request asks again.
	if r != nil && !r.at.IsZero() && r.err != nil {
		r = nil
	}
	if r == nil {
		r = &fleetDiffRead{done: make(chan struct{})}
		if f.diffReads == nil {
			f.diffReads = map[string]*fleetDiffRead{}
		}
		f.diffReads[taskID] = r
		f.noChangesReads.Add(1)
		// Not under the caller's context: the others waiting on this read
		// must not lose it when the first request goes away.
		go func() {
			defer f.noChangesReads.Done()
			bg, cancel := context.WithTimeout(context.Background(), fleetWebTimeout)
			defer cancel()
			diff, err := read(bg, taskID)
			f.diffMu.Lock()
			r.diff, r.err, r.at = diff, err, time.Now()
			f.diffMu.Unlock()
			close(r.done)
		}()
	}
	f.diffMu.Unlock()

	select {
	case <-r.done:
		return r.diff, r.err
	case <-ctx.Done():
		return fleet.TaskDiff{}, ctx.Err()
	}
}

// diffIsEmpty reports whether a task's differences show no change at all.
func diffIsEmpty(d fleet.TaskDiff) bool {
	_, _, _, ok := parseDiffStat(d.Stat)
	return !ok && len(d.Untracked) == 0 && strings.TrimSpace(d.Patch) == ""
}
