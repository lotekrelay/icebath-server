package references

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/references/github"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/references/linear"
)

// Register registers the services for @ references and link previews. @ references attach their items, and link previews show them.
func Register(registries *plugins.Registries) {
	github.Register(registries)
	linear.Register(registries)
}
