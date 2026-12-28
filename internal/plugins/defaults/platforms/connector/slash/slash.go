package slash

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/access/config"
	connectorserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/connector/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	sessionsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// commands provides /connector.
type commands struct {
	verbs *connectorserver.Verbs
	// sessions finds the chat a command came from, to tell an approver in a direct chat with the bot.
	sessions *sessions.Registry
}

// Register adds /connector to registry.
func Register(registry *slash.Registry, verbs *connectorserver.Verbs, stores *sessions.Registry) {
	registry.Register(commands{verbs: verbs, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: connectorserver.Command, Usage: "[status|link [app]|code <code>|unlink <app> <user ID>]",
		Help: "Link chat accounts to this agent through the relay connector", Run: c.run, UiAction: slash.OpenView(connectorserver.Command),
		Shows: []string{"status"}, Sessionless: true}}
}

// admitting lists the /connector verbs that change which chat accounts reach the agent.
var admitting = []string{"link", "unlink"}

// run executes a /connector command line for the call's profile. The connector admits each account it links before delivery, so the
// profile's allowlist and pairing do not apply to it. /connector link and /connector unlink change who can reach the bot, just like
// /pairing. From a chat app, only an approver in a direct chat with the bot can run them, and /pairing has the same rule there
// (access.Standing). Verbs.Run checks every sender too. It refuses to give a code in a shared chat, where every member would read it, to a
// restricted sender, or to a run that a chat scheduled. A client needs CanLower, the capability that ConnectorService.RequestLink also
// requires (slash.Lowering).
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	if words, err := strs.Chat(call.Argument); err == nil && len(words) > 0 && slices.Contains(admitting, strings.ToLower(words[0].Text)) {
		if err := c.admits(ctx, call, strings.ToLower(words[0].Text)); err != nil {
			return slash.Answered("", err)
		}
	}
	return slash.Answered(c.verbs.Run(ctx, call.Config, call.Argument))
}

// admits refuses /connector verb to a chat app sender who is not an approver in a direct chat with the bot. icebath's own surfaces pass.
// A chat whose session cannot be read is no direct chat, so its sender is refused.
func (c commands) admits(ctx context.Context, call *slash.Call, verb string) error {
	var peer *sessionsv1.Peer
	if c.sessions != nil && call.SessionID != "" {
		if store, err := c.sessions.Of(call.Config); err == nil {
			if session, err := store.Get(ctx, call.SessionID); err == nil {
				peer = session.GetPeer()
			}
		}
	}
	if at := access.StandingOf(ctx, call.Config, call.Platform, peer); at.Local || at.Approver {
		return nil
	}
	return errors.New("/connector " + verb + " changes which chat accounts reach this agent, so from a chat app only approvers in a " +
		"direct chat with the bot can run it. Run /connector " + verb + " in your icebath client, or add yourself to the approvers " +
		"with /settings " + accessconfig.Admins + ".")
}
