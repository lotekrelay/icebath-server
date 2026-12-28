package gemini

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/speech/gemini/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/speech/gemini/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	service.Register(registries.Speech)
}
