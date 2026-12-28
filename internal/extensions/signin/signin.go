package signin

import (
	"context"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
)

// clients offers the sign-ins to the OAuth clients extensions declare.
type clients struct {
	host *extensions.Extensions
}

func Register(registry *signin.Registry, host *extensions.Extensions) {
	registry.Register(clients{host: host})
}

func (clients) Kinds() []string { return []string{signin.Extension} }

// Subject returns extension's OAuth client id as something to sign in to.
func Subject(extension, id string) signin.Subject {
	return signin.Subject{Kind: signin.Extension, Name: extension + ":" + id}
}

// Holds keeps every action on a client's grant to the user: an extension acts with it on the user's behalf.
func (clients) Holds(signin.Subject, signin.Action) bool { return true }

// split returns the extension and the client id subject names.
func split(subject signin.Subject) (extension, id string, err error) {
	extension, id, ok := strings.Cut(subject.Name, ":")
	if !ok || extension == "" || id == "" {
		return "", "", &signin.Unknown{Text: "Write the sign-in as <extension>:<client>, for example mail:google."}
	}
	return extension, id, nil
}

// SignIns lists the OAuth clients the profile's extensions declare, with the state of each grant.
func (c clients) SignIns(_ context.Context, cfg *config.Config, asked signin.Asked) ([]*signinv1.SignIn, error) {
	extension := ""
	if asked.Name != "" {
		var err error
		if extension, _, err = split(asked.Subject); err != nil {
			return nil, err
		}
	}
	states, err := c.host.SignIns(cfg, extension)
	if err != nil {
		return nil, &signin.Unknown{Text: err.Error()}
	}
	var out []*signinv1.SignIn
	for _, state := range states {
		if asked.Of(Subject(state.Extension, state.ID)) {
			out = append(out, c.stands(cfg, state))
		}
	}
	if asked.Name != "" && len(out) == 0 {
		return nil, &signin.Unknown{Text: "Extension " + extension + " does not declare an OAuth client for " + asked.Name + "."}
	}
	return out, nil
}

// stateOf converts the state of an extension's grant to its protobuf value.
func stateOf(state string) signinv1.State {
	switch state {
	case extensions.SignedIn:
		return signinv1.State_STATE_SIGNED_IN
	case extensions.SignedOut:
		return signinv1.State_STATE_SIGNED_OUT
	case extensions.Revoked:
		return signinv1.State_STATE_REVOKED
	case extensions.Changed:
		return signinv1.State_STATE_CHANGED
	}
	return signinv1.State_STATE_UNSPECIFIED
}

// Converts state to the SignIn that clients receive.
func (c clients) stands(cfg *config.Config, state extensions.SignInState) *signinv1.SignIn {
	out := &signinv1.SignIn{Subject: Subject(state.Extension, state.ID).Message(), Title: state.Extension + ":" + state.ID,
		State: stateOf(state.State), Detail: state.Detail, Scopes: state.Scopes, PageHost: state.AuthorizeHost, TokenHost: state.TokenHost,
		Hosts: state.Hosts, Renews: state.State == extensions.SignedIn, SignsOut: state.State != extensions.SignedOut}
	if e, ok := c.host.Extension(cfg, state.Extension); ok {
		out.About = "OAuth client for " + e.Title()
	}
	if err := c.host.SignInReady(cfg, state.Extension, state.ID); err != nil {
		out.Unready = err.Error()
	}
	if !state.Expires.IsZero() {
		out.Expires = timestamppb.New(state.Expires)
	}
	out.Methods = []*signinv1.Method{{Name: credentials.OAuth, Title: "Browser", About: "Sign in with your browser", Type: credentials.OAuth,
		Kind: signinv1.MethodKind_METHOD_KIND_SIGN_IN, Loopback: true}}
	return out
}

// Plan checks that the client is declared and that the variables it signs in with are set.
func (c clients) Plan(ctx context.Context, cfg *config.Config, request signin.Request) (signin.Plan, error) {
	extension, id, err := split(request.Subject)
	if err != nil {
		return signin.Plan{}, err
	}
	if _, err := c.SignIns(ctx, cfg, signin.Asked{Subject: request.Subject}); err != nil {
		return signin.Plan{}, err
	}
	if err := request.Takes(credentials.OAuth); err != nil {
		return signin.Plan{}, err
	}
	if err := c.host.SignInReady(cfg, extension, id); err != nil {
		return signin.Plan{}, err
	}
	return signin.Plan{Title: request.Subject.Name, Run: func(p *credentials.Prompter) (signin.Result, error) {
		before, _ := c.host.SignIns(cfg, extension)
		state, err := c.host.SignIn(p, cfg, extension, id)
		if err != nil {
			return signin.Result{}, err
		}
		again := false
		for _, held := range before {
			again = again || held.ID == id && held.State != extensions.SignedOut
		}
		return signin.Result{SignIn: c.stands(cfg, state), Again: again}, nil
	}}, nil
}

// Renew refreshes the stored grant now.
func (c clients) Renew(ctx context.Context, cfg *config.Config, subject signin.Subject) (string, error) {
	extension, id, err := split(subject)
	if err != nil {
		return "", err
	}
	if _, err := c.host.RefreshSignIn(ctx, cfg, extension, id); err != nil {
		return "", err
	}
	return "Refreshed the " + subject.Name + " sign-in.", nil
}

// SignOut removes the stored grant for the client that subject names, or for every client.
func (c clients) SignOut(ctx context.Context, cfg *config.Config, subject signin.Subject, _ bool) (signin.SignedOut, error) {
	states, err := c.host.SignIns(cfg, "")
	if err != nil {
		return signin.SignedOut{}, err
	}
	var out signin.SignedOut
	if subject.Name != "" {
		extension, id, err := split(subject)
		if err != nil {
			return out, err
		}
		// Signing out works even when a broken manifest does not declare the client any more.
		states = []extensions.SignInState{{Extension: extension, ID: id}}
	}
	for _, state := range states {
		if subject.Name == "" && state.State == extensions.SignedOut {
			continue
		}
		held, err := c.host.SignOut(ctx, cfg, state.Extension, state.ID)
		if err != nil {
			return out, err
		}
		if held {
			out.Cleared = append(out.Cleared, Subject(state.Extension, state.ID))
		}
	}
	switch {
	case subject.Name != "" && len(out.Cleared) == 0:
		out.Said = "This profile was not signed in to " + subject.Name + "."
	case subject.Name != "":
		out.Said = "Signed out of " + subject.Name + ". The grant was removed from this profile."
	case len(out.Cleared) == 0:
		out.Said = "No extension has a saved sign-in."
	default:
		out.Said = "Signed out of every extension's OAuth clients. The grants were removed from this profile."
	}
	return out, nil
}
