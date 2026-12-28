package github

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/references/github/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/references/github/references"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	references.Register(registries.References)
}
