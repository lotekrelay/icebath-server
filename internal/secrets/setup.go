package secrets

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	secretsconfig "github.com/lotekrelay/icebath-server/v2/internal/secrets/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// TokenField is the key for a store's token among its setup values. Every other value uses its setting's key.
const TokenField = "token"

// Refusal says why a store did not sign in, load or list something.
type Refusal struct {
	// Text is what went wrong, in a sentence
	Text string
	Kind Failure
	// Remedy is what to do about it. When it is empty, the store's hint for Kind applies
	Remedy string
}

// Said returns what went wrong and what to do about it, or an empty string when r is nil.
func (r *Refusal) Said() string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(strs.Sentence(r.Text) + " " + r.Remedy)
}

// Verdict is what a store found when it signed in.
type Verdict struct {
	// Skipped is why the check did not run, or empty when it ran
	Skipped string
	// Identity is who the store signed in as, or empty when it does not say
	Identity string
	// Note says in a sentence what the token reaches, or is empty
	Note string
	// Warnings are doubts about the token that did not stop the sign-in
	Warnings []string
	// Refusal is why the store did not sign in, or nil when it did
	Refusal *Refusal
	// Remedy is what to do when the check did not run, or although the store signed in, such as giving the token access to the chosen
	// project
	Remedy string
}

// Verifier is implemented by stores that can tell whether a token works.
type Verifier interface {
	// Verify signs in the way Fetch does and never loads a secret. With a token it signs in with that token, and installs the program the
	// store needs when it is missing. With an empty token it signs in with the saved token or with the program's own sign-in, and installs
	// nothing.
	Verify(ctx context.Context, fetch Fetch, token string) Verdict
}

// Ask is one thing a store is set up with.
type Ask struct {
	// Key is TokenField for the store's token, and the setting key for anything else
	Key string
	// Title and About describe the field. When they are empty, the setting's own title and About apply, and a token's About is the store's
	// TokenHelp.
	Title, About string
	// Need marks a field the store cannot be set up without
	Need bool
}

// Choice is a value a store offers for a setup field.
type Choice struct {
	Value, Title, About string
	// Current marks the choice in use with the values given
	Current bool
	// Typed marks a choice with a value that the user enters, such as the URL for a server they run
	Typed bool
}

// Offer is what a store can say about the values of one setup field.
type Offer struct {
	Choices []Choice
	// Note says something about the choices, such as why there are none yet
	Note string
	// Refusal is why the choices could not be listed, or nil
	Refusal *Refusal
}

// Field is one field in a store's setup form.
type Field struct {
	Ask
	Offer
	// Secret marks a value that is never shown, and Advanced a field changed rarely
	Secret, Advanced bool
	// Value is the given value, or the saved value as written when none is given. A secret leaves it empty.
	Value string
	// Set reports whether the field has a value
	Set bool
}

// Settled is what a store found when it checked the values of its setup, and what to save for them.
type Settled struct {
	// Refusal is why the store refused the values, or nil. Nothing is saved then.
	Refusal *Refusal
	// Token is the new token to save, or empty to keep the saved token. TokenEnv is the variable to save it in, as written, or empty to use
	// the variable in settings
	Token, TokenEnv string
	// EnvToken reports that the store signed in with the token already in the environment
	EnvToken bool
	// Identity is who the store signed in as, or empty when it does not say
	Identity string
	// Settings are the settings to save beside turning the store on
	Settings []Saved
	// Loaded is what the check loaded, or nil when the check loaded nothing
	Loaded   map[string]string
	Warnings []string
}

// Settler is implemented by stores that need more than being turned on.
type Settler interface {
	// Asks returns the fields the store is set up with, in the order a client asks for them.
	Asks() []Ask
	// Offer returns what the store can say about its setup fields, by field key. values are what the user entered, and Offer uses them
	// instead of the saved values. It saves nothing, and refuses a value it cannot use with *Unusable.
	Offer(ctx context.Context, fetch Fetch, values map[string]string) (map[string]Offer, error)
	// Settle checks values by signing in or loading with them instead of the saved values, and says what to save. It saves nothing.
	Settle(ctx context.Context, fetch Fetch, values map[string]string) (Settled, error)
}

// Picking is implemented by stores that own picker kinds. ConfigService.Options lists the choices in those kinds for the settings that name
// them.
type Picking interface {
	Pickers() []config.Picker
}

// Clearer is implemented by stores that keep loaded secrets in a profile folder, which a token change makes stale.
type Clearer interface {
	Clear(dir string)
}

// Unusable is the error for a setup value a store cannot use.
type Unusable struct{ Text string }

func (e *Unusable) Error() string { return e.Text }

