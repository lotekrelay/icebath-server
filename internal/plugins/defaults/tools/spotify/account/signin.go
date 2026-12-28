package account

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	spotifyconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath-server/v2/internal/web"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Validates redirect as an explicit loopback IP URL with a port, returning a user-facing error if invalid
func Unusable(redirect string) string {
	address, err := url.Parse(strings.TrimSpace(redirect))
	switch {
	case strings.TrimSpace(redirect) == "":
		return "No redirect address is configured. Set " + spotifyconfig.Redirect + " to " + spotifyconfig.DefaultRedirect + "."
	case err != nil || address.Host == "":
		return "The redirect address " + redirect + " is invalid. Use " + spotifyconfig.DefaultRedirect + "."
	case strings.EqualFold(address.Hostname(), "localhost"):
		return "Spotify rejects localhost in redirect addresses. Use 127.0.0.1 instead: " + spotifyconfig.DefaultRedirect + "."
	case address.Scheme != "http" && address.Scheme != "https":
		return "The redirect address " + redirect + " must start with http:// or https://."
	case address.Port() == "":
		return "The redirect address " + redirect + " must include a port, such as " + spotifyconfig.DefaultRedirect + "."
	case address.Hostname() != "127.0.0.1" && address.Hostname() != "::1":
		return "The redirect address " + redirect + " must point to 127.0.0.1 so the browser returns to icebath."
	}
	return ""
}

// Returns setup instructions if cfg is missing required Spotify client configuration
func Unready(cfg *config.Config) string {
	redirect := strings.TrimSpace(cfg.GetString(spotifyconfig.Redirect))
	if strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)) == "" {
		return "Spotify requires your own app credentials. Create an app at " + spotifyconfig.Dashboard + " with redirect address " +
			cmp.Or(redirect, spotifyconfig.DefaultRedirect) + " and Web API checked, then set its Client ID in " + spotifyconfig.ClientID + "."
	}
	return Unusable(redirect)
}

// Runs a PKCE browser sign-in for cfg's profile through p, and stores the tokens it gets. Tokens obtained are stored even when p.Ctx ends
// meanwhile, since the code they came from is used up.
func (a *Accounts) SignIn(p *credentials.Prompter, cfg *config.Config) (Signin, error) {
	if why := Unready(cfg); why != "" {
		return Signin{}, credentials.Failed(Provider, "signin_unready", why, false, nil)
	}
	redirect := strings.TrimSpace(cfg.GetString(spotifyconfig.Redirect))
	callback, err := p.ListenOn(redirect, "Spotify", "spotify_callback_busy", filepath.Join(Dir(cfg), Certs))
	if err != nil {
		return Signin{}, err
	}
	defer callback.Close()
	verifier, challenge := credentials.PKCE(64)
	state := strs.Token(24)
	// The listener refuses a return or a pasted address with another sign-in's state, or none, from before the link is handed out.
	callback.Expect(state)
	signin := Signin{ClientID: strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)), Redirect: redirect, Accounts: accountsBase(cfg),
		Asked: strings.Join(Scopes(cfg), " ")}
	query := url.Values{"client_id": {signin.ClientID}, "response_type": {"code"}, "redirect_uri": {redirect}, "scope": {signin.Asked},
		"state": {state}, "code_challenge_method": {"S256"}, "code_challenge": {challenge}}
	p.Tunnel(redirect)
	p.Instructions(signin.Accounts+"/authorize?"+query.Encode(), "")
	code, err := callback.Wait(p.Ctx, p.Wait(cfg.GetDuration(spotifyconfig.SigninTimeout)), state, Provider)
	if err != nil {
		return Signin{}, err
	}
	payload, err := token(p.Ctx, cfg, signin.Accounts, url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "client_id": {signin.ClientID}, "code_verifier": {verifier}}, "finish the sign-in")
	if err != nil {
		if p.Ctx.Err() != nil {
			return Signin{}, errors.Join(credentials.ErrCancelled, p.Ctx.Err())
		}
		return Signin{}, err
	}
	signin = made(signin, payload)
	ctx := context.WithoutCancel(p.Ctx)
	if signin.User, signin.Name, err = a.me(ctx, cfg, signin); err != nil {
		return Signin{}, err
	}
	release, err := locked(ctx, cfg)
	if err != nil {
		return Signin{}, err
	}
	defer release()
	if err := a.write(cfg, signin); err != nil {
		return Signin{}, err
	}
	return signin, nil
}

// Fetches the authenticated user's ID and display name from GET /me, failing if Spotify rejects the app or user
func (a *Accounts) me(ctx context.Context, cfg *config.Config, signin Signin) (string, string, error) {
	base := apiBase(cfg)
	answer, err := web.Send(ctx, cfg, web.Request{URL: base + "/me", Header: map[string]string{"Authorization": "Bearer " + signin.Access},
		Timeout: cfg.GetDuration(spotifyconfig.Timeout)})
	if err != nil {
		return "", "", nil
	}
	if answer.Status == http.StatusForbidden || answer.Status == http.StatusUnauthorized {
		detail, _ := said(answer.Body)
		message := "Spotify signed you in, but rejected the Client ID's app for this account. Add your Spotify account under User " +
			"Management for the app at " + spotifyconfig.Dashboard + ", and verify that the app owner has Spotify Premium"
		if detail != "" {
			message += ". Spotify error: " + strings.TrimSuffix(detail, ".")
		}
		return "", "", credentials.Failed(Provider, "app_refused", message+".", false, nil)
	}
	var who struct {
		ID   string `json:"id"`
		Name string `json:"display_name"`
	}
	if answer.Status >= http.StatusBadRequest || answer.Decode(&who) != nil {
		return "", "", nil
	}
	return who.ID, who.Name, nil
}

// Formats a sign-in error into a user-facing message
func Said(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case credentials.Cancelled(err):
		return "Spotify sign-in was canceled before completion."
	case credentials.Unreachable(err):
		return "icebath could not reach Spotify, so sign-in stopped. Check your internet connection or proxy, then try again."
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok {
		return strs.Full(failure.Message)
	}
	return fmt.Sprintf("Spotify sign-in failed: %s", strs.Full(err.Error()))
}
