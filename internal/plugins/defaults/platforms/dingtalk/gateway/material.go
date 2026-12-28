package gateway

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	dingconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/dingtalk/config"
)

// cardField is the card template text field that a streamed reply fills.
const cardField = "content"

// material builds the steps that create a DingTalk robot, with the card template that streams its replies.
func material(_ context.Context, _ *config.Config, _ gateway.MaterialAsk) (gateway.Material, error) {
	return gateway.Material{Steps: []string{
		"Open the DingTalk developer console at https://open-dev.dingtalk.com. Under App development, DingTalk apps, choose Create app, and " +
			"enter a name and a description. Your account needs developer rights in your organization.",
		"Under Basic information, Credentials and basic information, copy the client ID and the client secret into Client ID and Client secret " +
			"in /settings dingtalk.",
		"Under App capabilities, Add app capability, add the robot. Fill in its name, icon, descriptions and preview picture, choose Stream " +
			"mode as the way it receives messages, and publish it. Stream mode works without a public address.",
		"Under permission management, apply for the permission to send messages as a robot inside the organization.",
		"To stream replies, apply for the permissions Card.Streaming.Write and Card.Instance.Write too. Then open the card platform at " +
			"https://open-dev.dingtalk.com/fe/card and create a template with the type message card, the scene AI card and your app as its " +
			"linked app.",
		"In the template, turn on streaming for the Markdown component, bind it to a variable named " + cardField + ", save the template and " +
			"publish it. Copy its template ID into Card template in /settings dingtalk.",
		"Under App release, Version management and release, create a version with the robot in it, choose who can see the app, save it, and " +
			"publish it.",
		"Turn the robot on with /chatapps on " + dingconfig.Name + ".",
	}}, nil
}
