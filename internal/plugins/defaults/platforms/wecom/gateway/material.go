package gateway

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	wecomconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/wecom/config"
)

// materialOptions returns the options for the WeCom app's setup material.
func materialOptions(*config.Config) []gateway.MaterialOption {
	return []gateway.MaterialOption{gateway.PublicOption()}
}

// material builds the steps that create a WeCom app, with the callback address it takes. The WeCom bot does not need these steps, since
// scanning its code creates it.
func material(_ context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
	at := ask.Callback(cfg, gateway.Hook{Public: ask.Values[gateway.PublicAddress], Listen: cfg.GetString(wecomconfig.Listen),
		Path: cfg.GetString(wecomconfig.Path)})
	return gateway.Material{Steps: []string{
		"Open the WeCom admin console at https://work.weixin.qq.com as an admin, and copy the organization ID under My company, Company " +
			"information, into Organization ID in /settings wecom app.",
		"Under App management, Apps, Self-built, create an app and choose who can see it. Only those people can use it. Copy the agent ID and " +
			"the secret from its page into Agent ID and App secret in /settings wecom app.",
		"Make up a token of at most 32 letters and digits and a key of exactly 43 letters and digits, and enter them as Token and " +
			"Encryption key in /settings wecom app.",
		at.Forward(),
		"Turn it on with /chatapps on " + wecomconfig.CallbackName + ". WeCom checks the address in the next step, so icebath must be running.",
		"On the app's page, open Receive messages and set up receiving through the API. Set URL to " + at.Named() + ", Token to the same token " +
			"and EncodingAESKey to the same key, and save. Leave the message format at XML.",
		"On the app's page, add the icebath server's public IP address under trusted IP addresses. WeCom refuses every call from another " +
			"address, and a change takes a minute.",
		"More apps under Additional apps in /settings wecom app use the same URL, each with its own token and key.",
	}}, nil
}
