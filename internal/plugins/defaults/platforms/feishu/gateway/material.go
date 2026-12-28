package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/access/config"
	feishuconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/feishu/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// permissionsFile is the file name for the list of the app's permissions.
const permissionsFile = feishuconfig.Name + "-permissions.json"

// everyMessage is the permission to receive every message in the bot's groups.
const everyMessage = "im:message.group_msg"

// permissions returns what the app needs permission for: what every bot does, and what the features cfg turns on do.
func permissions(cfg *config.Config) []string {
	out := []string{"contact:contact.base:readonly", "contact:user.base:readonly", "im:chat.members:read", "im:chat:read",
		"im:message.group_at_msg.include_bot:readonly", "im:message.group_at_msg:readonly", "im:message.p2p_msg:readonly",
		"im:message.reactions:read", "im:message.reactions:write_only", "im:message:readonly", "im:message:send_as_bot", "im:resource"}
	if !cfg.GetBool(accessconfig.Of(feishuconfig.Key, accessconfig.RequireMention)) ||
		len(cfg.GetStringSlice(accessconfig.Of(feishuconfig.Key, accessconfig.FreeChats))) > 0 {
		out = append(out, everyMessage)
	}
	if cfg.GetBool(feishuconfig.Comments) {
		out = append(out, "docs:document.comment:create", "docs:document.comment:delete", "docs:document.comment:read",
			"docs:document.comment:update", "docs:document.comment:write_only", "docx:document:readonly", "drive:drive.metadata:readonly",
			"wiki:node:read")
	}
	slices.Sort(out)
	return out
}

// permissionsOf returns granted, sorted scope names, the way the developer console imports the permissions an app has as itself.
func permissionsOf(granted []string) ([]byte, error) {
	var out struct {
		Scopes struct {
			Tenant []string `json:"tenant"`
			User   []string `json:"user"`
		} `json:"scopes"`
	}
	out.Scopes.Tenant, out.Scopes.User = granted, []string{}
	written, err := json.MarshalIndent(out, "", "  ")
	return append(written, '\n'), err
}

// materialOptions returns the options for the Feishu setup material. Only a bot that takes webhooks needs a public address.
func materialOptions(cfg *config.Config) []gateway.MaterialOption {
	if cfg.GetString(feishuconfig.Connection) != feishuconfig.Webhook {
		return nil
	}
	return []gateway.MaterialOption{gateway.PublicOption()}
}

// material builds the steps that create a Feishu or Lark app and the list of the permissions it needs, with the events it subscribes to
// and, for a bot that takes webhooks, the request address.
func material(_ context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	events := []string{eventMessage, eventRecalled, eventReacted, eventCleared}
	if cfg.GetBool(feishuconfig.Comments) {
		events = append(events, eventComment)
	}
	granted := permissions(cfg)
	listed, err := permissionsOf(granted)
	if err != nil {
		return gateway.Material{}, errors.New("Could not write the Feishu permissions. Try again.")
	}
	console := strings.TrimRight(strings.TrimSpace(cfg.GetString(feishuconfig.Domain)), "/") + "/app"
	create := "Open the developer console at " + console + ", choose Create Custom App, and give the app a name, a description and an icon."
	if !strings.HasPrefix(console, feishuconfig.LarkDomain) {
		create += " For Lark, first set Address in /settings feishu to " + feishuconfig.LarkDomain + "."
	}
	allow := "Under Development Configuration, Permissions & Scopes, open the batch import, paste the contents of " +
		strs.Filled(ask.Place(permissionsFile), permissionsFile) + ", and apply for the permissions."
	if !slices.Contains(granted, everyMessage) {
		allow += " To let the bot read earlier messages in a group, add " + everyMessage + " too. Feishu then sends it every message in its " +
			"groups."
	}
	out := gateway.Material{
		Files: []gateway.MaterialFile{{Name: permissionsFile, About: "App permissions to import in the developer console.",
			Type: "application/json", Data: listed}},
		Steps: []string{
			create,
			"Under Basic Info, Credentials & Basic Info, copy App ID and App Secret into App ID and App secret in /settings feishu.",
			"Under Features, Add Features, add Bot.",
			allow,
		}}
	turn := "Turn the bot on with /chatapps on " + feishuconfig.Name + "."
	const page = "Under Development Configuration, Events & Callbacks, "
	if cfg.GetString(feishuconfig.Connection) == feishuconfig.Webhook {
		at := ask.Callback(cfg, gateway.Hook{Public: ask.Values[gateway.PublicAddress], Listen: cfg.GetString(feishuconfig.WebhookListen),
			Path: cfg.GetString(feishuconfig.WebhookPath)})
		out.Steps = append(out.Steps,
			page+"open the Encryption Strategy tab, and copy Encrypt Key and Verification Token into Encryption key and Verification token "+
				"in /settings feishu. icebath needs at least one of them, and every app has a Verification Token.",
			at.Forward(),
			turn+" Feishu checks the address in the next step, so icebath must be running.",
			page+"open the Event Configuration tab, edit Subscription mode, choose to send notifications to the developer's server, enter "+
				at.Named()+", and save. Do the same on the Callback Configuration tab.")
	} else {
		out.Steps = append(out.Steps, turn+" Feishu saves the next step only while the bot is connected, so icebath must be running.",
			page+"open the Event Configuration tab, edit Subscription mode, choose the persistent connection, and save. Do the same on the "+
				"Callback Configuration tab.")
	}
	out.Steps = append(out.Steps, "On the Event Configuration tab, add the events "+strs.And(events)+".",
		"On the Callback Configuration tab, add the callback "+eventPressed+", which buttons need.")
	if cfg.GetBool(feishuconfig.Meetings) {
		out.Steps = append(out.Steps, "For Meeting invitations, add the event "+eventMeeting+" too, if the console offers it.")
	}
	out.Steps = append(out.Steps, "Under App Versions, Version Management & Release, create a version, choose who can use the app, save it, and "+
		"submit it for release. The permissions and events take effect once an organization admin approves the version.")
	if cfg.GetBool(feishuconfig.Comments) {
		out.Steps = append(out.Steps, "For Document comments, share each document with the bot, since it answers only in documents it can open.")
	}
	return out, nil
}
