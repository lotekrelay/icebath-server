package hatchery

import (
	"errors"
	"fmt"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
)

// running returns the runs of profile's hatches in this process.
func (h *Hatchery) running(profile string) []*run {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*run
	for _, r := range h.runs {
		if r.profile == profile {
			out = append(out, r)
		}
	}
	return out
}

// Drawing reports how many hatches in profile this process is drawing.
func (h *Hatchery) Drawing(profile string) int {
	return len(h.running(profile))
}

// Halt stops the hatches this process runs for profile and waits up to stopTime for them to exit. A hatch stopped this way reads as
// stopped and can be resumed.
func (h *Hatchery) Halt(profile string) error {
	runs := h.running(profile)
	for _, r := range runs {
		r.stop()
	}
	wait := time.NewTimer(stopTime)
	defer wait.Stop()
	for _, r := range runs {
		select {
		case <-r.done:
		case <-wait.C:
			return fmt.Errorf("A hatch in the profile %s did not stop within %s.", profile, stopTime)
		}
	}
	return nil
}

// Forget removes every hatch of profile, which was deleted, with its pictures. A hatch still running is cancelled first.
func (h *Hatchery) Forget(profile string) error {
	var failed []error
	var gone []string
	for _, it := range h.List(profile) {
		if !it.Ended() {
			if _, err := h.Discard(it.ID); err != nil {
				failed = append(failed, err)
				continue
			}
		}
		if err := h.remove(it.ID); err != nil {
			failed = append(failed, fmt.Errorf("The hatch %s could not be removed: %v.", it.Title, err))
			continue
		}
		gone = append(gone, it.ID)
	}
	if len(gone) > 0 {
		h.tell()
		h.changes.Raise(hooks.Change{Topic: Changed, Profile: profile, IDs: gone})
	}
	return errors.Join(failed...)
}

// Rename gives the hatches in the profile old to renamed, the profile's new name, and returns how many it moved.
func (h *Hatchery) Rename(old, renamed string) (int, error) {
	h.mu.Lock()
	for _, r := range h.runs {
		if r.profile == old {
			r.profile = renamed
		}
	}
	h.mu.Unlock()
	var failed []error
	var moved []string
	for _, it := range h.List(old) {
		if _, _, err := h.edit(it.ID, func(it *Hatch) { it.Profile = renamed }); err != nil {
			failed = append(failed, fmt.Errorf("The hatch %s could not be moved to the profile %s: %v.", it.Title, renamed, err))
			continue
		}
		moved = append(moved, it.ID)
	}
	if len(moved) > 0 {
		h.changes.Raise(hooks.Change{Topic: Changed, Profile: renamed, IDs: moved})
	}
	return len(moved), errors.Join(failed...)
}
