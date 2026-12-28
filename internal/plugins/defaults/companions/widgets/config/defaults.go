package config

import (
	"slices"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/generation"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/feeds"
	"github.com/lotekrelay/icebath-server/v2/pkg/pet"
)

// WeatherFloor is the minimum refresh interval for weather; two requests per refresh stay well under Open-Meteo's 600/min and 10,000/day limits.
const WeatherFloor = 5 * time.Minute

// Styles lists the hatching styles offered in settings and by /hatch.
var Styles = []config.Option{
	{Value: "auto", Title: "Game sprite", About: "Crisp pixel art with a dark outline, like petdex pets"},
	{Value: "pixel", Title: "Pixel art", About: "Square pixels and a small palette"},
	{Value: "plush", Title: "Plush toy", About: "A soft stuffed toy"},
	{Value: "clay", Title: "Clay", About: "A soft clay figure"},
	{Value: "sticker", Title: "Sticker", About: "A glossy die-cut sticker"},
	{Value: "flat-vector", Title: "Flat mascot", About: "Flat shapes like a logo mascot"},
	{Value: "3d-toy", Title: "Toy", About: "A glossy toy figure"},
	{Value: "painterly", Title: "Painted", About: "Soft brush strokes"},
}

// sources returns the ticker price sources in default priority order.
func sources() []config.Option {
	var out []config.Option
	for _, source := range feeds.Sources {
		out = append(out, config.Option{Value: source.Name, Title: source.Title, About: source.About})
	}
	return out
}

// sourceNames returns ticker source names in default priority order.
func sourceNames() []string {
	var out []string
	for _, source := range feeds.Sources {
		out = append(out, source.Name)
	}
	return out
}

// keyVariable returns the environment variable an API key for the named source falls back to, and "" for a source without one.
func keyVariable(source string) string {
	switch source {
	case feeds.SourceTwelveData:
		return "TWELVE_DATA_API_KEY"
	case feeds.SourceFinnhub:
		return "FINNHUB_API_KEY"
	case feeds.SourceAlphaVantage:
		return "ALPHA_VANTAGE_API_KEY"
	}
	return ""
}

// perSource builds per-source API key settings and opt-in toggles for restricted sources.
func perSource() []config.Setting {
	var out []config.Setting
	for _, source := range feeds.Sources {
		switch {
		case source.KeyAt != "":
			out = append(out, config.Setting{Key: SourceKey(source.Name), Title: source.Title + " key", Secret: true, Default: "",
				About: "Your API key for " + source.Title + ", used for stock prices.", Empty: true,
				Help: "Free at " + source.KeyAt + `. Terms: "` + source.Terms.Quoted + `".`,
				Env:  []string{keyVariable(source.Name)}})
		case !source.Terms.Allowed:
			out = append(out, config.Setting{Key: SourceOn(source.Name), Title: source.Title, Default: false, Advanced: true,
				About: "Query " + source.Title + " despite terms prohibiting automated collection.",
				Help:  `Terms: "` + source.Terms.Quoted + `".`,
				Consent: source.Title + ` terms prohibit automated access ("` + source.Terms.Quoted + `", ` + source.Terms.At + "). Query " +
					source.Title + " anyway?"})
		}
	}
	return out
}

