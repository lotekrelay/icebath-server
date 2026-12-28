package openainative

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerWeb(registries.Web, registries.Provider, registries.Credentials)
}
