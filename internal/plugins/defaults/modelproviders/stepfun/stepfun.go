package stepfun

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerProvider(registries.Provider)
	registerCredentials(registries.Credentials)
	registerModels(registries.Models)
}
