package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	secretsconfig "github.com/lotekrelay/icebath-server/v2/internal/secrets/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Verbs is what SecretService, /secrets and each store's own command do with a profile's secret stores. The verbs list the stores, set them
// up, check them, load them again, and turn them on and off. They map, rename and unmap the variables in a mapped store, set the order in
// which stores are asked, save and forget a token, and preview a load. Each verb answers with a sentence for the user, and refuses with a
// Connect error that says what to do.
type Verbs struct {
	config  *config.Config
	secrets *secrets.Secrets
}

// New returns the verbs over the stores of host. A store's own command runs them for its store.
func New(cfg *config.Config, host *secrets.Secrets) *Verbs {
	return &Verbs{config: cfg, secrets: host}
}

// Profile returns the configuration of the profile a request names, or of the caller's profile when the name is empty, and refuses a
// profile the connection does not reach or a plugin runs elsewhere.
func (v *Verbs) Profile(ctx context.Context, name string) (*config.Config, error) {
	return server.ProfileHere(ctx, v.config, name)
}

// refuse wraps a validation or precondition error for RPC callers.
func refuse(err error) error {
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// refuseValue wraps an error from a check, a token or a setup for RPC callers. A value that the store cannot use is an invalid argument.
func refuseValue(err error) error {
	if unusable, ok := errors.AsType[*secrets.Unusable](err); ok {
		return connect.NewError(connect.CodeInvalidArgument, unusable.Text)
	}
	return refuse(err)
}

// Sources lists the stores of cfg's profile in the order they are asked. bare lists names, labels, shapes and sections alone, without
// asking any store or running any program.
func (v *Verbs) Sources(ctx context.Context, cfg *config.Config, bare bool) *secretsv1.SourcesResponse {
	if bare {
		response := &secretsv1.SourcesResponse{}
		for _, source := range v.secrets.Asked(cfg) {
			spec := source.Spec()
			response.Sources = append(response.Sources, &secretsv1.Source{Name: spec.Name, Label: spec.Label, Shape: spec.Shape,
				Section: secretsconfig.Section(spec.Name)})
		}
		return response
	}
	return v.sources(ctx, cfg, false, func() secrets.Report { return v.secrets.Report(cfg) })
}

// Reload loads every store of cfg's profile again and lists the stores.
func (v *Verbs) Reload(ctx context.Context, cfg *config.Config) *secretsv1.SourcesResponse {
	return v.sources(ctx, cfg, true, func() secrets.Report { return v.secrets.Reset(cfg) })
}

// sources evaluates store states alongside running pass (Report or Reset) and returns a SourcesResponse.
func (v *Verbs) sources(ctx context.Context, cfg *config.Config, fresh bool, pass func() secrets.Report) *secretsv1.SourcesResponse {
	asked, states, report := v.secrets.States(ctx, cfg, fresh, pass)
	done := map[string]secrets.SourceReport{}
	for _, source := range report.Sources {
		done[source.Name] = source
	}
	response := &secretsv1.SourcesResponse{Conflicts: report.Conflicts}
	for i, source := range asked {
		response.Sources = append(response.Sources, v.described(cfg, source, states[i], done))
	}
	return response
}

// Source describes the store named name in cfg's profile like Sources does, without asking any other store. It refuses a store that the
// profile does not have.
func (v *Verbs) Source(ctx context.Context, cfg *config.Config, name string) (*secretsv1.Source, error) {
	source, err := v.secrets.Known(cfg, name)
	if err != nil {
		return nil, refuse(err)
	}
	done := map[string]secrets.SourceReport{}
	for _, reported := range v.secrets.Report(cfg).Sources {
		done[reported.Name] = reported
	}
	return v.described(cfg, source, v.secrets.State(ctx, cfg, source), done), nil
}

// described says source with its state and what the last load did with it, from done by store name.
func (v *Verbs) described(cfg *config.Config, source secrets.Source, state secrets.State, done map[string]secrets.SourceReport) *secretsv1.Source {
	spec := source.Spec()
	message := &secretsv1.Source{Name: spec.Name, Label: spec.Label, Shape: spec.Shape, Enabled: state.On, Needs: state.Needs, Lacks: state.Lacks,
		Fills: int32(state.Fills), Section: secretsconfig.Section(spec.Name), Scheme: spec.Scheme, Example: spec.Example, Find: spec.Find, TokenEnv: state.TokenEnv,
		TokenSet: state.TokenSet, TokenHelp: spec.TokenHelp, EnvPath: envPath(cfg, spec), Docs: spec.Docs}
	for _, fact := range state.Facts {
		message.Facts = append(message.Facts, &secretsv1.Fact{Label: fact.Label, Value: fact.Value})
	}
	// Return unexpanded references so edits preserve ${NAME} syntax.
	if spec.Shape == secrets.Mapped {
		bindings := v.secrets.WrittenBindings(cfg, spec.Name)
		for _, variable := range slices.Sorted(maps.Keys(bindings)) {
			message.Bindings = append(message.Bindings, &secretsv1.Binding{Variable: variable, Reference: strings.TrimSpace(bindings[variable])})
		}
	}
	if got, ok := done[spec.Name]; ok {
		message.Applied, message.Existing, message.Claimed, message.Protected, message.Invalid = got.Applied, got.Existing, got.Claimed, got.Protected, got.Invalid
		message.Error, message.Kind, message.Warnings = got.Result.Error, string(got.Result.Kind), got.Result.Warnings
		message.Remedy = v.secrets.Remedy(cfg, spec, got.Result.Kind)
	}
	return message
}

// envPath returns the keys file that keeps a store's token, or an empty path when the store has no token.
func envPath(cfg *config.Config, spec secrets.Spec) string {
	if !spec.HasToken() {
		return ""
	}
	return cfg.EnvPath()
}

// Label returns the name for people of the store named name in cfg's profile, or name when no store has it.
func (v *Verbs) Label(cfg *config.Config, name string) string {
	if source, ok := v.secrets.Source(cfg, name); ok {
		return source.Spec().Label
	}
	return name
}

// Has reports whether cfg's profile has a store named name.
func (v *Verbs) Has(cfg *config.Config, name string) bool {
	_, ok := v.secrets.Source(cfg, name)
	return ok
}

// Shape returns how the store named name loads, mapped or bulk, or empty when cfg's profile has no such store.
func (v *Verbs) Shape(cfg *config.Config, name string) string {
	if source, ok := v.secrets.Source(cfg, name); ok {
		return source.Spec().Shape
	}
	return ""
}

// First returns the spec for the first store in cfg's profile with the given shape, or with any shape when shape is empty. It returns false
// when the profile has no such store.
func (v *Verbs) First(cfg *config.Config, shape string) (secrets.Spec, bool) {
	for _, source := range v.secrets.Ordered(cfg) {
		if spec := source.Spec(); shape == "" || spec.Shape == shape {
			return spec, true
		}
	}
	return secrets.Spec{}, false
}

// Variables returns the variables the store named name maps in cfg's profile, by name.
func (v *Verbs) Variables(cfg *config.Config, name string) []string {
	return slices.Sorted(maps.Keys(v.secrets.WrittenBindings(cfg, name)))
}

// Named returns the name of the store of cfg's profile that typed names by its name or its label, in any letter case, or typed itself
// when no store has it, so the verb refuses it with the stores there are.
func (v *Verbs) Named(cfg *config.Config, typed string) string {
	typed = strings.TrimSpace(typed)
	for _, source := range v.secrets.Ordered(cfg) {
		if spec := source.Spec(); strings.EqualFold(spec.Name, typed) || strings.EqualFold(spec.Label, typed) {
			return spec.Name
		}
	}
	return typed
}

// Switch turns the store named name on or off for cfg's profile, loads the stores again and says what the store does now.
func (v *Verbs) Switch(ctx context.Context, cfg *config.Config, name string, on bool) (string, error) {
	if err := v.secrets.Switch(cfg, name, on); err != nil {
		return "", refuse(err)
	}
	if !on {
		return v.Label(cfg, name) + " is off. Its settings and its token are kept.", nil
	}
	return v.standing(ctx, cfg, name), nil
}

// standing says what the store named name, which is on, does now.
func (v *Verbs) standing(ctx context.Context, cfg *config.Config, name string) string {
	label := v.Label(cfg, name)
	source, ok := v.secrets.Source(cfg, name)
	if !ok {
		return label + " is on."
	}
	switch state := v.secrets.State(ctx, cfg, source); {
	case state.Lacks != "":
		return label + " is on, but it loads nothing yet. " + strs.Full(state.Lacks)
	case state.Fills > 0:
		return label + " is on and fills " + strs.Count(state.Fills, "variable") + "."
	}
	return label + " is on."
}

// refusal says why a store refused. When the refusal has no remedy, it adds the store's hint for that kind of failure. It returns nil when
// the store did not refuse.
func (v *Verbs) refusal(cfg *config.Config, name string, refusal *secrets.Refusal) *secretsv1.Refusal {
	if refusal == nil {
		return nil
	}
	remedy := refusal.Remedy
	if source, ok := v.secrets.Source(cfg, name); ok && remedy == "" {
		remedy = v.secrets.Remedy(cfg, source.Spec(), refusal.Kind)
	}
	return &secretsv1.Refusal{Text: strs.Sentence(refusal.Text), Kind: string(refusal.Kind), Remedy: remedy}
}

// Check says whether the saved token for the store named name works, or whether its program's own sign-in works.
func (v *Verbs) Check(ctx context.Context, cfg *config.Config, name string) (*secretsv1.CheckResponse, error) {
	verdict, err := v.secrets.Check(ctx, cfg, name)
	if err != nil {
		return nil, refuseValue(err)
	}
	return &secretsv1.CheckResponse{Skipped: verdict.Skipped, Passed: verdict.Skipped == "" && verdict.Refusal == nil, Identity: verdict.Identity,
		Note: verdict.Note, Warnings: verdict.Warnings, Refusal: v.refusal(cfg, name, verdict.Refusal), Remedy: verdict.Remedy}, nil
}

// SaveToken saves token for the store named name and loads the stores again. With verify set, it saves the token only after the store
// accepts it. A refused token is not saved, and the answer says why.
func (v *Verbs) SaveToken(ctx context.Context, cfg *config.Config, name, token string, verify bool) (*secretsv1.SaveTokenResponse, error) {
	verdict, err := v.secrets.SaveToken(ctx, cfg, name, token, verify)
	if err != nil {
		return nil, refuseValue(err)
	}
	source, err := v.secrets.Known(cfg, name)
	if err != nil {
		return nil, refuse(err)
	}
	response := &secretsv1.SaveTokenResponse{Saved: verdict.Refusal == nil, TokenEnv: v.secrets.WrittenTokenEnv(cfg, source.Spec()),
		EnvPath: cfg.EnvPath(), Identity: verdict.Identity, Note: verdict.Note, Warnings: verdict.Warnings,
		Refusal: v.refusal(cfg, name, verdict.Refusal), Disabled: !v.secrets.Enabled(cfg, name)}
	response.Remedy = tokenNext(v.Label(cfg, name), name, verdict.Remedy, response)
	return response, nil
}

// tokenNext says what to do after a token call for the store named name: what the refusal says, what the token still lacks, or turning
// the store on.
func tokenNext(label, name, lacks string, response *secretsv1.SaveTokenResponse) string {
	switch refusal := response.GetRefusal(); {
	case refusal.GetKind() == string(secrets.BinaryMissing):
		return strings.TrimSpace(refusal.GetRemedy() + " Or save the token without verifying it.")
	case refusal != nil:
		return cmp.Or(refusal.GetRemedy(), "Nothing was saved. Check the token and save it again.")
	case lacks != "":
		return lacks
	case response.GetDisabled():
		return label + " is off, so the token is used once you turn it on with /secrets on " + name + "."
	}
	return ""
}

// SetupForm returns the setup fields for the store named name, each with its value and the choices the store lists. values are what the
// user entered, and the form uses them instead of the saved values. A store that does not need setup has no fields, and the note says how
// to turn it on.
func (v *Verbs) SetupForm(ctx context.Context, cfg *config.Config, name string, values map[string]string) (*secretsv1.SetupFormResponse, error) {
	fields, err := v.secrets.Form(ctx, cfg, name, values)
	if err != nil {
		return nil, refuseValue(err)
	}
	response := &secretsv1.SetupFormResponse{}
	if len(fields) == 0 {
		response.Note = v.Label(cfg, name) + " does not need setup. Turn it on with /secrets on " + name + "."
	}
	for _, field := range fields {
		message := &secretsv1.Field{Key: field.Key, Title: field.Title, About: field.About, Secret: field.Secret, Required: field.Need,
			Advanced: field.Advanced, Set: field.Set, Value: field.Value, Note: field.Note, Refusal: v.refusal(cfg, name, field.Refusal)}
		for _, choice := range field.Choices {
			message.Choices = append(message.Choices, &secretsv1.Choice{Value: choice.Value, Title: choice.Title, About: choice.About,
				Current: choice.Current, Typed: choice.Typed})
		}
		response.Fields = append(response.Fields, message)
	}
	return response, nil
}

// Setup has the store named name check values, saves them, turns the store on and loads the stores again, and says what the load does
// with each variable. Nothing is saved when the store refused the values, and the answer says why.
func (v *Verbs) Setup(ctx context.Context, cfg *config.Config, name string, values map[string]string) (*secretsv1.SetupResponse, error) {
	done, err := v.secrets.SetUp(ctx, cfg, name, values)
	if err != nil {
		return nil, refuseValue(err)
	}
	if done.Refusal != nil {
		return &secretsv1.SetupResponse{Refusal: v.refusal(cfg, name, done.Refusal)}, nil
	}
	source, err := v.secrets.Known(cfg, name)
	if err != nil {
		return nil, refuse(err)
	}
	spec := source.Spec()
	return &secretsv1.SetupResponse{Done: true, Identity: done.Identity, SavedToken: done.SavedToken, EnvToken: done.EnvToken,
		TokenEnv: v.secrets.WrittenTokenEnv(cfg, spec), EnvPath: envPath(cfg, spec), Preview: previewed(done.Outcomes, done.Warnings),
		Note: v.standing(ctx, cfg, name)}, nil
}

// Bind maps variable to reference in the mapped store named name and loads the stores again. add refuses a variable the store maps
// already, so adding a variable never replaces a mapping.
func (v *Verbs) Bind(cfg *config.Config, name, variable, reference string, add bool) (string, error) {
	bind := v.secrets.Bind
	if add {
		bind = v.secrets.Add
	}
	if err := bind(cfg, name, variable, reference); err != nil {
		return "", refuse(err)
	}
	variable = strings.TrimSpace(variable)
	if !v.secrets.Enabled(cfg, name) {
		return v.Label(cfg, name) + " will fill " + variable + " once it is on. Turn it on with /secrets on " + name + ".", nil
	}
	return v.Label(cfg, name) + " fills " + variable + " now.", nil
}

// Unbind removes the mapping of variable from the mapped store named name and loads the stores again. It refuses a variable the store
// does not map with CodeNotFound.
func (v *Verbs) Unbind(cfg *config.Config, name, variable string) (string, error) {
	removed, err := v.secrets.Unbind(cfg, name, variable)
	if err != nil {
		return "", refuse(err)
	}
	variable = strings.TrimSpace(variable)
	if !removed {
		return "", connect.NewError(connect.CodeNotFound, v.Label(cfg, name)+" does not map "+variable+".")
	}
	return v.Label(cfg, name) + " no longer fills " + variable + ". The item in " + v.Label(cfg, name) + " stays.", nil
}

// Rename renames variable to to in the mapped store named name, keeping its reference as written, and loads the stores again.
func (v *Verbs) Rename(cfg *config.Config, name, variable, to string) (string, error) {
	if err := v.secrets.Rename(cfg, name, variable, to); err != nil {
		return "", refuse(err)
	}
	return v.Label(cfg, name) + " fills " + strings.TrimSpace(to) + " instead of " + strings.TrimSpace(variable) + ".", nil
}

// Reorder puts the stores named first, in that order, loads the stores again and says the order they are asked in now.
func (v *Verbs) Reorder(cfg *config.Config, names []string) (string, error) {
	if err := v.secrets.Reorder(cfg, names); err != nil {
		return "", refuse(err)
	}
	return "Stores are asked in this order: " + v.Order(cfg) + ".", nil
}

// Order says the stores of cfg's profile in the order they are asked: mapped stores, then bulk stores.
func (v *Verbs) Order(cfg *config.Config) string {
	var labels []string
	for _, source := range v.secrets.Asked(cfg) {
		labels = append(labels, source.Spec().Label)
	}
	return strs.And(labels)
}

// Forget removes the token of the store named name from the keys file of cfg's profile and loads the stores again. It refuses with
// CodeNotFound when the keys file holds no token for it.
func (v *Verbs) Forget(cfg *config.Config, name string) (string, error) {
	removed, err := v.secrets.Forget(cfg, name)
	if err != nil {
		return "", refuse(err)
	}
	label := v.Label(cfg, name)
	if !removed {
		return "", connect.NewError(connect.CodeNotFound, "Your keys file holds no token for "+label+".")
	}
	return "Removed the " + label + " token from your keys file. " + label + " cannot sign in until it is set up again from your icebath " +
		"client.", nil
}

// Preview loads the store named name without its cache and says what the load does with each variable, and sets the variables it
// exports or overrides now when apply is set.
func (v *Verbs) Preview(ctx context.Context, cfg *config.Config, name string, apply bool) (*secretsv1.PreviewResponse, error) {
	outcomes, warnings, err := v.secrets.Preview(ctx, cfg, name, apply)
	if err != nil {
		return nil, refuse(err)
	}
	return previewed(outcomes, warnings), nil
}

// previewed says each outcome with its typed action and its words.
func previewed(outcomes []secrets.Outcome, warnings []string) *secretsv1.PreviewResponse {
	response := &secretsv1.PreviewResponse{Warnings: warnings}
	for _, outcome := range outcomes {
		action, said := secrets.ActionOf(outcome.Action)
		response.Outcomes = append(response.Outcomes, &secretsv1.Outcome{Name: outcome.Name, Action: action, Said: said})
	}
	return response
}
