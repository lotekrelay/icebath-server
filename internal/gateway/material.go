package gateway

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Preparer is implemented by registrants of chat apps with a bot that people create at the app's vendor. It returns what they need there:
// the files to paste or upload, the commands the bot has, and the steps in order.
type Preparer interface {
	// Prepares returns the options for setting up the chat app named app, in the order a client asks for them, and false when the
	// registrant has no material for that app in cfg's profile.
	Prepares(cfg *config.Config, app string) ([]MaterialOption, bool)
	// Prepare builds the material for ask.App in cfg's profile. It does not write any file, and refuses a value it cannot use with
	// *MaterialError.
	Prepare(ctx context.Context, cfg *config.Config, ask MaterialAsk) (Material, error)
}

// MaterialOption is an option for a chat app's setup material, such as the bot's name.
type MaterialOption struct {
	Key, Title, About string
	// Default value, used when none is given
	Default string
	// Allowed values, or none for free text
	Choices []MaterialChoice
	// Allowed prefixes for a given value, empty to allow any text
	Starts []string
	// Fewest and most characters in a given value, each 0 when there is no bound
	Least, Most int
}

// MaterialChoice is a value an option can take.
type MaterialChoice struct {
	Value, Title, About string
}

// MaterialAsk is what a Preparer builds material from.
type MaterialAsk struct {
	// Name of the chat app
	App string
	// Gateway that serves the profile, which knows the commands it offers and where webhooks reach it
	Host *Gateway
	// Value of every option by key, checked and with defaults filled in
	Values map[string]string
	// Folder to save the files in, or "" when they are not saved
	Folder string
}

// Place returns where the file named name is saved, or "" when the files are not saved.
func (a MaterialAsk) Place(name string) string {
	if a.Folder == "" {
		return ""
	}
	return filepath.Join(a.Folder, name)
}

// Material is what people need to create a chat app's bot at its vendor.
type Material struct {
	Files []MaterialFile
	// The bot's commands, and the commands left out of the app's own command list
	Commands []MaterialCommand
	LeftOut  []MaterialLeftOut
	// Steps in order. A blank one is dropped.
	Steps []string
}

// MaterialFile is a file to paste or upload in the vendor's console.
type MaterialFile struct {
	// Name starts with the chat app's name and a hyphen, since the file is saved under it in the profile folder.
	Name, About string
	// Content type, such as application/json
	Type string
	Data []byte
	// Where the file was saved, or "" when it was not
	Path string
}

// MaterialCommand is a command the bot has in the chat app. Name has no leading slash.
type MaterialCommand struct {
	Name, About, Usage string
}

// MaterialLeftOut is a command the chat app's own command list leaves out, and why.
type MaterialLeftOut struct {
	Name, Why string
}

// MaterialReason is why commands are left out of the chat app's own command list, and the names of those commands.
type MaterialReason struct {
	Why   string
	Names []string
}

// Reasons returns the commands left out grouped by why each is, in the order the reasons first come up.
func (m Material) Reasons() []MaterialReason {
	var out []MaterialReason
	for _, left := range m.LeftOut {
		at := slices.IndexFunc(out, func(known MaterialReason) bool { return known.Why == left.Why })
		if at < 0 {
			at, out = len(out), append(out, MaterialReason{Why: left.Why})
		}
		out[at].Names = append(out[at].Names, left.Name)
	}
	return out
}

// Prepared is a chat app's setup material with the options it was built with.
type Prepared struct {
	Material
	Platform Platform
	Options  []MaterialOption
	// Value of every option by key
	Values map[string]string
}

// MaterialFault says why setup material was refused.
type MaterialFault int

const (
	// MaterialUnknown marks a chat app that does not exist or has no material.
	MaterialUnknown MaterialFault = iota
	// MaterialUnfit marks an option or a value the material cannot be made with.
	MaterialUnfit
	// MaterialUnready marks files that cannot be saved at the moment: there are none, or the profile folder is gone.
	MaterialUnready
	// MaterialUnsaved marks files that could not be written.
	MaterialUnsaved
)

// MaterialError is returned when setup material is refused. Why is a sentence for the user who asked.
type MaterialError struct {
	Fault MaterialFault
	Why   string
}

func (e *MaterialError) Error() string { return e.Why }

// Preparation registers one chat app's setup material beside its Platform.
type Preparation struct {
	App string
	// Options returns the options the material takes for cfg, or nil when there are none
	Options func(cfg *config.Config) []MaterialOption
	// Build builds the material
	Build func(ctx context.Context, cfg *config.Config, ask MaterialAsk) (Material, error)
}

// Platforms implements Registrant. The chat app itself is registered as a Platform.
func (Preparation) Platforms(*config.Config) []Platform { return nil }

