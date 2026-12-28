package nemorelay

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/doctor"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/monitoring"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/security"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/server"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/status"
)

// Register wires up NeMo Relay packages, hooks, tool/transport middleware, runtime runner, APIs, diagnostics, and backups.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	relays := runtimes.New(registries.Config, registries.Packages, registries.Terminal)
	packages.Register(registries.Packages, relays)
	hooks.Register(registries.Hooks, relays)
	registerTools(registries.Tools, relays)
	registerTransport(registries.Transport, relays)
	runner.Register(registries.Runner, relays)
	registerProfile(registries.Profile, relays)
	server.Register(registries.Server, registries.Config, relays)
	slash.Register(registries.Slash, registries.Config, relays, registries.Runner)
	doctor.Register(registries.Doctor, relays)
	status.Register(registries.Status, relays)
	security.Register(registries.Security, relays)
	monitoring.Register(registries.Monitoring, relays)
	registerBackup(registries.Backup)
}
