package dpaste

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/pastes/dpaste/debug"
)

// Register registers the dpaste.com debug paste fallback service.
func Register(registries *plugins.Registries) {
	debug.Register(registries.Debug)
}
