package gateway

import (
	"context"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	discordconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// optionApplication is the key for the application ID option. The invite link contains that ID.
const optionApplication = "application_id"

// materialOptions returns the options for the Discord setup material. A bot's token contains the bot's ID, which is also the application's
// ID except for the oldest bots, so the option accepts a different ID.
func materialOptions(cfg *config.Config) []gateway.MaterialOption {
	return []gateway.MaterialOption{{Key: optionApplication, Title: "Application ID", Default: discordconfig.BotID(cfg.GetString(discordconfig.Token)),
		About: "ID on the application's General Information page, for the invite link. It is read from Token once that is set."}}
}

// material builds the steps that create a Discord application and invite its bot with the permissions it needs, and the commands icebath
// publishes once it connects. listed and commands tell which commands are picked through /skill.
func material(ctx context.Context, cfg *config.Config, ask gateway.MaterialAsk, listed *skills.Registry,
	commands *slash.Registry) gateway.Material {
	intents := "On its Bot page, turn on Message Content Intent under Privileged Gateway Intents. Turn on Server Members Intent there too to " +
		"let the bot mention people by their display name."
	if cfg.GetString(discordconfig.ServerTools) != discordconfig.ToolsOff {
		intents = "On its Bot page, turn on Message Content Intent and Server Members Intent under Privileged Gateway Intents. The server " +
			"tools need the second one to list members, and the bot needs it to mention people by their display name."
	}
	join := "Open " + invite(ask.Values[optionApplication]) + " and select a server to add the bot to. You need the Manage " +
		"Server permission there."
	if ask.Values[optionApplication] == "" {
		join = "Copy Application ID from the General Information page, put it in place of APPLICATION_ID in " + invite("APPLICATION_ID") +
			", open that address, and select a server to add the bot to. You need the Manage Server permission there."
	}
	out := gateway.Material{Steps: []string{
		"Open https://discord.com/developers/applications and create an application.",
		intents,
		"On the Bot page, under Token, choose Reset Token and copy the new token into Token in /settings discord.",
		join,
	}}
	shown := cfg.GetBool(discordconfig.SlashCommands)
	turn := "Turn the bot on with /chatapps on " + discordconfig.Name + "."
	switch {
	case cfg.GetString(discordconfig.CommandSync) == discordconfig.SyncOff:
		turn += " Command sync in /settings discord is off, so the slash menu will not change."
		shown = false
	case shown:
		turn += " It publishes its slash commands when it connects."
	default:
		turn += " Slash commands in /settings discord is off, so the bot has no slash menu."
	}
	out.Steps = append(out.Steps, turn)
	if !shown {
		return out
	}
	b := &bot{link: &gateway.Link{Config: cfg}, skills: listed, catalog: commands}
	offered := ask.Host.Menu(ctx, cfg, discordconfig.Name)
	menu, have := b.menu(offered), map[string]bool{}
	for _, command := range menu {
		have[b.unspelled(command.Name)] = true
		out.Commands = append(out.Commands, gateway.MaterialCommand{Name: command.Name, About: command.Description, Usage: used(command)})
	}
	// A command that loads a skill is picked through /skill while that is on the menu.
	_, loads := b.skillMenu(nil)
	picked := slices.ContainsFunc(menu, func(command *discordgo.ApplicationCommand) bool { return command.Name == skillCommand })
	for _, command := range offered {
		if name := strings.ToLower(strings.TrimSpace(command.Name)); !have[name] && !(picked && loads[name]) {
			out.LeftOut = append(out.LeftOut, gateway.MaterialLeftOut{Name: command.Name, Why: "Discord takes at most 100 commands per bot, " +
				"with names of at most 32 letters, digits, hyphens and underscores. It runs when typed in a message to the bot."})
		}
	}
	return out
}

// used returns the arguments a Discord command takes. A gateway command has one free text option, and its description is the usage. For any
// other command, used returns the option names.
func used(command *discordgo.ApplicationCommand) string {
	if len(command.Options) == 1 && command.Options[0].Name == argsOption {
		return strs.Line(command.Options[0].Description)
	}
	var words []string
	for _, option := range command.Options {
		if option.Required {
			words = append(words, "<"+option.Name+">")
		} else {
			words = append(words, "["+option.Name+"]")
		}
	}
	return strings.Join(words, " ")
}
