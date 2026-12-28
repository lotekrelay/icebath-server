package ddgs

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/webbackends/ddgs/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/webbackends/ddgs/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	web.Register(registries.Web)
}
