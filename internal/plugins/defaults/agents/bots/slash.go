package bots

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/agents/bots/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
}

func registerSlash(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "bots", UiAction: slash.OpenView("bots"), Usage: server.Usage, Help: "Manage bot profiles and inter-bot messages",
			Sessionless: true, Run: c.bots, Shows: c.verbs.Reading()},
	}
}

// bots runs a /bots verb for the call's profile. A connection with a ticket for one profile acts only for that profile, like through
// BotsService. A chat sender the chat app keeps to some commands runs only the verbs that read.
func (c commands) bots(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Limited: call.Commands != nil,
		Chat: true, Scoped: slash.LinkOf(ctx).Scoped}, call.Argument)
	return said, err
}
