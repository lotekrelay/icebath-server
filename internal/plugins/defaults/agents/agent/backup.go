package agent

import (
	"github.com/lotekrelay/icebath-server/v2/internal/backup"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/agents/agent/server"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps returns agent-owned profile files included in backups, excluding transient login waits
// and the answers a server keeps for the server that takes the settings folder over after it.
// Background tasks are stored in the session database and backed up by the sessions plugin.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "SOUL.md", Kind: backup.State, Title: "Personality"},
		{Path: "plans", Title: "Plans"},
		{Path: "spawn-trees", Title: "Subagent trees"},
		{Path: "moa_traces", Title: "Mixture traces"},
		{Path: "login-waits.json", Kind: backup.Never},
		{Path: server.CommandAnswers, Shared: true, Kind: backup.Never},
	}
}
