package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	slackconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Slack slash command limits: an app manifest accepts up to 50 slash commands, a name holds at most 32 lowercase letters, digits,
// hyphens and underscores, and descriptions and usage hints are kept short for the slash menu.
const (
	mostSlashes = 50
	slashName   = 32
	slashHelp   = 140
	slashUsage  = 100
)

// manifestURL is the request URL for the slash commands in the manifest. With Socket Mode, commands arrive over the socket and Slack
// ignores this URL.
const manifestURL = "https://icebath.invalid/slack/commands"

// parent is the app's own slash command, always the manifest's first, which runs any command as /icebath <command>.
const parent = "icebath"

// slashUnfit matches characters Slack does not accept in a slash command name.
var slashUnfit = lazyRegexp(`[^a-z0-9_\-]`)

// slackBuiltins lists Slack's own slash commands, which an app cannot register.
var slackBuiltins = []string{"me", "status", "away", "dnd", "shrug", "remind", "msg", "feed", "who", "collapse", "expand", "leave", "join",
	"open", "search", "topic", "mute", "pro", "shortcuts"}

// slashCommand is one native Slack slash command offered in the app manifest.
type slashCommand struct {
	name, help, usage string
}

// manifestCommand is one entry in the manifest's features.slash_commands list.
type manifestCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
	Escape      bool   `json:"should_escape"`
	URL         string `json:"url"`
	Usage       string `json:"usage_hint,omitempty"`
}

// slashManifest is the slash command portion of a Slack app manifest, to merge into the existing manifest in Slack's app settings. Left
// lists the commands without their own slash command and the reason for each. It is not part of the manifest.
type slashManifest struct {
	Features struct {
		Slashes []manifestCommand `json:"slash_commands"`
	} `json:"features"`
	Left []gateway.MaterialLeftOut `json:"-"`
}

// Reasons for a command without its own slash command on Slack. Every command stays reachable through /icebath.
const (
	reached  = " Run it as /" + parent + " followed by its name."
	leftFull = "Slack allows 50 slash commands per app." + reached + " List rarely used commands under Commands under /" + parent +
		" in /settings slack to make room for it."
	leftHidden = "The setting Commands under /" + parent + " in /settings slack lists it." + reached
	leftSlacks = "Slack has a built-in command with that name." + reached
	leftTaken  = "Another command already has its name on Slack." + reached
	leftUnfit  = "Slack takes only letters, digits, hyphens and underscores in the name of a command." + reached
)

// offer is what the app manifest offers on Slack for a menu of commands. The manifest, the Slack connection's receiving of slash
// commands and Spelled all read it, so how a command is typed on Slack and what the manifest registers cannot disagree.
type offer struct {
	// slashes are the native slash commands, /icebath first.
	slashes []slashCommand
	// left lists the canonical commands without a native slash command and the reason for each. /icebath <command> runs them.
	left []gateway.MaterialLeftOut
	// typed maps each lowercase command name and alias that has a native slash command to that slash command's name.
	typed map[string]string
	// runs maps each native slash command's name, other than /icebath, to the command name or alias it runs, which differs from the
	// slash command's name when Slack's naming rules changed it.
	runs map[string]string
}

// spelled returns how a person types command on Slack: /<slash> when o gives it a native slash command, else /icebath <command>, the
// form every command keeps whether the profile keeps it under /icebath, Slack's cap left it out, Slack reserves its name, or the
// commands are not known yet (a nil o).
func (o *offer) spelled(command string) string {
	command = strings.TrimPrefix(strings.TrimSpace(command), "/")
	if o != nil {
		if slash, ok := o.typed[strings.ToLower(command)]; ok {
			return "/" + slash
		}
	}
	return strings.TrimSpace("/" + parent + " " + command)
}

// slashOf sanitizes a command name for Slack: lowercase, only letters, digits, hyphens and underscores, no leading or trailing hyphen or
// underscore, at most 32 characters.
func slashOf(name string) string {
	return strs.Head(strings.Trim(slashUnfit().ReplaceAllString(strings.ToLower(name), ""), "-_"), slashName)
}

