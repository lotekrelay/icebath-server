package config

const (
	Key = "prompt_cache"
	// How long requests ask the provider to keep a cached prompt: transportconfig.CacheShort, transportconfig.CacheLong, Auto, or Off.
	TTL      = Key + ".ttl"
	KeepWarm = Key + ".keep_warm"
)

// TTL values without a fixed duration.
const (
	Auto = "auto"
	Off  = "off"
)
