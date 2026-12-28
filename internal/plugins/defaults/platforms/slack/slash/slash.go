package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/access"
	slackconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/slack/config"
	slackgateway "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/slack/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
)

// appUsage is the argument hint for /slackapp.
const appUsage = "[assistant|agent|none] [save]"

type commands struct {
	apps *gateway.Registry
}

// Register registers /slackmanifest and /slackapp, which show the setup material for the Slack app with the commands the gateway in apps
// offers on Slack.
func Register(registry *slash.Registry, apps *gateway.Registry) {
	registry.Register(commands{apps: apps})
}

// view asks the caller's client for the setup material for the Slack app, which the chat apps view shows. set contains its options in the
// same form as the arguments for /chatapps setup.
func view(set string) *slash.UiAction {
	return slash.OpenView("chatapps").WithArgument(strings.TrimSpace("setup " + slackconfig.Name + " " + set))
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{
		Name:     "slackmanifest",
		Help:     "Show the slash commands to paste into your Slack app manifest",
		Run:      c.manifest,
		UiAction: view("--set " + slackgateway.OptionContents + "=" + slackgateway.ContentsCommands),
	}, {
		Name:     "slackapp",
		Usage:    appUsage,
		Help:     "Build the complete Slack app manifest to create or update your Slack app, and save it with save",
		Run:      c.app,
		UiAction: view(""),
		Values: func(context.Context, slash.Ask) []slash.Value {
			return []slash.Value{{Text: slackgateway.Assistant}, {Text: slackgateway.Agent}, {Text: slackgateway.Plain}, {Text: "save"}}
		},
	}}
}

// typed returns how the person who sent call types the named command: as the Slack app manifest offers it when the call came from
// Slack (slackgateway.SpelledFor), /name elsewhere.
func (c commands) typed(ctx context.Context, call *slash.Call, command string) string {
	if strings.EqualFold(strings.TrimSpace(call.Platform), slackconfig.Name) {
		return slackgateway.SpelledFor(ctx, call.Config, c.apps, command)
	}
	return "/" + command
}

// material builds the setup material for the Slack app from the session's profile and values, which are listed by option key. It saves the
// file when save is true.
func (c commands) material(ctx context.Context, call *slash.Call, values map[string]string, save bool) (gateway.Prepared, error) {
	if call.Config == nil {
		return gateway.Prepared{}, errors.New("Could not read the profile settings, so no manifest was built.")
	}
	if c.apps == nil || c.apps.Host() == nil {
		return gateway.Prepared{}, errors.New("The chat gateway is not running, so the Slack commands could not be listed.")
	}
	return c.apps.Host().Material(ctx, call.Config, slackconfig.Name, values, save)
}

// manifest prints the features.slash_commands manifest portion with instructions for merging it into the Slack app.
func (c commands) manifest(ctx context.Context, call *slash.Call) (string, error) {
	made, err := c.material(ctx, call, map[string]string{slackgateway.OptionContents: slackgateway.ContentsCommands}, false)
	if err != nil {
		return "", err
	}
	return shown(made), nil
}

// app prints the complete Slack app manifest for the session's profile in the chosen messaging experience, saving it in the profile
// folder when "save" is given.
func (c commands) app(ctx context.Context, call *slash.Call) (string, error) {
	values, save := map[string]string{}, false
	for _, word := range strings.Fields(strings.ToLower(call.Argument)) {
		switch word {
		case slackgateway.Assistant, slackgateway.Agent, slackgateway.Plain:
			values[slackgateway.OptionExperience] = word
		case "save":
			save = true
		default:
			return "", fmt.Errorf("%q is not an option for %s. Use %s.", word, c.typed(ctx, call, "slackapp"), appUsage)
		}
	}
	// Saving writes a file in the profile folder on the server's computer, which a chat app user may not do.
	if save && (!access.Local(call.Platform) || call.Commands != nil) {
		return "", fmt.Errorf("Only a person at an icebath client can save the Slack manifest. Run %s without save to see it.",
			c.typed(ctx, call, "slackapp"))
	}
	made, err := c.material(ctx, call, values, save)
	if err != nil {
		return "", err
	}
	if experience := values[slackgateway.OptionExperience]; experience != "" && !save {
		call.Open(view("--set " + slackgateway.OptionExperience + "=" + experience))
	}
	return shown(made), nil
}

// shown writes the material as an answer: its file, or where it was saved, then the steps and the commands left out.
func shown(made gateway.Prepared) string {
	var out strings.Builder
	for _, file := range made.Files {
		if file.Path != "" {
			out.WriteString("Saved the Slack app manifest to " + file.Path + ".\n\n")
			continue
		}
		out.WriteString("```json\n" + string(file.Data) + "```\n\n")
	}
	for i, step := range made.Steps {
		fmt.Fprintf(&out, "%d. %s\n", i+1, step)
	}
	if len(made.LeftOut) > 0 {
		out.WriteString("\nCommands without their own slash command:\n")
	}
	for _, reason := range made.Reasons() {
		out.WriteString("- " + strings.Join(reason.Names, ", ") + ": " + reason.Why + "\n")
	}
	return strings.TrimSpace(out.String())
}
