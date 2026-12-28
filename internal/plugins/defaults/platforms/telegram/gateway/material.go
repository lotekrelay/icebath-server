package gateway

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/access/config"
	telegramconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// material builds the steps that create a Telegram bot with @BotFather, and the command menu icebath publishes once it connects.
func material(ctx context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	out := gateway.Material{Steps: []string{
		"Open @BotFather in Telegram, send /newbot, and give the bot a name and a username. The username has 5 to 32 letters, digits and " +
			"underscores, ends in bot, and cannot be changed later.",
		"Copy the token from @BotFather into Token in /settings telegram. It is a number, a colon and a secret.",
	}}
	if !cfg.GetBool(accessconfig.Of(telegramconfig.Key, accessconfig.RequireMention)) ||
		len(cfg.GetStringSlice(accessconfig.Of(telegramconfig.Key, accessconfig.FreeChats))) > 0 {
		out.Steps = append(out.Steps, "Send /setprivacy to @BotFather, select the bot, and turn privacy mode off. Telegram otherwise sends "+
			"the bot only the group messages meant for it, such as commands and replies to it, unless the bot is an admin in the group. "+
			"Then remove the bot from its groups and add it again, since the change takes effect only then.")
	}
	if cfg.GetBool(telegramconfig.AutoTopic) {
		out.Steps = append(out.Steps, "Open the @BotFather Mini App, select the bot, and turn on Threaded Mode in its settings, which New "+
			"topics in /settings telegram needs.")
	}
	out.Steps = append(out.Steps, "To pick commands from any chat by typing the bot's username, send /setinline to @BotFather, select the "+
		"bot, and send the text to show in the input field after the username.")
	if hook := strings.TrimSpace(cfg.GetString(telegramconfig.WebhookURL)); hook != "" {
		to := "/api/platforms/" + telegramconfig.Name + "/events on the icebath API through your tunnel or proxy."
		if listen := strings.TrimSpace(cfg.GetString(telegramconfig.WebhookListen)); listen != "" {
			to = listen + " through your tunnel or proxy, and keep the path."
		}
		out.Steps = append(out.Steps, "Forward requests for "+hook+" to "+to)
	}
	out.Steps = append(out.Steps, "Turn the bot on with /chatapps on "+telegramconfig.Name+". It publishes its command menu when it connects.")
	commands := ask.Host.Menu(ctx, cfg, telegramconfig.Name)
	menu, spelled, _ := (&bot{link: &gateway.Link{Config: cfg}}).listed(commands)
	usages, shown := map[string]string{}, map[string]bool{}
	for _, command := range commands {
		usages[command.Name] = strs.Line(command.Usage)
	}
	for _, entry := range menu {
		shown[spelled[entry.Command]] = true
		out.Commands = append(out.Commands, gateway.MaterialCommand{Name: entry.Command, About: entry.Description,
			Usage: usages[spelled[entry.Command]]})
	}
	why := fmt.Sprintf("The menu lists %d commands (Menu size in /settings telegram), with names of up to 32 "+
		"lowercase letters, digits and underscores. It runs when typed.", cfg.GetInt(telegramconfig.MenuSize))
	for _, command := range commands {
		if !shown[command.Name] {
			out.LeftOut = append(out.LeftOut, gateway.MaterialLeftOut{Name: command.Name, Why: why})
		}
	}
	return out, nil
}
