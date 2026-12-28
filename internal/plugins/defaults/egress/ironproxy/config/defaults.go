package config

import (
	"slices"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	terminalconfig "github.com/lotekrelay/icebath-server/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
)

// Register adds the key proxy settings to cfg. stores are the secret stores a profile can take the injected keys from.
func Register(cfg *config.Config, stores *secrets.Registry) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Key proxy",
		About: "Keeps your API keys out of Docker sandboxes",
		Into:  terminalconfig.Key,
		Domain: &config.Domain{
			Domain:  "egress",
			Service: egressv1connect.EgressServiceName,
			RPCs:    []string{"Status", "Turn", "Reload"},
			Label:   "Key proxy",
		},
		Settings: []config.Setting{
			{Key: Enabled, Title: "Hide keys", About: "Route sandbox traffic through a proxy that injects your API keys.",
				Help: "Keeps real keys outside Docker sandboxes. Enabling sets up the proxy first.", Default: false},
			{Key: Enforce, Title: "Required", About: "Block Docker sandbox startup until the proxy is ready.",
				Help: "Disable to allow startup without the proxy, with a warning.", Default: true},
			{Key: Source, Title: "Source", About: "Where the proxy gets API keys to inject.", Default: FromEnv,
				Help: "Set a secret store up and turn it on before choosing it.",
				OptionsOf: func(values *config.Config) []config.Option {
					options := []config.Option{{Value: FromEnv, Title: "Environment", About: "Local environment variables"}}
					for _, store := range stores.Host().Ordered(values) {
						options = append(options, config.Option{Value: store.Spec().Name, Title: store.Spec().Label, About: "Secret store"})
					}
					return options
				}},
			{Key: Fallback, Title: "Fallback", About: "Fall back to environment keys when the secret store is off or missing a key.",
				Help: "Applies only when Source is a secret store.", Default: false},
			{Key: AutoInstall, Title: "Autoinstall", About: "Download the proxy program when it is missing.", Default: true},
			{Key: TunnelPort, Title: "Port", About: "Local proxy port.",
				Help: "Plain HTTP uses the next port and the management API the one after. Changes apply after /egress setup.", Default: DefaultTunnelPort, Counts: config.Plain,
				Least: config.Num(1), Most: config.Num(65533), Advanced: true},
			{Key: ExtraHosts, Title: "Sites", About: "Additional hosts sandboxes can access through the proxy.",
				Help: "Changes apply after /egress setup.", Default: []string{}, Entry: &config.Entry{Noun: "site"}, Advanced: true},
			{Key: DenyCIDRs, Title: "Blocked networks", About: "Network ranges blocked by the proxy.",
				Default: slices.Clone(DefaultDeny()), Help: "Changes apply after /egress setup.",
				Entry: &config.Entry{Noun: "network range"}, Advanced: true},
		},
	}})
}
