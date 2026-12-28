package bitwarden

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/vault"
	secretsserver "github.com/lotekrelay/icebath-server/v2/internal/secrets/server"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	store := secrets.Register(registries.Secrets, registries.Packages)
	vault.Register(registries.Vault)
	slash.Register(registries.Slash, secretsserver.New(registries.Config, store.Host()))
	registerSecurity(registries.Security, store)
	registerBackup(registries.Backup)
}
