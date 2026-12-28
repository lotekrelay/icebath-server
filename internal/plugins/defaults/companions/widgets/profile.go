package widgets

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/hatchery"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/mood"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

type profileHost struct {
	hatches *hatchery.Hatchery
	moods   *mood.Moods
}

func registerProfile(registry *profile.Registry, hatches *hatchery.Hatchery, moods *mood.Moods) {
	registry.Register(profileHost{hatches: hatches, moods: moods})
}

// Stop stops the profile's hatches before its folder is moved, deleted or overwritten. They read as stopped and can be resumed.
func (p profileHost) Stop(name string) error {
	return p.hatches.Halt(name)
}

// Backgrounds describes a hatch in the profile that is still drawing pictures, because a suspended machine would freeze it.
func (p profileHost) Backgrounds(name string) string {
	if p.hatches.Drawing(name) > 0 {
		return "a pet hatch in the profile " + name + " is still drawing pictures"
	}
	return ""
}

// Move gives a renamed profile's hatches to its new name, and the pet keeps following the agent under that name.
func (p profileHost) Move(old, renamed string) ([]string, error) {
	p.moods.Rename(old, renamed)
	moved, err := p.hatches.Rename(old, renamed)
	if moved == 0 {
		return nil, err
	}
	return []string{"Moved " + strs.Count(moved, "pet hatch") + "."}, err
}

// Delete removes a deleted profile's hatches with their pictures, and forgets what the pet knew about its agent.
func (p profileHost) Delete(name string) error {
	p.moods.Forget(name)
	return p.hatches.Forget(name)
}
