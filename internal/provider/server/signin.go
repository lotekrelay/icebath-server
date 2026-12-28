package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath-server/v2/internal/provider/config"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	providerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
)

// signIns offers the sign-ins of model providers: to a configured provider, to one of its accounts again, and to a provider kind, where
// the sign-in adds a provider with that kind. It offers the credential sources' flows first, then the ways to connect with a key.
type signIns struct{ *service }

// RegisterSignIns offers the providers of handler, which Register returns, to the sign-in host.
func RegisterSignIns(registry *signin.Registry, handler providerv1connect.ProviderServiceHandler) {
	registry.Register(signIns{handler.(*service)})
}

func (signIns) Kinds() []string {
	return []string{signin.Provider, signin.ProviderKind}
}

// Holds reserves cancelling a sign-in and signing out for the user, the same way ProviderService reserves signing out and removing an
// account. A renewal is not reserved, and neither is ProviderService.Renew.
func (signIns) Holds(_ signin.Subject, action signin.Action) bool {
	return action != signin.Renewing
}

// SignIns lists the configured providers and the provider kinds in cfg's profile, each with its sign-in state and the ways to connect it.
// The kind's sign-ins come first, then its key ways, then the sign-ins that only have instructions. A flow that serves other kinds too is
// listed for each of them as reached through its own kind, and a kind with a sign-in outside icebath is listed with the instructions for
// it.
func (s signIns) SignIns(ctx context.Context, cfg *config.Config, asked signin.Asked) ([]*signinv1.SignIn, error) {
	if asked.Account != "" && asked.Kind != signin.Provider {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Choose the provider that has the account to connect again.")
	}
	ways := s.ways(ctx, cfg)
	var out []*signinv1.SignIn
	if asked.Kind != signin.ProviderKind {
		look := s.credentials.Look()
		wired := s.transports.Factories()
		instances := s.providers.Every(cfg)
		if asked.Name != "" {
			instance, err := s.configured(cfg, asked.Name)
			if err != nil {
				return nil, err
			}
			instances = []provider.Instance{instance}
		}
		for _, instance := range instances {
			message := s.message(cfg, instance, wired, look)
			if asked.Account == "" {
				listed := standingOf(instance, message)
				listed.Methods = s.methods(ways, instance.Spec.Name, message.GetAccounts(), nil)
				out = append(out, listed)
				continue
			}
			at := slices.IndexFunc(message.GetAccounts(), func(have *providerv1.Account) bool { return have.GetName() == asked.Account })
			if at < 0 {
				return nil, &signin.Unknown{Text: instance.Label() + " has no account named " + asked.Account + "."}
			}
			listed := accountStanding(instance.ID, message.GetAccounts()[at])
			listed.Methods = s.methods(ways, instance.Spec.Name, nil, message.GetAccounts()[at])
			out = append(out, listed)
		}
	}
	if asked.Kind == signin.Provider {
		return out, nil
	}
	kinds := kindsOf(ways)
	if asked.Name != "" {
		name, known := s.kind(asked.Name)
		if !known && !slices.ContainsFunc(kinds, func(kind string) bool { return strings.EqualFold(kind, name) }) {
			return nil, &signin.Unknown{Text: "icebath has no provider kind named " + asked.Name + "."}
		}
		kinds = []string{name}
	}
	for _, kind := range kinds {
		listed := &signinv1.SignIn{Subject: signin.Subject{Kind: signin.ProviderKind, Name: kind}.Message(), Title: kind,
			Methods: s.methods(ways, kind, nil, nil)}
		if spec, ok := s.providers.Spec(kind); ok {
			listed.Title, listed.About = spec.Label(), spec.Description
		}
		out = append(out, listed)
	}
	return out, nil
}

// kind returns the canonical name of the provider kind called name, and whether icebath has it. An unknown name is returned unchanged.
func (s *service) kind(name string) (string, bool) {
	if spec, ok := s.providers.Spec(name); ok {
		return spec.Name, true
	}
	return name, false
}

// configured returns the provider called name in cfg's profile.
func (s *service) configured(cfg *config.Config, name string) (provider.Instance, error) {
	instance, ok := s.providers.Instance(cfg, name)
	if !ok {
		return instance, &signin.Unknown{Text: "Profile " + cfg.Profile() + " has no provider named " + name + "."}
	}
	return instance, nil
}