// Chosen returns the value of the setting at key that a setup uses: the one in values, or else the saved one as written.
func Chosen(cfg *config.Config, values map[string]string, key string) string {
	if value, given := values[key]; given {
		return strings.TrimSpace(value)
	}
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// Pickers returns the pickers from every registered store that owns some.
func (h *Secrets) Pickers() []config.Picker {
	var all []config.Picker
	for _, source := range h.Registry.Sources() {
		if picking, ok := source.(Picking); ok {
			all = append(all, picking.Pickers()...)
		}
	}
	return all
}

// Known returns the store named name, or an error that lists the available stores.
func (h *Secrets) Known(cfg *config.Config, name string) (Source, error) {
	if source, ok := h.Source(cfg, name); ok {
		return source, nil
	}
	return nil, fmt.Errorf("icebath has no secret store named %s. Available stores: %s.", name, h.names(cfg))
}

// input returns what a store reads for a check or a setup: the profile's plain config and its environment without secret stores.
func (h *Secrets) input(cfg *config.Config) Fetch {
	plain := cfg.Plain()
	return Fetch{Config: plain, Env: h.unscoped(plain, gaps(plain)), Fresh: true}
}

// clearHeld drops the secrets source keeps in cfg's profile folder and its cached sign-in checks.
func clearHeld(cfg *config.Config, source Source) {
	if clearer, ok := source.(Clearer); ok {
		clearer.Clear(cfg.ProfileDir(cfg.Profile()))
	}
	forget(source)
}

// Check signs in to the store named name with its saved token, or with its program's own sign-in, and changes nothing. It does not check a
// store that is off.
func (h *Secrets) Check(ctx context.Context, cfg *config.Config, name string) (Verdict, error) {
	source, err := h.Known(cfg, name)
	if err != nil {
		return Verdict{}, err
	}
	spec := source.Spec()
	verifier, ok := source.(Verifier)
	if !ok {
		return Verdict{}, fmt.Errorf("%s has no sign-in icebath can check. See what it loads with /secrets sync %s.", spec.Label, spec.Name)
	}
	if !h.Enabled(cfg, name) {
		return Verdict{Skipped: spec.Label + " is off."}, nil
	}
	return verifier.Verify(ctx, h.input(cfg), ""), nil
}

// SaveToken saves token for the store named name in the profile's keys file and loads the stores again. With verify set the store signs
// in with it first, and a verdict with a refusal means nothing was saved.
func (h *Secrets) SaveToken(ctx context.Context, cfg *config.Config, name, token string, verify bool) (Verdict, error) {
	source, err := h.Known(cfg, name)
	if err != nil {
		return Verdict{}, err
	}
	spec := source.Spec()
	if !spec.HasToken() {
		return Verdict{}, fmt.Errorf("%s does not use a token.", spec.Label)
	}
	if token = strings.TrimSpace(token); token == "" {
		return Verdict{}, &Unusable{Text: strings.TrimSpace("Enter a token for " + spec.Label + ". " + spec.TokenHelp)}
	}
	var verdict Verdict
	if verify {
		verifier, ok := source.(Verifier)
		if !ok {
			return Verdict{}, fmt.Errorf("icebath cannot verify a token for %s. Save it without verifying it.", spec.Label)
		}
		if verdict = verifier.Verify(ctx, h.input(cfg), token); verdict.Refusal != nil {
			return verdict, nil
		}
	}
	if err := cfg.SaveEnv(h.TokenEnv(cfg, spec), token); err != nil {
		return Verdict{}, err
	}
	clearHeld(cfg, source)
	h.Reset(cfg)
	return verdict, nil
}

// usable refuses a value that has no field among asks or that its setting does not take.
func usable(cfg *config.Config, spec Spec, asks []Ask, values map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if !slices.ContainsFunc(asks, func(ask Ask) bool { return ask.Key == key }) {
			keys := make([]string, len(asks))
			for i, ask := range asks {
				keys[i] = ask.Key
			}
			return &Unusable{Text: fmt.Sprintf("%s is not set up with %s. It takes %s.", spec.Label, strs.Line(key),
				cmp.Or(strs.And(keys), "nothing"))}
		}
		value := strings.TrimSpace(values[key])
		// A value sent back as it is written was taken before.
		if key == TokenField || value == "" || value == Chosen(cfg, nil, key) {
			continue
		}
		if err := cfg.Refused(key, value); err != nil {
			return &Unusable{Text: err.Error()}
		}
	}
	return nil
}

// Form returns the setup fields for the store named name, each with its value and the choices the store lists. It uses values instead of
// the saved values. A store that does not need setup has no fields.
func (h *Secrets) Form(ctx context.Context, cfg *config.Config, name string, values map[string]string) ([]Field, error) {
	source, err := h.Known(cfg, name)
	if err != nil {
		return nil, err
	}
	spec := source.Spec()
	settler, ok := source.(Settler)
	if !ok {
		return nil, usable(cfg, spec, nil, values)
	}
	asks := settler.Asks()
	if err := usable(cfg, spec, asks, values); err != nil {
		return nil, err
	}
	input := h.input(cfg)
	offers, err := settler.Offer(ctx, input, values)
	if err != nil {
		return nil, err
	}
	fields := make([]Field, len(asks))
	for i, ask := range asks {
		field := Field{Ask: ask, Offer: offers[ask.Key]}
		if ask.Key == TokenField {
			field.About, field.Secret = cmp.Or(ask.About, spec.TokenHelp), true
			field.Set = strings.TrimSpace(values[TokenField]) != "" || strings.TrimSpace(input.Env[h.tokenEnvIn(cfg, spec, values)]) != ""
		} else {
			_, setting, _ := cfg.Setting(ask.Key)
			field.Title, field.About = cmp.Or(ask.Title, setting.Title), cmp.Or(ask.About, setting.About)
			field.Secret, field.Advanced = setting.Secret, setting.Advanced
			value := Chosen(cfg, values, ask.Key)
			if field.Set = value != ""; !field.Secret {
				field.Value = value
			}
		}
		fields[i] = field
	}
	return fields, nil
}

