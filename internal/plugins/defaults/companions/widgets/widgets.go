package widgets

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/doctor"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/extensions"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/monitoring"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/hatchery"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/mood"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/store"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/server"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/service"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/status"
)

func Register(registries *plugins.Registries) {
	services, mo := registries.Generation.Host(), registries.Monitoring.Host()
	fetcher, moods := service.New(), mood.New()
	pets := store.New(registries.Config)
	hatches := hatchery.New(pets, services, mo, registries.Changes, registries.Sessions)
	config.Register(registries.Config, services, pets.Options)
	extensions.Register(registries.Extensions, fetcher, pets, moods)
	hooks.Register(registries.Hooks, moods)
	server.Register(registries.Server, registries.Config, pets, hatches, mo, registries.Changes)
	slash.Register(registries.Slash, pets, hatches, registries.Changes)
	doctor.Register(registries.Doctor, fetcher, pets, hatches)
	status.Register(registries.Status, fetcher, pets, hatches)
	registerSecurity(registries.Security)
	registerBackup(registries.Backup)
	registerProfile(registries.Profile, hatches, moods)
	monitoring.Register(registries.Monitoring, pets)
}