// kindsOf returns the provider kinds that ways connect, in the order they first appear in ways.
func kindsOf(ways []credentials.SignIn) []string {
	var kinds []string
	add := func(kind string) {
		if kind != "" && !slices.ContainsFunc(kinds, func(have string) bool { return strings.EqualFold(have, kind) }) {
			kinds = append(kinds, kind)
		}
	}
	for _, way := range ways {
		if way.Run == nil && way.Elsewhere == "" {
			continue
		}
		add(way.Spec)
		if way.Run != nil {
			for _, extra := range slices.Sorted(maps.Keys(way.For)) {
				add(extra)
			}
		}
	}
	return kinds
}

// standingOf describes instance's sign-in from its message.
func standingOf(instance provider.Instance, message *providerv1.Provider) *signinv1.SignIn {
	out := &signinv1.SignIn{Subject: signin.Subject{Kind: signin.Provider, Name: instance.ID}.Message(), Title: message.GetDisplayName(),
		About: message.GetDescription(), State: signinv1.State_STATE_SIGNED_OUT, Detail: message.GetStanding(),
		SignsOut: len(message.GetAccounts()) > 0}
	refused := false
	for _, account := range message.GetAccounts() {
		state := accountStanding(instance.ID, account).GetState()
		refused = refused || state == signinv1.State_STATE_REVOKED
		// A provider still counts as signed in while its accounts wait for a limit.
		if state == signinv1.State_STATE_SIGNED_IN {
			out.State = state
		}
		if account.GetName() == message.GetUsing() {
			out.Identity, out.Expires, out.Renews = account.GetIdentity(), account.GetExpires(), account.GetRenewable()
		}
	}
	switch {
	case message.GetCredentialOrigin() == providerv1.Origin_ORIGIN_UNNEEDED:
		out.State = signinv1.State_STATE_UNNEEDED
	case message.GetReady():
		out.State = signinv1.State_STATE_SIGNED_IN
	case out.State == signinv1.State_STATE_SIGNED_OUT && refused:
		out.State = signinv1.State_STATE_REVOKED
	}
	return out
}

// accountStanding describes account's sign-in on the provider called name.
func accountStanding(name string, account *providerv1.Account) *signinv1.SignIn {
	out := &signinv1.SignIn{Subject: signin.Subject{Kind: signin.Provider, Name: name, Account: account.GetName()}.Message(),
		Title: account.GetTitle(), State: signinv1.State_STATE_SIGNED_IN, Detail: cmp.Or(account.GetTrouble(), account.GetStanding()),
		Identity: account.GetIdentity(), Expires: account.GetExpires(), Renews: account.GetRenewable(), SignsOut: true}
	switch account.GetStatus() {
	case credentials.NeedsSignIn, credentials.Gone:
		out.State = signinv1.State_STATE_REVOKED
	case credentials.Unavailable:
		out.State = signinv1.State_STATE_SIGNED_OUT
	}
	return out
}

// methods returns the ways among ways that connect the provider kind, each once. The held accounts belong to the provider in
// the request, and again is the account to connect again. Both are empty when the request does not include them.
func (s *service) methods(ways []credentials.SignIn, kind string, held []*providerv1.Account, again *providerv1.Account) []*signinv1.Method {
	var out []*signinv1.Method
	seen := map[string]bool{}
	for _, way := range ways {
		if way.Run == nil && way.Elsewhere == "" {
			continue
		}
		own := strings.EqualFold(kind, way.Spec)
		if !own {
			reached := way.Run != nil && slices.ContainsFunc(slices.Collect(maps.Keys(way.For)), func(extra string) bool {
				return strings.EqualFold(extra, kind)
			})
			if !reached {
				continue
			}
		}
		name := way.Called()
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		method := &signinv1.Method{
			Name:          name,
			Title:         cmp.Or(strings.TrimSpace(way.Title), name),
			About:         strings.TrimSpace(way.About),
			Type:          strings.TrimSpace(way.Type),
			Kind:          signInKind(way),
			Elsewhere:     way.Elsewhere,
			Browser:       way.Browser,
			Attended:      way.Attended,
			Exclusive:     way.Exclusive,
			Shared:        way.Shared,
			Outside:       way.Run == nil,
			ReadsComputer: way.Local,
			Loopback:      way.Loopback,
			AsksFile:      way.File,
		}
		if method.About == "" && method.GetType() == credentials.OAuth {
			method.About = "Sign in with your browser"
		}
		if !own {
			method.Through = signin.Subject{Kind: signin.ProviderKind, Name: way.Spec}.Message()
			through := way.Spec
			if spec, ok := s.providers.Spec(way.Spec); ok {
				through = spec.Label()
			}
			method.About = strings.TrimPrefix(strings.TrimSuffix(method.About, ".")+". Saves the account to a "+through+" provider", ". ")
		}
		switch {
		case again != nil && (method.Outside || !own || (method.Kind == signinv1.MethodKind_METHOD_KIND_SIGN_IN) != again.GetSignsIn()):
			// Connecting an account again keeps the way it connects: a sign-in again for one that signs in, a key for one that holds a key,
			// and never a way that saves to a provider of another kind.
			continue
		case own:
			method.NeedsName = sameWay(held, method.Kind)
		}
		out = append(out, method)
	}
	// The ways the server cannot run come last: they only say how to sign in outside icebath.
	slices.SortStableFunc(out, func(a, b *signinv1.Method) int { return cmp.Compare(btoi(a.Outside), btoi(b.Outside)) })
	return out
}

