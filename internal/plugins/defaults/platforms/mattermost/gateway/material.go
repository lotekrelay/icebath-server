package gateway

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	mattermostconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/mattermost/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// material builds the steps that create a Mattermost bot account, and the slash commands icebath creates in its teams.
func material(ctx context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	public := strings.TrimSpace(cfg.GetString(mattermostconfig.PublicURL))
	at := ask.Callback(cfg, gateway.Hook{Public: public, Listen: cfg.GetString(mattermostconfig.ActionsListen), Path: pathOf(cfg)})
	out := gateway.Material{Steps: []string{
		"As a system admin, open the Mattermost System Console. Under Integrations, Bot Accounts, turn on Enable Bot Account Creation, and " +
			"under Integrations, Integration Management, turn on Enable Custom Slash Commands.",
		"In Mattermost, open Integrations, Bot Accounts from the product menu, choose Add Bot Account, and give it a username and a role. " +
			"Copy its token into Token in /settings mattermost. Mattermost shows the token only once.",
		"To let the bot create slash commands, give it the role System Admin, or turn on Manage Slash Commands for its role in the System " +
			"Console under User Management, Permissions.",
		"Add the bot account to its teams with Invite People, and then to the channels it answers in.",
		"Set Server in /settings mattermost to your Mattermost server's address.",
	}}
	if public == "" {
		out.Steps = append(out.Steps, "For slash commands and buttons, set Public address in /settings mattermost to an address where the "+
			"Mattermost server reaches icebath. Mattermost then calls that address followed by "+at.Path+".")
	} else {
		if at.Local != "" {
			out.Steps = append(out.Steps, at.Forward())
		}
		out.Steps = append(out.Steps, "Mattermost calls "+at.Named()+" for slash commands and buttons. When it is on your local network, add "+
			"its host in the System Console under Environment, Developer, Allow untrusted internal connections.")
	}
	out.Steps = append(out.Steps, "Turn the bot on with /chatapps on "+mattermostconfig.Name+". It creates its slash commands when it connects.")
	commands := ask.Host.Menu(ctx, cfg, mattermostconfig.Name)
	order, wanted := triggers(commands)
	for _, command := range commands {
		name := strings.ToLower(strings.TrimSpace(command.Name))
		switch {
		case public == "":
			out.LeftOut = append(out.LeftOut, gateway.MaterialLeftOut{Name: command.Name, Why: "Slash commands need Public address in " +
				"/settings mattermost. Until it is set, the command runs when typed in a message to the bot."})
		case !slices.Contains(order, name):
			out.LeftOut = append(out.LeftOut, gateway.MaterialLeftOut{Name: command.Name, Why: "Mattermost does not allow its name as a slash " +
				"command. It runs when typed in a message to the bot."})
		}
	}
	if public == "" {
		return out, nil
	}
	for _, trigger := range order {
		command := wanted[trigger]
		about := strs.Line(command.Help)
		if !strings.EqualFold(trigger, strings.TrimSpace(command.Name)) {
			about = "Alias for /" + strings.TrimSpace(command.Name) + ". " + about
		}
		out.Commands = append(out.Commands, gateway.MaterialCommand{Name: trigger, About: about, Usage: strs.Line(command.Usage)})
	}
	return out, nil
}
