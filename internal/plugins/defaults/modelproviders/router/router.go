package router

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/router/models"
)

func Register(registries *plugins.Registries) {
	registerProvider(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
}
