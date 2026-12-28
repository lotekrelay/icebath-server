// Package camofox registers the Camofox browser plugin: its tools, its place among the browsers, /camofox and its backup exclusions.
package camofox

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/camofox/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/camofox/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/camofox/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerAuxiliary(registries.Auxiliary)
	c := tools.Register(registries.Tools, registries.Sessions, registries.Browser, registries.Config)
	slash.Register(registries.Slash, c)
	registerBackup(registries.Backup)
}
