package lsp

import (
	"github.com/lotekrelay/icebath-server/v2/internal/backup"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The folder language servers keep their session files and the PowerShell bundle in is excluded from backup.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "lsp", Kind: backup.Never}}
}