// ways returns every way to connect a provider kind of the profile of cfg: the sign-ins of the credential sources, then the key ways of
// each kind that takes keys.
func (s *service) ways(ctx context.Context, cfg *config.Config) []credentials.SignIn {
	ways := s.credentials.SignInsIn(ctx, cfg)
	for _, spec := range s.providers.Specs() {
		ways = append(ways, keyWays(spec)...)
	}
	return ways
}

// signInKind tells what a way to connect does by its type: a key the user types, the variable that holds one, or a sign-in.
func signInKind(way credentials.SignIn) signinv1.MethodKind {
	switch strings.TrimSpace(way.Type) {
	case credentials.APIKey:
		return signinv1.MethodKind_METHOD_KIND_API_KEY
	case credentials.KeyEnv:
		return signinv1.MethodKind_METHOD_KIND_KEY_ENV
	}
	if way.Key {
		return signinv1.MethodKind_METHOD_KIND_API_KEY
	}
	return signinv1.MethodKind_METHOD_KIND_SIGN_IN
}

// sameWay reports whether one of accounts is connected the way kind connects: a pasted key, a key from an environment variable, or a
// sign-in, which another program's sign-in counts as.
func sameWay(accounts []*providerv1.Account, kind signinv1.MethodKind) bool {
	return slices.ContainsFunc(accounts, func(account *providerv1.Account) bool {
		switch kind {
		case signinv1.MethodKind_METHOD_KIND_API_KEY:
			return !account.GetSignsIn() && account.GetKeyEnv() == "" && account.GetKeyCmd() == ""
		case signinv1.MethodKind_METHOD_KIND_KEY_ENV:
			return account.GetKeyEnv() != ""
		}
		return account.GetSignsIn()
	})
}

// Plan resolves request to a flow for the requested provider kind and the provider that gets the account. The flow saves the account it
// signs in, and what it kept for an account that cannot be saved goes with it.
func (s signIns) Plan(ctx context.Context, cfg *config.Config, request signin.Request) (signin.Plan, error) {
	wanted, err := s.wanted(cfg, request)
	if err != nil {
		return signin.Plan{}, err
	}
	plan, err := s.resolveSignIn(ctx, cfg, wanted)
	if err != nil {
		return signin.Plan{}, err
	}
	again := ""
	if wanted.account != "" && signInKind(plan.way) != signinv1.MethodKind_METHOD_KIND_SIGN_IN {
		again = wanted.account
		if instance, ok := s.providers.Instance(cfg, plan.provider); ok {
			again = instance.AccountTitle(again)
		}
	}
	return signin.Plan{
		Title:    plan.label,
		Key:      scoped(signin.Provider, plan.spec, plan.provider),
		Options:  plan.options,
		Settings: plan.settings,
		Local:    plan.way.Local,
		Advice:   func(err error) []string { return credentials.FailureLines(err, plan.label) },
		Run: func(p *credentials.Prompter) (signin.Result, error) {
			if again != "" {
				p.Say("This replaces the key of account %s.", again)
			}
			signed, err := plan.way.Run(p)
			if err != nil {
				return signin.Result{}, err
			}
			// The sign-in worked, so its account is saved even when the client left meanwhile: a sign-in used up at the provider and saved
			// nowhere could not be repeated.
			result, err := s.keepSignIn(context.WithoutCancel(p.Ctx), cfg, plan, wanted, signed)
			if err != nil {
				discard(p.Folder, signed)
				return signin.Result{}, &signin.Unsaved{Err: plain(err)}
			}
			return result, nil
		},
	}, nil
}