// Prepares implements Preparer.
func (p Preparation) Prepares(cfg *config.Config, app string) ([]MaterialOption, bool) {
	if app != p.App {
		return nil, false
	}
	if p.Options == nil {
		return nil, true
	}
	return p.Options(cfg), true
}

// Prepare implements Preparer.
func (p Preparation) Prepare(ctx context.Context, cfg *config.Config, ask MaterialAsk) (Material, error) {
	return p.Build(ctx, cfg, ask)
}

// preparer returns the registrant that has setup material for app, with the options it takes, or false when none does.
func (g *Gateway) preparer(cfg *config.Config, app string) (Preparer, []MaterialOption, bool) {
	for _, registrant := range g.Registry.all() {
		if preparer, ok := registrant.(Preparer); ok {
			if options, has := preparer.Prepares(cfg, app); has {
				return preparer, options, true
			}
		}
	}
	return nil, nil, false
}

// HasMaterial reports whether the chat app named app has setup material in cfg's profile.
func (g *Gateway) HasMaterial(cfg *config.Config, app string) bool {
	_, _, ok := g.preparer(cfg, app)
	return ok
}

// Material builds the setup material for the chat app named app in cfg's profile, with values by option key. An option that is left out or
// empty takes its default. With save it writes the files to the profile folder. It refuses with *MaterialError.
func (g *Gateway) Material(ctx context.Context, cfg *config.Config, app string, values map[string]string, save bool) (Prepared, error) {
	platform, ok := g.Platform(cfg, app)
	if !ok {
		return Prepared{}, &MaterialError{MaterialUnknown, fmt.Sprintf("No chat app named %s exists. /chatapps lists them.", strs.Typed(app))}
	}
	preparer, options, ok := g.preparer(cfg, platform.Name)
	if !ok {
		return Prepared{}, &MaterialError{MaterialUnknown, fmt.Sprintf("%s needs nothing from icebath to create its bot. Fill in its "+
			"settings with /settings %s.", platform.Title, gatewayconfig.Platform(platform.Name))}
	}
	used, err := chosen(platform.Title, options, values)
	if err != nil {
		return Prepared{}, err
	}
	ask := MaterialAsk{App: platform.Name, Host: g, Values: used}
	if save {
		if !cfg.Exists(cfg.Profile()) {
			return Prepared{}, &MaterialError{MaterialUnready, "The profile folder is gone, so the setup files were not saved."}
		}
		ask.Folder = cfg.ProfileDir(cfg.Profile())
	}
	made, err := preparer.Prepare(ctx, cfg, ask)
	if err != nil {
		return Prepared{}, err
	}
	// A step that does not apply to the profile is blank.
	made.Steps = slices.DeleteFunc(made.Steps, func(step string) bool { return strings.TrimSpace(step) == "" })
	for i := range made.Files {
		// The name decides which file in the profile folder a save replaces, so it must match the app's own files.
		if name := made.Files[i].Name; name != filepath.Base(name) || strings.ContainsAny(name, `/\:`) ||
			!strings.HasPrefix(name, platform.Name+"-") {
			return Prepared{}, fmt.Errorf("%s named a setup file %s, and the names of its files must start with %s and a hyphen.", platform.Title,
				strs.Typed(name), platform.Name)
		}
	}
	if save {
		if len(made.Files) == 0 {
			return Prepared{}, &MaterialError{MaterialUnready, platform.Title + " has no setup files to save. Follow its setup steps instead."}
		}
		for i := range made.Files {
			file := &made.Files[i]
			file.Path = ask.Place(file.Name)
			if err := fsx.Write(file.Path, file.Data, 0o600); err != nil {
				return Prepared{}, &MaterialError{MaterialUnsaved, "Could not save " + file.Name + ". " + strs.Full(err.Error())}
			}
		}
	}
	return Prepared{Material: made, Platform: platform, Options: options, Values: used}, nil
}

