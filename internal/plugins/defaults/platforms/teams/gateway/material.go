package gateway

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath-server/v2/internal/install"
	teamsconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/teams/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Teams app manifest versions. slashManifest is the first version with the / menu. plainManifest is the first version that lists this many
// commands, for Teams clients without the / menu.
const (
	slashManifest = "1.29"
	plainManifest = "1.24"
)

// Manifest schema limits: characters in the short name, the full name, the short and the full description, the developer name, the version,
// and a command's title and description, and commands in a list.
const (
	shortName     = 30
	fullName      = 100
	shortAbout    = 80
	fullAbout     = 4000
	developerName = 32
	versionLength = 256
	commandTitle  = 128
	commandAbout  = 4000
	mostCommands  = 12
)

// Keys for the setup material options.
const (
	optionName      = "name"
	optionAbout     = "description"
	optionLong      = "long_description"
	optionDeveloper = "developer"
	optionWebsite   = "website"
	optionPrivacy   = "privacy_url"
	optionTerms     = "terms_url"
	optionVersion   = "version"
	optionReads     = "reads"
	optionSlash     = "slash_menu"
)

// Values for optionSlash, which chooses whether the bot's commands are in the / menu in channels and group chats.
const (
	slashOn  = "on"
	slashOff = "off"
)

// Places where Teams shows a command list: after someone mentions a bot, or in the / menu.
const (
	triggerMention = "mention"
	triggerSlash   = "slash"
)

// Values of optionReads: whether channels and group chats send the bot only the messages that mention it, or every message.
const (
	readsMentions = "mentions"
	readsAll      = "all"
)

// File names for the app package that people upload, for the manifest next to it, and for the files inside the package.
const (
	packageFile  = teamsconfig.Name + "-app.zip"
	manifestFile = teamsconfig.Name + "-manifest.json"
	innerName    = "manifest.json"
	colorIcon    = "color.png"
	outlineIcon  = "outline.png"
)

// ground is the icon background and the app's accent color.
var ground = color.NRGBA{R: 0x1a, G: 0x1a, B: 0x2e, A: 0xff}

// accent is the same color as ground, in the manifest's hex notation.
const accent = "#1A1A2E"

// appID matches a Microsoft application ID.
var appID = lazyRegexp(`^[0-9a-fA-F]{8}-(?:[0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}$`)

