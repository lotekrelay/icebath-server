package config

import (
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath-server/v2/internal/hooks/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: hooksconfig.Key,
		Title:  "NeMo Relay",
		About:  "Plugins that observe and modify agent activity",
		Order:  15,
		Domain: &config.Domain{
			Domain:  Name,
			Service: nemorelayv1connect.NemoRelayServiceName,
			RPCs:    []string{"Status", "Watch", "Switch", "Plugins", "Save"},
			Label:   "NeMo Relay",
		},
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Run your NeMo Relay plugins on every prompt, reply and tool call.",
				Help: "Plugins can read and modify prompts, replies, and tool calls. Enabling installs the runtime first.", Default: false,
				Slash: Name, Free: config.FreeOff},
			{Key: PluginsFile, Title: "Plugins file", About: "Path to your plugins.toml configuration.",
				Help: "Also reads the system NeMo Relay configuration.", Default: Folder + "/" + File,
				Path: &config.Path{Kind: config.PathFile, InProfile: true}, Env: []string{"ICEBATH_NEMO_RELAY_PLUGINS_TOML"}},
			{Key: Off, Title: "Disabled plugins", About: "Plugins to disable for this profile.", Default: []string{},
				Help: "Use component kinds or dynamic plugin IDs. Changes restart NeMo Relay, which remains disabled while it still has a blocked plugin loaded.", Entry: &config.Entry{Noun: "plugin"},
				Free: config.FreeAdd},
			{Key: ScopeTimeout, Title: "Recording timeout", About: "Maximum time to record a step before continuing without it.",
				Default: 10 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: PluginTimeout, Title: "Plugin timeout",
				About:   "Maximum wait for plugins on a tool call or model request before proceeding.",
				Default: 2 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: RotateOnCompaction, Title: "Compaction segments",
				About: "Start a new session segment after compaction.", Default: false, Advanced: true},
			{Key: SegmentLength, Title: "Segment length", About: "Maximum user messages per session segment.", Default: 0,
				Empty: true, Counts: "messages", Least: config.Num(1), Advanced: true},
		},
	}})
}
