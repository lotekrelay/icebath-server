package config

const (
	Key = "widgets"
	// Weather widget settings: enable flag, default location, IP geolocation toggle, unit system, refresh interval, and optional paid API key.
	Weather      = Key + ".weather"
	WeatherOn    = Weather + ".enabled"
	Place        = Weather + ".place"
	Locate       = Weather + ".locate"
	Units        = Weather + ".units"
	WeatherEvery = Weather + ".refresh"
	WeatherKey   = Weather + ".api_key"
	// Ticker widget settings: enable flag, default symbols, priority-ordered sources, refresh interval, and per-source flags/keys (SourceOn, SourceKey).
	Ticker      = Key + ".ticker"
	TickerOn    = Ticker + ".enabled"
	Symbols     = Ticker + ".symbols"
	Sources     = Ticker + ".sources"
	TickerEvery = Ticker + ".refresh"
	// Pet widget settings: the default pet for /pet, the catalog to install pets from, and how /hatch draws a new pet.
	Pet          = Key + ".pet"
	PetName      = Pet + ".name"
	PetIndex     = Pet + ".index"
	Hatch        = Pet + ".hatch"
	HatchService = Hatch + ".service"
	HatchStyle   = Hatch + ".style"
	HatchLooks   = Hatch + ".looks"
	HatchLooking = Hatch + ".looking"
)

// MostLooks is the maximum number of initial look candidates per hatch.
const MostLooks = 4

// Units values.
const (
	Metric   = "metric"
	Imperial = "imperial"
)

// SourceOn returns the opt-in setting key for a ticker source with terms that prohibit automation (e.g. widgets.ticker.yahoo).
func SourceOn(name string) string { return Ticker + "." + name }

// SourceKey returns the API key setting for a ticker source (e.g. widgets.ticker.finnhub_key).
func SourceKey(name string) string { return Ticker + "." + name + "_key" }