// discard deletes the files a flow kept in the profile folder for an account that was not saved.
func discard(folder string, signed credentials.Signed) {
	for _, value := range signed.Fields {
		if path, ok := value.(string); ok && credentials.Kept(folder, path) {
			if gone := os.Remove(path); gone != nil && !errors.Is(gone, fs.ErrNotExist) {
				log.Warn().Str("file", path).Err(gone).Msg("Failed to delete the key file of a sign-in whose account was not saved")
			}
		}
	}
}

// Renew refreshes the credentials for the provider's account in subject, or for the account in use when subject has no account.
func (s signIns) Renew(ctx context.Context, cfg *config.Config, subject signin.Subject) (string, error) {
	if subject.Kind != signin.Provider {
		return "", connect.NewError(connect.CodeUnimplemented, "A provider kind does not have a sign-in to renew. Choose a configured provider.")
	}
	instance, err := s.configured(cfg, subject.Name)
	if err != nil {
		return "", err
	}
	if _, err := s.service.Renew(ctx, &providerv1.RenewRequest{Profile: cfg.Profile(), Provider: instance.ID, Account: subject.Account}); err != nil {
		return "", err
	}
	return "Renewed the sign-in to " + instance.Label() + ".", nil
}

// SignOut removes the account subject names, or signs out of the provider the same way ProviderService.SignOut does.
func (s signIns) SignOut(ctx context.Context, cfg *config.Config, subject signin.Subject, all bool) (signin.SignedOut, error) {
	if subject.Kind != signin.Provider {
		return signin.SignedOut{}, connect.NewError(connect.CodeUnimplemented, "A provider kind does not have a sign-in to remove. "+
			"Choose a configured provider.")
	}
	names := []string{subject.Name}
	if subject.Name == "" {
		names = nil
		for _, instance := range s.providers.Every(cfg) {
			if len(instance.Accounts) > 0 {
				names = append(names, instance.ID)
			}
		}
	}
	var out signin.SignedOut
	var said []string
	for _, name := range names {
		instance, err := s.configured(cfg, name)
		if err != nil {
			return out, err
		}
		if subject.Account != "" {
			removed, err := s.RemoveAccount(ctx, &providerv1.RemoveAccountRequest{Profile: cfg.Profile(), Provider: instance.ID,
				Account: subject.Account})
			if err != nil {
				return out, err
			}
			out.Cleared, said = append(out.Cleared, subject), append(said, removed.GetSaid())
			continue
		}
		signed, err := s.service.SignOut(ctx, &providerv1.SignOutRequest{Profile: cfg.Profile(), Provider: instance.ID, All: all})
		if err != nil {
			return out, err
		}
		out.Cleared = append(out.Cleared, signin.Subject{Kind: signin.Provider, Name: instance.ID})
		said = append(said, signed.GetSaid())
	}
	out.Said = strings.Join(said, " ")
	return out, nil
}

