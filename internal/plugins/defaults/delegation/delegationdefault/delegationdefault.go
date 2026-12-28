package delegationdefault

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerDelegation(registries.Delegation)
}