// appVersion matches a semantic version, which is what the manifest's version is.
var appVersion = lazyRegexp(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?` +
	`(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

// appManifest is a Teams app manifest that adds the bot to direct chats, group chats and teams.
type appManifest struct {
	Schema    string `json:"$schema"`
	Manifest  string `json:"manifestVersion"`
	Version   string `json:"version"`
	ID        string `json:"id"`
	Developer struct {
		Name    string `json:"name"`
		Website string `json:"websiteUrl"`
		Privacy string `json:"privacyUrl"`
		Terms   string `json:"termsOfUseUrl"`
	} `json:"developer"`
	Name        spoken `json:"name"`
	Description spoken `json:"description"`
	Icons       struct {
		Color   string `json:"color"`
		Outline string `json:"outline"`
	} `json:"icons"`
	Accent string   `json:"accentColor"`
	Bots   []appBot `json:"bots"`
	// Access to every message in a team or a group chat. The app asks for this access by its application ID.
	Application   *appIdentity `json:"webApplicationInfo,omitempty"`
	Authorization *appAccess   `json:"authorization,omitempty"`
}

// spoken is a text with a short and a full form.
type spoken struct {
	Short string `json:"short"`
	Full  string `json:"full"`
}

type appBot struct {
	ID     string   `json:"botId"`
	Scopes []string `json:"scopes"`
	Files  bool     `json:"supportsFiles"`
	// Targeted lets people send the bot messages only they see, which the / menu needs.
	Targeted bool          `json:"supportsTargetedMessages,omitempty"`
	Commands []commandList `json:"commandLists,omitempty"`
}

type commandList struct {
	Triggers []string     `json:"triggers,omitempty"`
	Scopes   []string     `json:"scopes"`
	Commands []appCommand `json:"commands"`
}

// appCommand is a command in a list. When someone picks a command, Teams puts Prompt in the message box if Kind is "prompt", and the title
// otherwise.
type appCommand struct {
	Title  string `json:"title"`
	About  string `json:"description"`
	Kind   string `json:"type,omitempty"`
	Prompt string `json:"prompt,omitempty"`
}

type appIdentity struct {
	ID string `json:"id"`
}

type appAccess struct {
	Permissions struct {
		Resource []appPermission `json:"resourceSpecific"`
	} `json:"permissions"`
}

type appPermission struct {
	Name string `json:"name"`
	Kind string `json:"type"`
}

// materialOptions returns the options for the Teams setup material.
func materialOptions(cfg *config.Config) []gateway.MaterialOption {
	// A bot that answers without a mention needs every message, which Teams sends only to an app that asks for them.
	reads := readsMentions
	if !cfg.GetBool(accessconfig.Of(teamsconfig.Key, accessconfig.RequireMention)) ||
		len(cfg.GetStringSlice(accessconfig.Of(teamsconfig.Key, accessconfig.FreeChats))) > 0 {
		reads = readsAll
	}
	web := []string{"https://"}
	return []gateway.MaterialOption{
		gateway.PublicOption(),
		{Key: optionName, Title: "Name", About: "Name of the app in Teams. Its short form, which Teams shows, keeps 30 characters.",
			Default: "icebath", Most: fullName},
		{Key: optionAbout, Title: "Description", About: "Short description of the app.", Default: "Your icebath agent on Teams",
			Most: shortAbout},
		{Key: optionLong, Title: "Long description", About: "Description on the app's page, or empty to use the short one.", Most: fullAbout},
		{Key: optionReads, Title: "Messages", About: "Which channel and group chat messages Teams sends the bot.", Default: reads,
			Choices: []gateway.MaterialChoice{
				{Value: readsMentions, Title: "Mentions", About: "Only messages that mention the bot"},
				{Value: readsAll, Title: "Every message", About: "Needed to answer without a mention"},
			}},
		{Key: optionSlash, Title: "Slash menu", About: "Whether the bot's commands are in the / menu in channels and group chats. A command " +
			"picked there is private.", Default: slashOn, Choices: []gateway.MaterialChoice{
			{Value: slashOn, Title: "On", About: "Only whoever picks a command sees it and the answer"},
			{Value: slashOff, Title: "Off", About: "For a Teams that refuses the package with the / menu"},
		}},
		{Key: optionDeveloper, Title: "Developer", About: "Name of the individual or organization that runs the bot.", Default: "icebath",
			Most: developerName},
		{Key: optionWebsite, Title: "Website", About: "Page with support information, which Teams requires.", Default: install.Repository,
			Starts: web},
		{Key: optionPrivacy, Title: "Privacy page", About: "Your privacy statement, or empty to use the website.", Starts: web},
		{Key: optionTerms, Title: "Terms page", About: "Your terms of use, or empty to use the website.", Starts: web},
		{Key: optionVersion, Title: "Version", About: "Version of the app package. Raise it each time you upload a changed one.",
			Default: "1.0.0", Most: versionLength},
	}
}

// material builds what a Teams bot needs at Microsoft: the steps that register it, and once its application ID is set the app package
// that adds it to Teams.
func material(ctx context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	at := ask.Callback(cfg, gateway.Hook{Public: ask.Values[gateway.PublicAddress], Listen: cfg.GetString(teamsconfig.WebhookListen),
		Path: cfg.GetString(teamsconfig.WebhookPath), Shared: true})
	id := strings.TrimSpace(cfg.GetString(teamsconfig.ClientID))
	registered := appID().MatchString(id)
	var out gateway.Material
	if !appVersion().MatchString(ask.Values[optionVersion]) {
		return gateway.Material{}, &gateway.MaterialError{Fault: gateway.MaterialUnfit, Why: "Version must be a semantic version, such as 1.0.1."}
	}
	out.Steps = []string{
		"Open the Microsoft Entra admin center at https://entra.microsoft.com, go to Entra ID, App registrations, New registration. Give the " +
			"app a name, choose Single tenant only under Supported account types, and choose Register.",
		"On the app's Overview page, copy Application (client) ID into App ID and Directory (tenant) ID into Tenant ID in /settings teams.",
		"Under Certificates & secrets, Client secrets, choose New client secret, pick when it expires, and choose Add. Copy its Value, not " +
			"its Secret ID, into Client secret in /settings teams. Microsoft shows the value only once, and a secret lasts at most 24 months.",
		"In the Azure portal at https://portal.azure.com, choose Create a resource, search for Azure Bot, and choose Create. This needs an " +
			"Azure subscription. Under Microsoft App ID, choose Single Tenant and Use existing app registration, and enter the same app ID and " +
			"tenant ID. Then choose Review + create and Create.",
		at.Forward(),
		"In the Azure Bot, open Settings, Configuration, and set Messaging endpoint to " + at.Named() + ".",
		"In the Azure Bot, open Settings, Channels, choose Microsoft Teams, agree to the terms of service, pick your cloud on the Messaging " +
			"tab, and choose Apply.",
		"To let the bot upload files to channels, open API permissions on the app registration, add the Microsoft Graph application " +
			"permission Files.ReadWrite.All, and grant admin consent. File uploads also need Tenant ID.",
	}
	if !registered {
		out.Steps = append(out.Steps, "Once App ID in /settings teams holds the application ID, ask for this setup again. It then has the "+
			"app package to upload to Teams.", "Turn the bot on with /chatapps on "+teamsconfig.Name+".")
		return out, nil
	}
	commands := ask.Host.Menu(ctx, cfg, teamsconfig.Name)
	listed := []appCommand{}
	for _, command := range commands {
		title := "/" + strings.TrimPrefix(strings.TrimSpace(command.Name), "/")
		if len(listed) == mostCommands || utf8.RuneCountInString(title) > commandTitle {
			out.LeftOut = append(out.LeftOut, gateway.MaterialLeftOut{Name: command.Name, Why: "Teams lists at most 12 commands per bot, " +
				"each with at most 128 characters. It runs when typed in a message to the bot."})
			continue
		}
		about := strs.Fit(strs.Filled(strs.Line(command.Help), "Run "+title), commandAbout, "...")
		listed = append(listed, appCommand{Title: title, About: about})
		out.Commands = append(out.Commands, gateway.MaterialCommand{Name: title[1:], About: about, Usage: strs.Line(command.Usage)})
	}
	manifest, err := json.MarshalIndent(manifestOf(id, ask.Values, listed), "", "  ")
	if err != nil {
		return gateway.Material{}, errors.New("Could not write the Teams app manifest. Try again.")
	}
	manifest = append(manifest, '\n')
	packed, err := packageOf(manifest)
	if err != nil {
		return gateway.Material{}, errors.New("Could not write the Teams app package. Try again.")
	}
	out.Files = []gateway.MaterialFile{
		{Name: packageFile, About: "App package to upload to Teams, which holds the manifest and its icons.", Type: "application/zip", Data: packed},
		{Name: manifestFile, About: "App manifest in the package, to read or to import in the Teams Developer Portal.", Type: "application/json",
			Data: manifest},
	}
	upload := "In Teams, open Apps, Manage your apps, Upload an app, Upload a custom app, select " +
		strs.Filled(ask.Place(packageFile), packageFile) + ", and choose Add. Your Teams admin must let you upload custom apps. Teams for GCC " +
		"High, DoD and 21Vianet does not take them."
	if ask.Values[optionReads] == readsAll {
		upload += " When you add the app to a team or a group chat, Teams asks for consent to let it read every message there. Your " +
			"organization's policies decide who may give it."
	}
	out.Steps = append(out.Steps, "Turn the bot on with /chatapps on "+teamsconfig.Name+".", upload)
	if ask.Values[optionSlash] == slashOn {
		out.Steps = append(out.Steps, "In a channel or a group chat with the bot, type / in an empty message box and pick one of its commands, or "+
			"the bot's name to ask it something else. Only you see that message and the answer. Teams deletes both after 24 hours. A file in the "+
			"answer arrives in your own chat with the bot.",
			"If Teams refuses the package, set Slash menu to off in this setup and upload the new package.")
	}
	return out, nil
}

// manifestOf returns the app manifest for the bot with the application ID id. The app has the same ID.
func manifestOf(id string, values map[string]string, commands []appCommand) appManifest {
	name, about := strs.Line(values[optionName]), strs.Line(values[optionAbout])
	slashed, edition := values[optionSlash] == slashOn, plainManifest
	if slashed {
		edition = slashManifest
	}
	out := appManifest{Schema: "https://developer.microsoft.com/en-us/json-schemas/teams/v" + edition + "/MicrosoftTeams.schema.json",
		Manifest: edition, Version: values[optionVersion], ID: id,
		Name: spoken{Short: strs.Head(name, shortName), Full: name}, Description: spoken{Short: about, Full: strs.Filled(values[optionLong], about)},
		Accent: accent}
	out.Developer.Name, out.Developer.Website = strs.Line(values[optionDeveloper]), values[optionWebsite]
	out.Developer.Privacy = strs.Filled(values[optionPrivacy], values[optionWebsite])
	out.Developer.Terms = strs.Filled(values[optionTerms], values[optionWebsite])
	out.Icons.Color, out.Icons.Outline = colorIcon, outlineIcon
	bot := appBot{ID: id, Scopes: []string{"personal", "team", "groupChat"}, Files: true, Targeted: slashed}
	// The / menu shows a command's title after its slash, and the prompt puts the slash into the message, so the bot reads a command.
	picked := make([]appCommand, len(commands))
	for i, command := range commands {
		picked[i] = appCommand{Title: strings.TrimPrefix(command.Title, "/"), About: command.About, Kind: "prompt", Prompt: command.Title}
	}
	if len(commands) > 0 {
		// Each scope takes a separate command list. The bot's / menu exists only in channels and group chats.
		for _, scope := range bot.Scopes {
			list := commandList{Scopes: []string{scope}, Commands: commands}
			if slashed && scope != "personal" {
				list.Triggers, list.Commands = []string{triggerSlash, triggerMention}, picked
			}
			bot.Commands = append(bot.Commands, list)
		}
	}
	out.Bots = []appBot{bot}
	if values[optionReads] == readsAll {
		out.Application, out.Authorization = &appIdentity{ID: id}, &appAccess{}
		out.Authorization.Permissions.Resource = []appPermission{{Name: "ChannelMessage.Read.Group", Kind: "Application"},
			{Name: "ChatMessage.Read.Chat", Kind: "Application"}}
	}
	return out
}

// packageOf returns the app package: a zip archive with manifest and the two icons Teams requires.
func packageOf(manifest []byte) ([]byte, error) {
	full, err := icon(192, ground)
	if err != nil {
		return nil, err
	}
	outline, err := icon(32, color.Transparent)
	if err != nil {
		return nil, err
	}
	var packed bytes.Buffer
	archive := zip.NewWriter(&packed)
	for _, file := range []struct {
		name string
		data []byte
	}{{innerName, manifest}, {colorIcon, full}, {outlineIcon, outline}} {
		entry, err := archive.Create(file.name)
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(file.data); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return packed.Bytes(), nil
}

// icon draws a square icon size pixels wide as a PNG: a white frame, an ice cube, on back.
func icon(size int, back color.Color) ([]byte, error) {
	drawn := image.NewNRGBA(image.Rect(0, 0, size, size))
	near, far, line := size/4, size-size/4, size/16
	for y := range size {
		for x := range size {
			inside := x >= near && x < far && y >= near && y < far
			hollow := x >= near+line && x < far-line && y >= near+line && y < far-line
			if inside && !hollow {
				drawn.Set(x, y, color.White)
			} else {
				drawn.Set(x, y, back)
			}
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, drawn); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
