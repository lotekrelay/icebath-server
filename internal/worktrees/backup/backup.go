package backup

import (
	"github.com/lotekrelay/icebath-server/v2/internal/backup"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile worktree state, pruned untracked archives and what the worktrees of features are for.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "worktrees.json", Kind: backup.State, Title: "Worktrees"},
		{Path: "archive/worktree-prune", Title: "Pruned worktree files"},
		{Path: "worktree_purposes.json", Shared: true, Kind: backup.State, Title: "Worktree purposes"},
	}
}
