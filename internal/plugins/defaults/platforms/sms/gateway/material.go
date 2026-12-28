package gateway

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	smsconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/sms/config"
)

// material builds the steps that connect a Twilio number, with the webhook address its page takes.
func material(_ context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	at := ask.Callback(cfg, gateway.Hook{Listen: cfg.GetString(smsconfig.WebhookListen), Path: cfg.GetString(smsconfig.WebhookPath),
		Shared: true})
	signed := "Set Webhook in /settings sms to the same address. Twilio signs the exact address, so the two must match."
	// Webhook is the full address that Twilio calls.
	if public := strings.TrimSpace(cfg.GetString(smsconfig.WebhookURL)); public != "" {
		at.Address, signed = public, ""
	}
	return gateway.Material{Steps: []string{
		"Open https://console.twilio.com and copy Account SID and Auth Token into Account and Token in /settings sms.",
		"Get a phone number that can send and receive text messages, and enter it with + and the country code in Number in /settings sms. " +
			"To text people in the United States from a local number there, first register it for A2P 10DLC in the Twilio console.",
		at.Forward(),
		signed,
		"Turn it on with /chatapps on " + smsconfig.Name + ".",
		"In the Twilio console, open your phone numbers and choose the number. In its Messaging section, set A message comes in to Webhook, " +
			"enter " + at.Named() + ", select HTTP POST, and save. Twilio does not accept a self-signed certificate at that address.",
		"If the number is in a Messaging Service, open the service's Integration section and keep Defer to sender's webhook selected. Twilio " +
			"otherwise sends messages to the address in the service settings.",
	}}, nil
}
