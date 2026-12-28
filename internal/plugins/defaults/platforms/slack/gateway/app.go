package gateway

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Slack app manifest limits and defaults.
const (
	// longMin and longMax bound the long description Slack accepts for the app directory page, in characters.
	longMin = 175
	longMax = 4000
	// shortName, botName and shortAbout are the display lengths Slack keeps for the app name, bot name and short description.
	shortName  = 35
	botName    = 80
	shortAbout = 140
	// appName and appAbout are the default name and description for the app.
	appName  = "icebath"
	appAbout = "Your icebath agent on Slack"
)

// Messaging experiences a manifest can declare: how people talk to the app in Slack.
const (
	// Assistant is Slack's assistant view: threads in a side panel and direct messages.
	Assistant = "assistant"
	// Agent is Slack's agent view in the Messages tab, which also passes along the channel that is open in Slack.
	Agent = "agent"
	// Plain offers bot direct messages and mentions only.
	Plain = "none"
)

// appManifest is a complete Slack app manifest. People paste it into "Create New App, From an app manifest" or an app's App Manifest page.
// Left lists the commands without their own slash command and the reason for each. It is not part of the manifest.
type appManifest struct {
	Meta     appMeta                   `json:"_metadata"`
	Display  appDisplay                `json:"display_information"`
	Features appFeatures               `json:"features"`
	OAuth    appOAuth                  `json:"oauth_config"`
	Settings appSettings               `json:"settings"`
	Left     []gateway.MaterialLeftOut `json:"-"`
}

type appMeta struct {
	Major int `json:"major_version"`
	Minor int `json:"minor_version"`
}

type appDisplay struct {
	Name       string `json:"name"`
	About      string `json:"description"`
	Long       string `json:"long_description,omitempty"`
	Background string `json:"background_color"`
}

type appFeatures struct {
	Home      appHome           `json:"app_home"`
	Bot       appBot            `json:"bot_user"`
	Slashes   []manifestCommand `json:"slash_commands"`
	Assistant *appView          `json:"assistant_view,omitempty"`
	Agent     *appAgentView     `json:"agent_view,omitempty"`
}

type appHome struct {
	HomeTab      bool `json:"home_tab_enabled"`
	MessagesTab  bool `json:"messages_tab_enabled"`
	MessagesRead bool `json:"messages_tab_read_only_enabled"`
}

type appBot struct {
	Name   string `json:"display_name"`
	Online bool   `json:"always_online"`
}

type appView struct {
	About string `json:"assistant_description"`
}

type appAgentView struct {
	About string `json:"agent_description"`
}

type appOAuth struct {
	Scopes struct {
		Bot []string `json:"bot"`
	} `json:"scopes"`
}

type appSettings struct {
	Events struct {
		Bot []string `json:"bot_events"`
	} `json:"event_subscriptions"`
	Interactivity struct {
		Enabled bool `json:"is_enabled"`
	} `json:"interactivity"`
	OrgDeploy     bool `json:"org_deploy_enabled"`
	SocketMode    bool `json:"socket_mode_enabled"`
	TokenRotation bool `json:"token_rotation_enabled"`
}

// appAsk contains the choices made for the manifest.
type appAsk struct {
	// Name and description fill the display information, and long is the app directory description, or empty to leave it out.
	name, about, long string
	// experience is Assistant, Agent or Plain.
	experience string
	// address is the request URL written on each command.
	address string
}

// botScopes and botEvents are what every manifest grants and subscribes to; the messaging experience adds to them.
var (
	botScopes = []string{"app_mentions:read", "channels:history", "channels:read", "chat:write", "commands", "files:read", "files:write",
		"groups:history", "groups:read", "im:history", "im:read", "im:write", "mpim:history", "mpim:read", "reactions:read", "users:read",
		emailScope}
	botEvents = []string{"app_mention", "message.channels", "message.groups", "message.im", "message.mpim", "reaction_added",
		"reaction_removed"}
)

// appFor builds the complete app manifest for cfg: display information, the bot user, the messaging view of ask's experience with
// the scopes and events it needs, Socket Mode settings and every slash command the gateway offers on Slack (see manifestFor).
func appFor(ctx context.Context, cfg *config.Config, apps *gateway.Registry, ask appAsk) (appManifest, error) {
	listed, err := manifestFor(ctx, cfg, apps, ask.address)
	if err != nil {
		return appManifest{}, err
	}
	name := strs.Filled(strs.Line(ask.name), appName)
	out := appManifest{Meta: appMeta{Major: 1, Minor: 1}, Left: listed.Left}
	out.Display = appDisplay{Name: strs.Head(name, shortName), About: strs.Head(strs.Filled(strs.Line(ask.about), appAbout), shortAbout),
		Long: ask.long, Background: "#1a1a2e"}
	out.Features.Home = appHome{MessagesTab: true}
	out.Features.Bot = appBot{Name: strs.Head(name, botName), Online: true}
	out.Features.Slashes = listed.Features.Slashes
	scopes, events := slices.Clone(botScopes), slices.Clone(botEvents)
	switch ask.experience {
	case Assistant:
		out.Features.Assistant = &appView{About: "Chat with " + name + " in threads and direct messages."}
		scopes = append(scopes, "assistant:write")
		events = append(events, "assistant_thread_context_changed", "assistant_thread_started")
	case Agent:
		out.Features.Agent = &appAgentView{About: "Chat with " + name + " in Slack Messages."}
		scopes = append(scopes, "assistant:write")
		// Slack sends the channel a person is viewing with agent direct messages only after this subscription is on.
		events = append(events, "app_context_changed", "app_home_opened")
	}
	slices.Sort(scopes)
	slices.Sort(events)
	out.OAuth.Scopes.Bot = scopes
	out.Settings.Events.Bot = events
	out.Settings.Interactivity.Enabled = true
	out.Settings.SocketMode = true
	return out, nil
}