// slashes returns what the app manifest offers for commands: /icebath first, so every command stays reachable as /icebath <command>, then
// each canonical command name, then aliases, deduplicated and capped at Slack's limit, the canonical names without their own slash command,
// and how each command is typed. Slack's own commands and the names in hidden stay reachable only through /icebath.
func slashes(commands []gateway.Command, hidden []string) offer {
	out := offer{slashes: []slashCommand{{name: parent, help: "Run any icebath command, such as /icebath help", usage: "[command] [arguments]"}},
		typed: map[string]string{}, runs: map[string]string{}}
	seen, kept := map[string]bool{parent: true}, map[string]bool{}
	for _, name := range hidden {
		if name = slashOf(strings.TrimPrefix(strings.TrimSpace(name), "/")); name != "" {
			kept[name] = true
		}
	}
	add := func(name, help, usage string, canonical bool) {
		slash, why := slashOf(name), ""
		switch {
		case slash == "":
			why = leftUnfit
		case kept[slash]:
			why = leftHidden
		case slices.Contains(slackBuiltins, slash):
			why = leftSlacks
		case seen[slash]:
			why = leftTaken
		case len(out.slashes) >= mostSlashes:
			why = leftFull
		}
		if slash != "" {
			seen[slash] = true
		}
		if why != "" {
			if canonical {
				out.left = append(out.left, gateway.MaterialLeftOut{Name: name, Why: why})
			}
			return
		}
		out.slashes = append(out.slashes, slashCommand{name: slash, help: strs.Head(strs.Line(help), slashHelp),
			usage: strs.Head(strs.Line(usage), slashUsage)})
		out.runs[slash] = name
		if key := strings.ToLower(name); out.typed[key] == "" {
			out.typed[key] = slash
		}
	}
	for _, command := range commands {
		add(command.Name, command.Help, command.Usage, true)
	}
	// Every canonical name has its place by now, so an alias's description names the command as it is typed on Slack.
	for _, command := range commands {
		for _, alias := range command.Aliases {
			add(alias, "Alias for "+out.spelled(command.Name)+". "+strs.Line(command.Help), command.Usage, false)
		}
	}
	return out
}

// manifested builds the features.slash_commands portion of the manifest from o. address is the request URL for each command, which Socket
// Mode ignores.
func manifested(o offer, address string) slashManifest {
	var out slashManifest
	out.Features.Slashes = []manifestCommand{}
	for _, entry := range o.slashes {
		out.Features.Slashes = append(out.Features.Slashes, manifestCommand{Command: "/" + entry.name,
			Description: strs.Filled(entry.help, "Run /"+entry.name), URL: address, Usage: entry.usage})
	}
	out.Left = o.left
	return out
}

// offerFor returns what the app manifest offers for the commands the gateway offers on Slack for cfg, localized in the profile language
// as the gateway publishes them to command menus, leaving out the commands the profile keeps under /icebath. These are the inputs the
// Slack connection reads when the gateway hands it the same menu (Menu).
func offerFor(ctx context.Context, cfg *config.Config, apps *gateway.Registry) (offer, error) {
	if apps == nil || apps.Host() == nil {
		return offer{}, errors.New("The chat gateway is not running, so the Slack commands could not be listed.")
	}
	return slashes(apps.Host().Menu(ctx, cfg, slackconfig.Name), cfg.GetStringSlice(slackconfig.ViaIcebath)), nil
}

// manifestFor builds the manifest portion for the commands the gateway offers on Slack for cfg (see offerFor).
func manifestFor(ctx context.Context, cfg *config.Config, apps *gateway.Registry, address string) (slashManifest, error) {
	o, err := offerFor(ctx, cfg, apps)
	if err != nil {
		return slashManifest{}, err
	}
	return manifested(o, address), nil
}

// SpelledFor returns how a person types command on Slack in cfg's profile, the answer the Slack connection gives (Spelled) from the
// same commands and settings as the app manifest: /<name> for a native slash command, else /icebath <name>. It is /icebath <name>
// when the gateway is not running, the form that reaches every command.
func SpelledFor(ctx context.Context, cfg *config.Config, apps *gateway.Registry, command string) string {
	o, err := offerFor(ctx, cfg, apps)
	if err != nil {
		return (*offer)(nil).spelled(command)
	}
	return o.spelled(command)
}