// keepSignIn saves a finished sign-in's result as an account on the flow's provider. A flow started for a provider kind
// with no provider named adds the provider first, and takes it away again when the account cannot be saved. The credential fields go from
// the flow into the profile and to no client.
func (s *service) keepSignIn(ctx context.Context, cfg *config.Config, plan signInPlan, wanted wantedSignIn,
	signed credentials.Signed) (signin.Result, error) {
	name, added := plan.provider, false
	if name == "" {
		// Add hands back the provider a kind with an address of its own already has at that address, and that provider and its
		// accounts are the user's: the sign-in neither reports it as added nor takes it away when the account cannot be saved.
		existed := map[string]bool{}
		for _, instance := range s.providers.Every(cfg) {
			existed[instance.ID] = true
		}
		instance, err := s.providers.Add(cfg, plan.spec, "", "", strings.TrimSpace(wanted.settings[providerconfig.BaseURL]))
		if err != nil {
			return signin.Result{}, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		name, added = instance.ID, !existed[instance.ID]
	}
	fields := map[string]string{}
	for field, value := range signed.Fields {
		if value == nil {
			continue
		}
		encoded, err := yaml.Marshal(value)
		if err != nil {
			return signin.Result{}, err
		}
		fields[field] = strings.TrimSuffix(string(encoded), "\n")
	}
	again := wanted.account != ""
	if instance, ok := s.providers.Instance(cfg, name); ok && !again {
		again = s.signedAs(instance, signed.Identity) != ""
	}
	// A key the user typed is checked strictly, so a key the provider cannot be reached to check is refused and nothing is kept. A
	// credential a sign-in just obtained is kept unless the provider itself refuses it.
	typed := signInKind(plan.way) != signinv1.MethodKind_METHOD_KIND_SIGN_IN
	connected, err := s.connect(ctx, &providerv1.ConnectRequest{Profile: cfg.Profile(), Provider: name, Account: wanted.account,
		Title: wanted.title, Identity: signed.Identity, Fields: fields}, !typed)
	if err != nil {
		if added {
			if _, gone := s.remove(ctx, cfg, name); gone != nil {
				log.Warn().Str("provider", name).Err(gone).Msg("Failed to remove the provider a sign-in added and could not save an account to")
			}
		}
		return signin.Result{}, err
	}
	if _, ok := s.providers.Instance(cfg, name); !ok {
		return signin.Result{}, connect.NewError(connect.CodeInternal, "Account saved, but failed to reload its provider.")
	}
	return signin.Result{Subject: signin.Subject{Kind: signin.Provider, Name: name, Account: connected.GetAccount().GetName()},
		SignIn: accountStanding(name, connected.GetAccount()), Identity: signed.Identity, Added: added, Again: again}, nil
}

// wantedSignIn is what a request asks for. The provider gets the account and is empty when the sign-in adds a provider. The spec is the
// kind to sign in to and is empty when it is the provider's own kind. The method, account, title and settings come from the request.
type wantedSignIn struct {
	provider, spec, method, account, title string
	settings                               map[string]string
}

// wanted reads request. A provider subject signs in to that provider. A kind subject signs in to the provider in Into, or to a new
// provider when Into is empty. A method reached through another kind saves to the provider in Into, which has that other kind.
func (s *service) wanted(cfg *config.Config, request signin.Request) (wantedSignIn, error) {
	out := wantedSignIn{method: request.Method, account: request.Subject.Account, title: request.Title, settings: request.Settings}
	switch {
	case request.Draft != "":
		return out, connect.NewError(connect.CodeInvalidArgument, "A model provider does not take unsaved settings. Give them as sign-in "+
			"settings, such as base_url.")
	case request.Subject.Kind == signin.ProviderKind:
		if out.account != "" {
			return out, connect.NewError(connect.CodeInvalidArgument, "Choose the provider that has the account to connect again.")
		}
		out.provider, out.spec = request.Into, request.Subject.Name
		return out, nil
	}
	instance, err := s.configured(cfg, request.Subject.Name)
	if err != nil {
		return out, err
	}
	out.provider = instance.ID
	if request.Into != "" {
		out.provider, out.spec = request.Into, instance.Spec.Name
	}
	return out, nil
}

// signInPlan is a sign-in flow resolved for a request: the flow, what it is run with, and where its account is saved.
type signInPlan struct {
	way               credentials.SignIn
	options, settings map[string]string
	// spec is the provider kind the account is saved to, and provider the configured provider of that kind, empty when the sign-in adds
	// one. label names the provider to the user.
	spec, provider, label string
}

// resolveSignIn finds the flow for wanted and the provider that gets its account. A flow that one provider kind reaches through another
// kind's sign-in saves its account to a provider with that other kind. This is the provider in the request, or the first configured
// provider when the request leaves it out, or a new provider when none is configured.
func (s *service) resolveSignIn(ctx context.Context, cfg *config.Config, wanted wantedSignIn) (signInPlan, error) {
	plan := signInPlan{settings: map[string]string{}}
	asked := strings.TrimSpace(wanted.spec)
	if resolved, ok := s.providers.Spec(asked); ok {
		asked = resolved.Name
	}
	ways := s.ways(ctx, cfg)
	var target *provider.Instance
	if name := strings.TrimSpace(wanted.provider); name != "" {
		instance, err := s.configured(cfg, name)
		if err != nil {
			return plan, err
		}
		asked = cmp.Or(asked, instance.Spec.Name)
		if !strings.EqualFold(asked, instance.Spec.Name) {
			// The provider may be of the kind that the asked kind signs in through, and then only that kind's flows count.
			ways = slices.DeleteFunc(ways, func(way credentials.SignIn) bool {
				_, reached := way.For[asked]
				return !reached || !strings.EqualFold(way.Spec, instance.Spec.Name)
			})
			if len(ways) == 0 {
				return plan, connect.NewError(connect.CodeInvalidArgument,
					fmt.Sprintf("Provider %s uses spec %s, not %s.", instance.ID, instance.Spec.Name, asked))
			}
		}
		target = &instance
	}
	if asked == "" {
		return plan, connect.NewError(connect.CodeInvalidArgument, "Specify a provider or provider spec to sign in.")
	}
	method := strings.TrimSpace(wanted.method)
	way, preset, ok := matchSignIn(ways, asked, method)
	if !ok {
		for _, outside := range ways {
			if outside.Run == nil && outside.Elsewhere != "" && strings.EqualFold(outside.Spec, asked) && named(outside, method) {
				return plan, connect.NewError(connect.CodeFailedPrecondition, outside.Elsewhere)
			}
		}
		if method != "" {
			return plan, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No sign-in method named %s is available for %s.", method, asked))
		}
		return plan, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No sign-in method is available for %s.", asked))
	}
	// The account belongs to the flow's own kind, which differs from the asked kind for a flow reached through another kind.
	plan.way, plan.spec = way, way.Spec
	if target != nil && !strings.EqualFold(target.Spec.Name, way.Spec) {
		// The named provider is of the asked kind, and the account goes to a provider of the flow's kind.
		target = nil
	}
	if target == nil && !strings.EqualFold(way.Spec, asked) {
		// The provider with the kind's own name comes first, then the first other provider of that kind.
		instances := s.providers.Every(cfg)
		slices.SortStableFunc(instances, func(a, b provider.Instance) int {
			return cmp.Compare(btoi(a.ID != way.Spec), btoi(b.ID != way.Spec))
		})
		for _, instance := range instances {
			if strings.EqualFold(instance.Spec.Name, way.Spec) {
				target = &instance
				break
			}
		}
	}
	if target != nil {
		plan.provider, plan.label, plan.settings = target.ID, target.Label(), providerSettings(*target)
	}
	if plan.label == "" {
		plan.label = plan.spec
		if spec, ok := s.providers.Spec(plan.spec); ok {
			plan.label = cmp.Or(spec.DisplayName, spec.Name)
		}
	}
	plan.options = maps.Clone(preset)
	if plan.options == nil {
		plan.options = map[string]string{}
	}
	for key, value := range wanted.settings {
		plan.settings[key] = value
		plan.options[key] = value
	}
	return plan, nil
}

// btoi orders false before true.
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// named reports whether method asks for way by name, type, or title. An empty method asks for any flow.
func named(way credentials.SignIn, method string) bool {
	for _, name := range []string{way.Name, way.Type, way.Title} {
		if method == "" || strings.EqualFold(strings.TrimSpace(name), method) {
			return true
		}
	}
	return false
}

// matchSignIn finds the flow the server runs for specName under method. A flow of the kind itself comes before one the kind reaches
// through another kind, which is returned with the options that kind presets, and with no method named an OAuth flow comes first.
func matchSignIn(ways []credentials.SignIn, specName, method string) (credentials.SignIn, map[string]string, bool) {
	var fallback credentials.SignIn
	var fallbackPreset map[string]string
	found := false
	for _, own := range []bool{true, false} {
		for _, way := range ways {
			if way.Run == nil || !named(way, method) {
				continue
			}
			preset, reached := way.For[specName]
			if own && !strings.EqualFold(way.Spec, specName) || !own && !reached {
				continue
			}
			if own {
				preset = nil
			}
			if method != "" || way.Type == credentials.OAuth {
				return way, preset, true
			}
			if !found {
				fallback, fallbackPreset, found = way, preset, true
			}
		}
		if found {
			return fallback, fallbackPreset, true
		}
	}
	return credentials.SignIn{}, nil, false
}

// providerSettings returns direct non-secret scalar settings from instance for sign-in flows.
func providerSettings(instance provider.Instance) map[string]string {
	out := map[string]string{}
	cfg := instance.Settings.Config()
	if cfg == nil {
		return out
	}
	prefix := instance.Settings.Prefix() + "."
	for _, section := range cfg.Sections() {
		if section.Key != instance.Settings.Prefix() {
			continue
		}
		for _, setting := range section.Settings {
			if setting.Secret {
				continue
			}
			name, ok := strings.CutPrefix(setting.Key, prefix)
			if !ok || strings.Contains(name, ".") {
				continue
			}
			if value := strings.TrimSpace(instance.Settings.GetString(name)); value != "" {
				out[name] = value
			}
		}
	}
	return out
}
