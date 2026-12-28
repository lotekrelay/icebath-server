package kanban

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/kanban/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
}

func registerSlash(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	reading, changing := c.verbs.Reading()
	return []slash.Command{
		{Name: "kanban", UiAction: slash.OpenView("kanban"), Usage: "[help|list|show|create|comment|complete|block|unblock|assign|boards ...]",
			Help: "Manage the shared task board", Sessionless: true, Run: c.kanban, Shows: reading, ShowsNot: changing},
	}
}

// kanban executes a /kanban command in the call's profile, returning usage errors as plain answers. A person in an icebath client reaches
// the files and chats KanbanService reaches, while any other sender stays in the session's working folder and chat.
func (c commands) kanban(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID,
		Cwd: call.Cwd, Limited: call.Commands != nil, Chat: !call.Direct(ctx)}, "", call.Argument))
}
