package tts

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/tts/tools"
)

func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools, registries.Speech.Host(), registries.Terminal.Host())
}
