package acpagent

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/acpagent/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
}
