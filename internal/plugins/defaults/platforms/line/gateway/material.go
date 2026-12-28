package gateway

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	lineconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/line/config"
)

// material builds the steps that create a LINE bot, with the webhook address its console takes.
func material(_ context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	public := cfg.GetString(lineconfig.PublicURL)
	at := ask.Callback(cfg, gateway.Hook{Public: public, Listen: cfg.GetString(lineconfig.WebhookListen),
		Path: cfg.GetString(lineconfig.WebhookPath), Shared: true})
	reached := ""
	if public == "" {
		reached = "Set Public address in /settings line to your public HTTPS address, without the path. LINE also downloads " +
			"reply files there."
	}
	return gateway.Material{Steps: []string{
		"Create a LINE Official Account at https://entry.line.biz/form/entry/unverified, unless you already have an account.",
		"In the LINE Official Account Manager at https://manager.line.biz, turn on the Messaging API for the account and select a provider. " +
			"This creates its Messaging API channel, and the provider cannot be changed later.",
		"Open the LINE Developers Console at https://developers.line.biz/console/ with the same account, and select the provider and the " +
			"channel.",
		"On the Basic settings tab, copy Channel secret into Channel secret in /settings line.",
		"On the Messaging API tab, issue a long-lived channel access token and copy it into Access token in /settings line.",
		at.Forward(),
		reached,
		"Turn the bot on with /chatapps on " + lineconfig.Name + ".",
		"On the Messaging API tab, choose Edit under Webhook URL, enter " + at.Named() + ", and choose Update. LINE does not accept a " +
			"self-signed certificate at that address. Then choose Verify and turn on Use webhook.",
		"To use the bot in groups, turn on Allow bot to join group chats on the Messaging API tab.",
		"On the Messaging API tab, choose Edit under Auto-reply messages and turn them off, and do the same under Greeting messages. LINE " +
			"otherwise answers people besides the bot.",
		"Add the account as a friend with the QR code on the Messaging API tab, and send it a message.",
	}}, nil
}
