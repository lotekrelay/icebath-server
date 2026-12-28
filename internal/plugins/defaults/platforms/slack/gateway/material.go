package gateway

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	slackconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/slack/config"
)

// Keys for the setup material options.
const (
	// OptionContents chooses the file contents: ContentsApp or ContentsCommands.
	OptionContents = "contents"
	// OptionExperience is Assistant, Agent or Plain.
	OptionExperience = "experience"
	optionName       = "name"
	optionAbout      = "description"
	optionLong       = "long_description"
	optionAddress    = "request_url"
)

// Values for OptionContents.
const (
	// ContentsApp is the complete app manifest.
	ContentsApp = "app"
	// ContentsCommands is the features.slash_commands portion, to merge into an existing app manifest.
	ContentsCommands = "commands"
)

// File names for the complete manifest and for its slash command portion.
const (
	manifestFile = slackconfig.Name + "-manifest.json"
	commandsFile = slackconfig.Name + "-commands.json"
)

// preparation is the setup material for the Slack app. Its file is the app manifest, with the slash commands the gateway in apps offers on
// Slack.
func preparation(apps *gateway.Registry) gateway.Preparation {
	return gateway.Preparation{App: slackconfig.Name,
		Options: func(*config.Config) []gateway.MaterialOption {
			return []gateway.MaterialOption{
				{Key: OptionContents, Title: "Manifest", About: "Whether to build the whole app manifest or only its slash commands.",
					Default: ContentsApp, Choices: []gateway.MaterialChoice{
						{Value: ContentsApp, Title: "Whole app", About: "Creates a new Slack app or replaces an existing app's manifest"},
						{Value: ContentsCommands, Title: "Slash commands", About: "Adds the commands to the manifest your app has"},
					}},
				{Key: optionName, Title: "Name", About: "Name of the app and its bot. Slack shows 35 characters of the app name and 80 of " +
					"the bot name.", Default: appName},
				{Key: optionAbout, Title: "Description", About: "Short description of the app. Slack keeps 140 characters.", Default: appAbout},
				{Key: optionLong, Title: "Long description", About: "Longer description of the app, or empty to leave it out.",
					Least: longMin, Most: longMax},
				{Key: OptionExperience, Title: "Messaging experience", About: "How people talk to the app in Slack. Slack does not let " +
					"an app go back from Agent to Assistant.", Default: Agent,
					Choices: []gateway.MaterialChoice{
						{Value: Agent, Title: "Agent", About: "The Messages tab, which also tells the agent which channel is open"},
						{Value: Assistant, Title: "Assistant", About: "Chat and History tabs, only for an app that has them, until February 2027"},
						{Value: Plain, Title: "None", About: "Direct messages and mentions only"},
					}},
				{Key: optionAddress, Title: "Request address", About: "Request URL written on each command. Socket Mode ignores it.",
					Default: manifestURL},
			}
		},
		Build: func(ctx context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
			if ask.Values[OptionContents] == ContentsCommands {
				manifest, err := manifestFor(ctx, cfg, apps, ask.Values[optionAddress])
				if err != nil {
					return gateway.Material{}, err
				}
				return manifestMaterial(manifest, manifest.Features.Slashes, manifest.Left, gateway.MaterialFile{Name: commandsFile,
					About: "Slash commands to merge into your Slack app's manifest."}, commandSteps(ask.Place(commandsFile)))
			}
			manifest, err := appFor(ctx, cfg, apps, appAsk{name: ask.Values[optionName], about: ask.Values[optionAbout],
				long: ask.Values[optionLong], experience: ask.Values[OptionExperience], address: ask.Values[optionAddress]})
			if err != nil {
				return gateway.Material{}, err
			}
			return manifestMaterial(manifest, manifest.Features.Slashes, manifest.Left, gateway.MaterialFile{Name: manifestFile,
				About: "App manifest that creates or updates your Slack app."}, appSteps(ask.Place(manifestFile)))
		},
	}
}

// manifestMaterial returns the setup material for manifest. Its file is manifest as indented JSON. It also lists the slash commands that
// manifest registers and the commands without a slash command.
func manifestMaterial(manifest any, slashes []manifestCommand, left []gateway.MaterialLeftOut, file gateway.MaterialFile,
	steps []string) (gateway.Material, error) {
	written, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return gateway.Material{}, errors.New("Could not write the Slack manifest. Try again.")
	}
	file.Type, file.Data = "application/json", append(written, '\n')
	out := gateway.Material{Files: []gateway.MaterialFile{file}, Steps: steps, LeftOut: left}
	for _, slash := range slashes {
		out.Commands = append(out.Commands, gateway.MaterialCommand{Name: slash.Command[1:], About: slash.Description, Usage: slash.Usage})
	}
	return out, nil
}

// appSteps returns the steps that install or update a Slack app from a manifest saved at path, or pasted when path is empty.
func appSteps(path string) []string {
	manifest := "the manifest"
	if path != "" {
		manifest = "the contents of " + path
	}
	return []string{
		"For a new app, open https://api.slack.com/apps, choose Create New App, and choose to create it from a manifest. Paste " + manifest +
			", pick the workspace, choose Next, check the summary, and choose Create.",
		"For an existing app, select it at https://api.slack.com/apps, open App Manifest in the sidebar, replace what is there with " +
			manifest + ", and save.",
		"Open OAuth & Permissions and choose Install to Workspace. An existing app needs this again only when the manifest gave it new " +
			"scopes, and Install App in the sidebar then has Reinstall to Workspace.",
		"On the OAuth & Permissions page, copy the bot token, which starts with xoxb-, into Bot token in /settings slack.",
		"Under Basic Information, App-level tokens, generate a token with the scope connections:write, and copy it into App token in " +
			"/settings slack. It starts with xapp-. The manifest turns on Socket Mode, which needs this token.",
		"Turn the bot on with /chatapps on " + slackconfig.Name + ".",
	}
}

// commandSteps returns the steps that add the slash commands to an app's manifest from a file saved at path, or pasted when path is empty.
func commandSteps(path string) []string {
	merge := "Merge the slash commands into the manifest, so each command gets its own. Socket Mode ignores the url values."
	if path != "" {
		merge = "Merge the contents of " + path + " into the manifest, so each command gets its own slash command. Socket Mode ignores the " +
			"url values."
	}
	return []string{
		"Select your app at https://api.slack.com/apps and open App Manifest in the sidebar.",
		merge,
		"Save. The commands work at once in a workspace whose install has the scope commands. If the app did not have that scope, add it to " +
			"the bot scopes and reinstall the app.",
	}
}
