package gateway

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	cloudconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/whatsappcloud/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// materialOptions returns the options for the WhatsApp Business setup material.
func materialOptions(*config.Config) []gateway.MaterialOption {
	return []gateway.MaterialOption{gateway.PublicOption()}
}

// material builds the steps that create a Meta app for WhatsApp Business, with the callback address and the webhook field it takes, and
// the commands icebath publishes to WhatsApp once it connects.
func material(ctx context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	at := ask.Callback(cfg, gateway.Hook{Public: ask.Values[gateway.PublicAddress], Listen: cfg.GetString(cloudconfig.WebhookListen),
		Path: strs.Filled(cfg.GetString(cloudconfig.WebhookPath), cloudconfig.DefaultPath), Shared: true})
	verify := "Choose a long random word as Verification token in /settings whatsapp business."
	if strings.TrimSpace(cfg.GetString(cloudconfig.VerifyToken)) != "" {
		verify = ""
	}
	out := gateway.Material{Steps: []string{
		"Open https://developers.facebook.com/apps, choose Create App, select the use case Connect with customers through WhatsApp, and " +
			"follow the prompts to pick a business portfolio and create the app.",
		"Open Use cases, Customize on the WhatsApp use case, API Setup. Connect a messaging account, choose the From number the bot answers " +
			"at, and copy its Phone number ID into Number ID in /settings whatsapp business. It is not the phone number itself.",
		"In Business Settings at https://business.facebook.com/latest/settings, open System users and add a system user. Assign it full control " +
			"of your app, the WhatsApp account and the messaging account.",
		"Generate a token for that system user and your app, with the permissions business_management, whatsapp_business_management and " +
			"whatsapp_business_messaging, and copy it into Access token in /settings whatsapp business. The token stops working when it " +
			"expires, which you choose there. A token from the API Setup page expires quickly.",
		"In the app at https://developers.facebook.com/apps, open App settings, Basic, and copy App secret into App secret in /settings " +
			"whatsapp business.",
		verify,
		at.Forward(),
		"Turn it on with /chatapps on " + cloudconfig.Name + ". Meta checks the address in the next step, so icebath must be running.",
		"In the app, open Use cases, Customize on the WhatsApp use case, Configuration. An app without use cases has it under WhatsApp, " +
			"Configuration. Set Callback URL to " + at.Named() + " and Verify token to the Verification token in /settings whatsapp business, " +
			"and save. Meta does not accept a self-signed certificate at that address.",
		"On the same page, subscribe to the webhook field messages.",
		"While you use a test number from Meta, add your own phone as a To number on the API Setup page.",
		"Switch the app to Live mode for daily use, since Meta does not send every webhook to an app in development.",
	}}
	commands := ask.Host.Menu(ctx, cfg, cloudconfig.Name)
	usages := map[string]string{}
	for _, command := range commands {
		usages[strings.TrimPrefix(strings.TrimSpace(command.Name), "/")] = strs.Line(command.Usage)
	}
	listed, left := offered(commands)
	for _, one := range listed {
		out.Commands = append(out.Commands, gateway.MaterialCommand{Name: one.Name, About: one.About, Usage: usages[one.Name]})
	}
	for _, name := range left {
		out.LeftOut = append(out.LeftOut, gateway.MaterialLeftOut{Name: name, Why: "WhatsApp lists at most 30 commands per number, each " +
			"with at most 32 characters and no spaces. It runs when typed."})
	}
	return out, nil
}