// companion builds the pet widget's settings: the pet shown, the catalog, and how a new pet is hatched. installed lists the installed pets,
// and services holds the image services that can draw a hatch.
func companion(services *generation.Generation, installed func() []config.Option) []config.Setting {
	return []config.Setting{
		{Key: PetName, Title: "Pet", About: "Pet that /pet shows when you leave out the name.",
			Help:    "Leave it blank to show the only installed pet. /pets install adds a pet from the index, and /hatch draws your own.",
			Default: "", Empty: true, Zero: "Only installed pet", Names: installed, Respells: true},
		{Key: PetIndex, Title: "Pet index", About: "Pet catalog URL.",
			Help: "Downloads are restricted to the catalog's host.", Default: pet.Index, Starts: []string{"https://", "http://"},
			Advanced: true},
		{Key: HatchService, Title: "Hatch image service", About: "Image generation service that /hatch draws new pets with.",
			Help:    "It must accept a reference image. Leave empty to use the /images service.",
			Default: "", Empty: true,
			OptionsOf: func(values *config.Config) []config.Option {
				var out []config.Option
				for _, service := range services.Making(values, generation.Image) {
					out = append(out, config.Option{Value: service.Name, Title: service.Title, About: service.About(generation.Image)})
				}
				return out
			}},
		{Key: HatchStyle, Title: "Hatch style", About: "Default style for new pets.", Default: "auto", Options: config.Options(Styles...)},
		{Key: HatchLooks, Title: "Hatch first looks", About: "How many designs to choose from before drawing the pet's movements.",
			Help: "The image service charges for one image per design.", Default: 1, Counts: "looks",
			Least: config.Num(1), Most: config.Num(MostLooks)},
		{Key: HatchLooking, Title: "Hatch looking poses", About: "Draw the 16 looking poses on a new pet's sprite sheet.",
			Help: "Generates one extra image. Failed attempts can bring the total to three for these poses.", Default: false},
	}
}

// Register declares the Widgets section: the weather, ticker and pet widgets' settings. services holds the image services that can draw a
// hatch, and installed lists the installed pets the pet widget can show.
func Register(cfg *config.Config, services *generation.Generation, installed func() []config.Option) {
	settings := []config.Setting{
		{Key: WeatherOn, Title: "Weather", About: "Fetch weather from Open-Meteo for the weather widget.",
			Help: "Sends the location to Open-Meteo. Free access is for non-commercial use; other uses require a paid key. Open the widget with /weather.", Default: false},
		{Key: Place, Title: "Weather location", About: "Default location for /weather.", Default: "",
			Empty: true},
		{Key: Locate, Title: "IP location", About: "Use ipwho.is to estimate your location when none is set.",
			Help: "Shares your public IP address with ipwho.is.", Default: false, Advanced: true},
		{Key: Units, Title: "Weather units", About: "Temperature and wind speed units.", Default: Metric,
			Options: config.Options(
				config.Option{Value: Metric, Title: "Metric", About: "Celsius and kilometers per hour"},
				config.Option{Value: Imperial, Title: "Imperial", About: "Fahrenheit and miles per hour"},
			)},
		{Key: WeatherEvery, Title: "Weather refresh", About: "How long fetched weather is reused before it is fetched again.",
			Help:    "Minimum 5 minutes to stay within the free service's request allowance.",
			Default: 15 * time.Minute, Unit: time.Minute, Min: config.Bound(WeatherFloor), Advanced: true},
		{Key: WeatherKey, Title: "Open-Meteo key", About: "Paid Open-Meteo API key.",
			Help:  "Plans: https://open-meteo.com/en/pricing. With a key, requests use customer-api.open-meteo.com.",
			Empty: true, Default: "", Secret: true, Env: []string{"OPEN_METEO_API_KEY"}, Advanced: true},
		{Key: TickerOn, Title: "Ticker", About: "Fetch prices for the ticker widget.",
			Help: "Crypto pairs use Coinbase without a key. Stocks require a free Twelve Data, Finnhub, or Alpha Vantage key. Open the widget with /ticker.", Default: false},
		{Key: Symbols, Title: "Ticker symbols", About: "Default symbols for /ticker.",
			Default: []string{}, Empty: true},
		{Key: Sources, Title: "Ticker sources", About: "Price sources in priority order.",
			Help:    "Skips sources missing a required key and sources that prohibit automation unless explicitly enabled below.",
			Default: sourceNames(), Ordered: true, Options: sources},
		{Key: TickerEvery, Title: "Ticker refresh", About: "How long fetched prices are reused before they are fetched again.",
			Help:    "Refreshes less often when needed to stay within a source's free allowance.",
			Default: time.Minute, Min: config.Bound(15 * time.Second), Advanced: true},
	}
	cfg.Register(config.Sections{{
		Key:      Key,
		Title:    "Widgets",
		About:    "Weather, price ticker and pet",
		Group:    config.GroupApp,
		Order:    32,
		Settings: slices.Concat(settings, perSource(), companion(services, installed)),
	}})
}
