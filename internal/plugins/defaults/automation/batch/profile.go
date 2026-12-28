package batch

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
)

type profileHost struct {
	batches *server.Batches
}

// registerProfile registers Batches as a profile holder so active batches block idle sleep and profile changes.
func registerProfile(registry *profile.Registry, batches *server.Batches) {
	registry.Register(profileHost{batches: batches})
}

// Batch state lives in the profile folder that the delete removes.
func (profileHost) Delete(string) error {
	return nil
}

func (p profileHost) Holds(profileName string) string {
	return p.batches.Holds(profileName)
}
