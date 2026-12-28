package config

import (
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	transportconfig "github.com/lotekrelay/icebath-server/v2/internal/transport/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Prompt cache",
		About: "How long providers keep the text of a session cached",
		Group: config.GroupModels,
		Order: 55,
		Settings: []config.Setting{
			{Key: TTL, Title: "Cache duration", About: "How long to ask providers to keep a cached prompt.",
				Help:    "Applies where the provider's request format can ask for a duration. Elsewhere the provider decides how long it caches.",
				Default: Auto, Advanced: true, Options: config.Options(
					config.Option{Value: transportconfig.CacheShort, Title: "5 minutes", About: "Or the provider's standard duration"},
					config.Option{Value: transportconfig.CacheLong, Title: "1 hour", About: "Or the provider's extended duration"},
					config.Option{Value: Auto, Title: "Automatic", About: "5 minutes, then 1 hour once a paused chat's cache expires"},
					config.Option{Value: Off, Title: "Off", About: "Ask for no caching, though some providers cache anyway"})},
			{Key: KeepWarm, Title: "Keep cache warm", About: "Refresh a paused chat's cached prompt before the provider drops it.",
				Help: "Each refresh costs less than the cache write it prevents.", Default: true, Advanced: true},
		},
	}})
}
