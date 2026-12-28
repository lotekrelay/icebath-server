package signin

import (
	"cmp"
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
)

// Subject is a profile's Spotify account as something to sign in to.
var Subject = signin.Subject{Kind: signin.Tool, Name: "spotify"}

// spotify offers the sign-in to a profile's Spotify account.
type spotify struct {
	accounts *account.Accounts
}

func Register(registry *signin.Registry, accounts *account.Accounts) {
	registry.Register(spotify{accounts: accounts})
}

func (spotify) Kinds() []string { return []string{signin.Tool} }

// SignIns returns the profile's Spotify sign-in, with the signed-in account, its permissions, and the user's own app that handles the
// sign-in.
func (s spotify) SignIns(_ context.Context, cfg *config.Config, asked signin.Asked) ([]*signinv1.SignIn, error) {
	if !asked.Of(Subject) {
		if asked.Name == "" {
			return nil, nil
		}
		return nil, &signin.Unknown{}
	}
	kept, found, err := s.accounts.Kept(cfg)
	if err != nil {
		return nil, err
	}
	out := &signinv1.SignIn{Subject: Subject.Message(), Title: "Spotify", About: "The account the agent plays music on",
		State: signinv1.State_STATE_SIGNED_OUT, Unready: account.Unready(cfg), SignsOut: found,
		Details: []*signinv1.Detail{{Name: "Client ID", Value: cfg.GetString(spotifyconfig.ClientID)},
			{Name: "Redirect address", Value: cfg.GetString(spotifyconfig.Redirect)}},
		Methods: []*signinv1.Method{{Name: credentials.OAuth, Title: "Browser", About: "Sign in with your browser", Type: credentials.OAuth,
			Kind: signinv1.MethodKind_METHOD_KIND_SIGN_IN, Loopback: true}}}
	if !found {
		return []*signinv1.SignIn{out}, nil
	}
	out.Identity, out.Scopes, out.MissingScopes = kept.Who(), kept.Scopes(), account.Missing(kept)
	out.Renews = kept.Refresh != "" && kept.Refused == ""
	switch {
	case kept.Refused != "":
		out.State, out.Detail = signinv1.State_STATE_REVOKED, kept.Refused
	case kept.Usable():
		out.State = signinv1.State_STATE_SIGNED_IN
	}
	if kept.User != "" {
		out.Details = append(out.Details, &signinv1.Detail{Name: "User ID", Value: kept.User})
	}
	if !kept.Expires.IsZero() {
		out.Expires = timestamppb.New(kept.Expires)
	}
	return []*signinv1.SignIn{out}, nil
}

// Plan checks that the profile has the user's own app to sign in through. The app's redirect address is fixed, so another profile's sign-in
// that waits at the same address ends first.
func (s spotify) Plan(_ context.Context, cfg *config.Config, request signin.Request) (signin.Plan, error) {
	if request.Subject != Subject {
		return signin.Plan{}, &signin.Unknown{}
	}
	if err := request.Takes(credentials.OAuth); err != nil {
		return signin.Plan{}, err
	}
	if why := account.Unready(cfg); why != "" {
		return signin.Plan{}, connect.NewError(connect.CodeFailedPrecondition, why)
	}
	return signin.Plan{Title: "Spotify", Claims: []string{cfg.GetString(spotifyconfig.Redirect)},
		Advice: func(err error) []string { return []string{account.Said(err)} },
		Run: func(p *credentials.Prompter) (signin.Result, error) {
			_, again, _ := s.accounts.Kept(cfg)
			signed, err := s.accounts.SignIn(p, cfg)
			return signin.Result{Identity: signed.Who(), Again: again}, err
		}}, nil
}

// Renew asks Spotify for a new access token now.
func (s spotify) Renew(ctx context.Context, cfg *config.Config, subject signin.Subject) (string, error) {
	if subject != Subject {
		return "", &signin.Unknown{}
	}
	kept, _, err := s.accounts.Kept(cfg)
	if err != nil {
		return "", err
	}
	renewed, err := s.accounts.Token(ctx, cfg, kept.Access)
	if err != nil {
		return "", err
	}
	return "Renewed the Spotify sign-in for " + cmp.Or(renewed.Who(), "your account") + ".", nil
}

// SignOut removes the profile's saved Spotify sign-in.
func (s spotify) SignOut(ctx context.Context, cfg *config.Config, subject signin.Subject, _ bool) (signin.SignedOut, error) {
	if subject.Name != "" && subject != Subject {
		return signin.SignedOut{}, &signin.Unknown{}
	}
	removed, err := s.accounts.SignOut(ctx, cfg)
	switch {
	case err != nil:
		return signin.SignedOut{}, err
	case !removed:
		return signin.SignedOut{Said: "This profile was not signed in to Spotify."}, nil
	}
	return signin.SignedOut{Cleared: []signin.Subject{Subject}, Said: "Signed out of Spotify. Spotify still allows the Client ID's app " +
		"until you revoke it at " + spotifyconfig.Apps + "."}, nil
}
