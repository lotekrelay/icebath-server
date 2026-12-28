package onepassword

import (
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/vault"
	secretsserver "github.com/lotekrelay/icebath-server/v2/internal/secrets/server"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	store := secrets.Register(registries.Secrets)
	vault.Register(registries.Vault)
	terminal.Register(registries.Terminal)
	slash.Register(registries.Slash, secretsserver.New(registries.Config, store.Host()))
	registerSecurity(registries.Security)
	registerBackup(registries.Backup)
}
