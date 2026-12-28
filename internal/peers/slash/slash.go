package slash

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	peersserver "github.com/lotekrelay/icebath-server/v2/internal/peers/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
)

type commands struct {
	verbs *peersserver.Verbs
}

func Register(registry *slash.Slash, verbs *peersserver.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "peers", UiAction: slash.OpenView("peers"), Usage: "[help|list|add|set|remove|check|run|runs|status|stop|forget ...]",
			Help: "Manage remote icebath peers and runs", Sessionless: true, Run: c.peers, Shows: []string{"list", "check", "runs", "status"}},
	}
}

// peers runs a /peers verb for the call's profile. A key is taken only from a client that runs the command outside a session, where no
// transcript holds its words.
func (c commands) peers(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, peersserver.From{Config: call.Config, Limited: call.Commands != nil,
		Chat: call.SessionID != "" || !call.Direct(ctx)}, call.Argument)
	return said, err
}
