package grokbot

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/importers/grokbot/migrate"
)

func Register(registries *plugins.Registries) {
	migrate.Register(registries.Migrate)
}