// chosen checks values against options and returns the value of every option by key, defaults filled in.
func chosen(title string, options []MaterialOption, values map[string]string) (map[string]string, error) {
	unfit := func(format string, args ...any) error {
		return &MaterialError{MaterialUnfit, fmt.Sprintf(format, args...)}
	}
	var keys []string
	out := map[string]string{}
	for _, option := range options {
		keys = append(keys, option.Key)
		value := strings.TrimSpace(values[option.Key])
		if value == "" {
			out[option.Key] = option.Default
			continue
		}
		if len(option.Choices) > 0 {
			at := slices.IndexFunc(option.Choices, func(choice MaterialChoice) bool { return strings.EqualFold(choice.Value, value) })
			if at < 0 {
				var known []string
				for _, choice := range option.Choices {
					known = append(known, choice.Value)
				}
				return nil, unfit("%s cannot be %s. Use %s.", option.Title, strs.Typed(value), strs.Or(known))
			}
			value = option.Choices[at].Value
		}
		if len(option.Starts) > 0 && !slices.ContainsFunc(option.Starts, func(start string) bool { return strings.HasPrefix(value, start) }) {
			return nil, unfit("%s must start with %s.", option.Title, strs.Or(option.Starts))
		}
		switch n := utf8.RuneCountInString(value); {
		case n < option.Least:
			return nil, unfit("%s must be at least %d characters, and this one has %d. Write more or leave it out.", option.Title, option.Least, n)
		case option.Most > 0 && n > option.Most:
			return nil, unfit("%s can be at most %d characters, and this one has %d. Shorten it.", option.Title, option.Most, n)
		}
		out[option.Key] = value
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if slices.Contains(keys, key) {
			continue
		}
		if len(keys) == 0 {
			return nil, unfit("%s setup has no options.", title)
		}
		return nil, unfit("%s setup has no option %s. It takes %s.", title, strs.Typed(key), strs.And(keys))
	}
	return out, nil
}

// PublicAddress is the key for the option that PublicOption returns.
const PublicAddress = "public_address"

// PublicOption returns the option for the public address in front of icebath, for a chat app that calls icebath and has no setting that
// holds it.
func PublicOption() MaterialOption {
	return MaterialOption{Key: PublicAddress, Title: "Public address", About: "HTTPS address for the tunnel or proxy in front of icebath, " +
		"such as https://bot.example.com. Leave it empty while icebath has no public address.", Starts: []string{"https://"}}
}

// Hook says where a chat app takes its vendor's requests.
type Hook struct {
	// Public address in front of icebath, or "" when none was given
	Public string
	// Listener address from the app's own setting, "" when the setting is empty, and the path the app takes requests at
	Listen, Path string
	// Shared reports that the app is served on the shared webhook listener while it does not have its own listener. An app that is not
	// shared is reached through the HTTP API.
	Shared bool
}

// Callback says where a chat app's vendor reaches icebath.
type Callback struct {
	// Address is the public address the vendor's console takes, or "" while none is known.
	Address string
	// Local is the address on this computer or its network that takes the forwarded requests, or "" when no listener is known.
	Local string
	// Path is the path the public address ends in.
	Path string
}

// Callback returns where the vendor reaches ask's chat app in cfg's profile. That is the address where its connection takes requests now,
// or otherwise the address that hook gives it once it is turned on.
func (a MaterialAsk) Callback(cfg *config.Config, hook Hook) Callback {
	g, path, held := a.Host, "/"+strings.TrimLeft(strings.TrimSpace(hook.Path), "/"), "/p/"+url.PathEscape(cfg.Profile())
	served := ""
	if link, ok := g.linked(cfg.Profile(), a.App); ok {
		served = g.webhook(link)
	}
	switch listen := strings.TrimSpace(hook.Listen); {
	case served != "":
	case listen != "":
		served = ownAddress(listen, path)
	case !hook.Shared:
		path = held + "/api/platforms/" + a.App + "/events"
	default:
		g.ingress.mu.Lock()
		base := g.ingress.base
		g.ingress.mu.Unlock()
		if base != nil {
			served = prefixOf(base(), cfg.Profile())
		}
		if served != "" {
			served += path
		}
		path = held + path
	}
	out := Callback{Path: path}
	if at, err := url.Parse(served); err == nil && at.Host != "" {
		out.Path = at.EscapedPath()
		if at.Scheme == "https" {
			out.Address = served
		} else {
			out.Local = served
		}
	}
	if public := strings.TrimRight(strings.TrimSpace(hook.Public), "/"); public != "" {
		if out.Address = public; !strings.HasSuffix(public, out.Path) {
			out.Address += out.Path
		}
	}
	return out
}

// Named returns the address for a step to name: the public address, or how to put it together while none is known.
func (c Callback) Named() string {
	if c.Address != "" {
		return c.Address
	}
	return "your public HTTPS address followed by " + c.Path
}

// Forward returns the step that lets the vendor reach icebath from the internet, or "" when icebath takes requests at the public address
// itself.
func (c Callback) Forward() string {
	switch {
	case c.Local != "" && c.Local == c.Address:
		return ""
	case c.Local != "" && c.Address != "":
		return "Forward requests for " + c.Address + " to " + c.Local + " through your tunnel or proxy."
	case c.Local != "":
		return "Forward a public HTTPS address to " + c.Local + " through a tunnel or proxy, and keep the path " + c.Path + "."
	case c.Address != "":
		return ""
	}
	return "Make the icebath server reachable at a public HTTPS address through a tunnel or proxy."
}
