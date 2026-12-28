package gateway

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	chatconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/googlechat/config"
)

// optionEvents is the key for the option that chooses how Google Chat delivers messages.
const optionEvents = "events"

// Values of optionEvents.
const (
	eventsPubSub = "pubsub"
	eventsHTTP   = "http"
)

// materialOptions returns the options for the Google Chat setup material.
func materialOptions(cfg *config.Config) []gateway.MaterialOption {
	events := eventsPubSub
	if strings.TrimSpace(cfg.GetString(chatconfig.Subscription)) == "" && strings.TrimSpace(cfg.GetString(chatconfig.EventsAudience)) != "" {
		events = eventsHTTP
	}
	return []gateway.MaterialOption{
		{Key: optionEvents, Title: "Events", About: "How Google Chat delivers messages to icebath.", Default: events,
			Choices: []gateway.MaterialChoice{
				{Value: eventsPubSub, Title: "Pub/Sub", About: "Through a Pub/Sub subscription, with no public address"},
				{Value: eventsHTTP, Title: "HTTP", About: "To a public HTTPS address"},
			}},
		gateway.PublicOption(),
	}
}

// material builds the steps that create a Google Chat app, for the way events reach it that the options choose.
func material(_ context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	account := "Under IAM & Admin, Service Accounts, create a service account and add a JSON key to it, and paste the key into Service " +
		"account in /settings google chat."
	console := "https://console.cloud.google.com/apis/api/chat.googleapis.com/hangouts-chat"
	app := "Open the Google Chat API's Configuration page at " + console + ", and fill in App name, Avatar URL and Description."
	features := "On that page, turn on Enable interactive features, and select Join spaces and group conversations under Functionality."
	visible := "Under Visibility, add the people or Google Groups in your organization who may use the app by email address, and save."
	files := "To let people send files from the agent, open Google Auth platform in the console, set up the consent screen, and add the scope " +
		userScope + " under Data Access. Then under Clients, create an OAuth client with the type Desktop app, and copy it into OAuth client ID " +
		"and OAuth client secret in /settings google chat. Each person then sends /setup-files start to the app in a direct message."
	turn := "Turn the app on with /chatapps on " + chatconfig.Name + "."
	open := "In Google Chat, choose New chat, type the app's name, and send it a message, or add the app to a space."
	if ask.Values[optionEvents] == eventsHTTP {
		at := ask.Callback(cfg, gateway.Hook{Public: ask.Values[gateway.PublicAddress], Listen: cfg.GetString(chatconfig.EventsListen),
			Path: cfg.GetString(chatconfig.EventsPath), Shared: true})
		return gateway.Material{Steps: []string{
			"Open https://console.cloud.google.com with a Google Workspace account, pick or create a project, and enable the Google Chat API.",
			account,
			at.Forward(),
			app,
			features,
			"Under Connection settings, select HTTP endpoint URL and enter " + at.Named() + ". If the page asks for an Authentication Audience, " +
				"select HTTP endpoint URL there too.",
			"Set Event audience in /settings google chat to the same address, and leave Subscription empty.",
			"Under Connection settings, copy the service account email into Event signer in /settings google chat. An app that is not a Google " +
				"Workspace add-on lacks that email, so leave Event signer at " + chatconfig.DefaultSigner + " for it.",
			visible,
			turn,
			open,
			files,
		}}, nil
	}
	return gateway.Material{Steps: []string{
		"Open https://console.cloud.google.com with a Google Workspace account, pick or create a project with billing turned on, and enable " +
			"the Google Chat API and the Cloud Pub/Sub API.",
		account,
		"Create a Pub/Sub topic, and a subscription on it with the delivery type Pull.",
		"Give the service account the Pub/Sub Subscriber role on the subscription.",
		"Set Subscription in /settings google chat to the full name, projects/<project>/subscriptions/<name>.",
		app,
		features,
		"Under Connection settings, select Cloud Pub/Sub and enter the topic's full name, projects/<project>/topics/<name>.",
		visible,
		"Under Connection settings, copy the service account email, and give that account the Pub/Sub Publisher role on the topic. An app " +
			"that is not a Google Workspace add-on lacks that email, so give the role to chat-api-push@system.gserviceaccount.com for it.",
		turn,
		open,
		files,
	}}, nil
}