// tokenEnvIn returns the variable a setup with values reads the store's token from.
func (h *Secrets) tokenEnvIn(cfg *config.Config, spec Spec, values map[string]string) string {
	if spec.TokenSetting != "" {
		if named := strings.TrimSpace(values[secretsconfig.Of(spec.Name, spec.TokenSetting)]); named != "" {
			return strings.TrimSpace(Expand(cfg, named))
		}
	}
	return h.TokenEnv(cfg, spec)
}

// Done is what setting a store up did.
type Done struct {
	// Refusal is why the store refused the values, or nil. Nothing was saved then.
	Refusal *Refusal
	// SavedToken reports that a new token was saved, and EnvToken that the one already in the environment was used
	SavedToken, EnvToken bool
	// Identity is who the store signed in as, or empty when it does not say
	Identity string
	// Outcomes says what the load does with each variable
	Outcomes []Outcome
	Warnings []string
}

// SetUp has the store named name check values, saves them and turns the store on, and loads the stores again. A value left out keeps the
// saved one, and an empty value clears it.
func (h *Secrets) SetUp(ctx context.Context, cfg *config.Config, name string, values map[string]string) (Done, error) {
	source, err := h.Known(cfg, name)
	if err != nil {
		return Done{}, err
	}
	spec := source.Spec()
	settler, ok := source.(Settler)
	if !ok {
		return Done{}, fmt.Errorf("%s does not need setup. Turn it on with /secrets on %s.", spec.Label, spec.Name)
	}
	if err := usable(cfg, spec, settler.Asks(), values); err != nil {
		return Done{}, err
	}
	settled, err := settler.Settle(ctx, h.input(cfg), values)
	if err != nil {
		return Done{}, err
	}
	done := Done{Refusal: settled.Refusal, EnvToken: settled.EnvToken, Identity: settled.Identity, Warnings: settled.Warnings}
	if done.Refusal != nil {
		return done, nil
	}
	// Every setting is checked before the token is saved, so a refused setting leaves the keys file unchanged.
	settings := append([]Saved{{Key: secretsconfig.Of(spec.Name, secretsconfig.Enabled), Value: true}}, settled.Settings...)
	if _, err := changes(cfg, settings); err != nil {
		return Done{}, err
	}
	if settled.Token != "" {
		variable := h.TokenEnv(cfg, spec)
		if settled.TokenEnv != "" {
			variable = strings.TrimSpace(Expand(cfg, settled.TokenEnv))
		}
		if err := cfg.SaveEnv(variable, settled.Token); err != nil {
			return Done{}, err
		}
		done.SavedToken = true
		clearHeld(cfg, source)
	}
	if err := Save(cfg, settings...); err != nil {
		// The new token is saved, so the stores load with it.
		if done.SavedToken {
			h.Reset(cfg)
		}
		return Done{}, err
	}
	forget(source)
	report := h.Reset(cfg)
	loaded := settled.Loaded
	if loaded == nil {
		for _, reported := range report.Sources {
			if reported.Name == spec.Name && reported.Result.OK() {
				loaded = reported.Result.Secrets
				done.Warnings = append(done.Warnings, reported.Result.Warnings...)
			}
		}
	}
	if loaded != nil {
		done.Outcomes = h.outcomes(cfg, spec, loaded)
	}
	return done, nil
}

// outcomes says what loading the store does with each variable in loaded, by name. For a mapped store it then lists each variable that the
// store fills but that has no value in loaded.
func (h *Secrets) outcomes(cfg *config.Config, spec Spec, loaded map[string]string) []Outcome {
	plain := cfg.Plain()
	judge := h.Judge(plain, spec, h.unscoped(plain, gaps(plain)))
	var outcomes []Outcome
	for _, variable := range slices.Sorted(maps.Keys(loaded)) {
		outcomes = append(outcomes, Outcome{Name: variable, Action: judge(variable)})
	}
	if spec.Shape == Mapped {
		for _, variable := range slices.Sorted(maps.Keys(valid(spec, h.Bindings(cfg, spec.Name)))) {
			if _, got := loaded[variable]; !got {
				outcomes = append(outcomes, Outcome{Name: variable, Action: "unresolved"})
			}
		}
	}
	return outcomes
}
