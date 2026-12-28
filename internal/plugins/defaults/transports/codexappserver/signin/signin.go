package signin

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	codexappconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
)

// Subject is Codex's own account as something to sign in to.
var Subject = signin.Subject{Kind: signin.Program, Name: codexappconfig.Name}

// The methods Codex signs in with.
const (
	// Browser comes back to an address Codex itself listens at, so it needs a browser on the server's computer.
	Browser = "browser"
	// Device shows a code to enter in any browser.
	Device = "device"
)

// signingWait is how long a sign-in waits for the user when the request does not give a time.
const signingWait = 10 * time.Minute

// codex offers the sign-in to Codex's own account.
type codex struct {
	codex *codexapptransport.Codex
}

func Register(registry *signin.Registry, program *codexapptransport.Codex) {
	registry.Register(codex{codex: program})
}

func (codex) Kinds() []string { return []string{signin.Program} }

// SignIns returns Codex's own sign-in. Only Codex knows who is signed in, so its state is read only when asked says to look.
func (c codex) SignIns(ctx context.Context, cfg *config.Config, asked signin.Asked) ([]*signinv1.SignIn, error) {
	if !asked.Of(Subject) {
		if asked.Name == "" {
			return nil, nil
		}
		return nil, &signin.Unknown{}
	}
	if !asked.Look {
		return []*signinv1.SignIn{standing(cfg, nil)}, nil
	}
	account, err := c.codex.Account(ctx, cfg)
	if err != nil {
		if asked.Name != "" {
			return nil, err
		}
		// A list of every sign-in goes on without Codex, which may not even be installed.
		out := standing(cfg, nil)
		out.Detail = err.Error()
		return []*signinv1.SignIn{out}, nil
	}
	return []*signinv1.SignIn{standing(cfg, &account)}, nil
}

// standing returns Codex's own sign-in entry, with its state from account when Codex was asked.
func standing(cfg *config.Config, account *codexapptransport.Account) *signinv1.SignIn {
	out := &signinv1.SignIn{Subject: Subject.Message(), Title: "Codex", About: "The Codex program's own account", SignsOut: true,
		Methods: []*signinv1.Method{
			{Name: Browser, Title: "Browser", About: "Sign in with a browser on the icebath computer", Type: Browser,
				Kind: signinv1.MethodKind_METHOD_KIND_SIGN_IN},
			{Name: Device, Title: "Code", About: "Open a page on any computer and enter a code there", Type: Device,
				Kind: signinv1.MethodKind_METHOD_KIND_SIGN_IN},
		}}
	if cfg.GetString(codexappconfig.SignIn) != codexappconfig.ByCodex {
		out.Detail = "Codex uses the provider account icebath manages. Set /settings codex_app.signin to Codex account to use its own."
	}
	if account == nil {
		return out
	}
	switch {
	case !account.Signed:
		out.State, out.SignsOut = signinv1.State_STATE_SIGNED_OUT, false
	case account.Kind == "":
		out.State, out.SignsOut = signinv1.State_STATE_UNNEEDED, false
	default:
		out.State, out.Identity = signinv1.State_STATE_SIGNED_IN, cmp.Or(account.Email, account.Said())
		out.Details = append(out.Details, &signinv1.Detail{Name: "Signed in with", Value: account.Kind})
	}
	if account.Plan != "" {
		out.Details = append(out.Details, &signinv1.Detail{Name: "Plan", Value: account.Plan})
	}
	return out
}

// Plan signs in with a browser that shares the server's computer, where Codex itself listens for its return, and with a code when the
// request asks for one or the user's browser is elsewhere.
func (c codex) Plan(_ context.Context, cfg *config.Config, request signin.Request) (signin.Plan, error) {
	if request.Subject != Subject {
		return signin.Plan{}, &signin.Unknown{}
	}
	if err := request.Takes(Browser, Device); err != nil {
		return signin.Plan{}, err
	}
	device := request.Elsewhere || strings.EqualFold(request.Method, Device)
	return signin.Plan{Title: "Codex", Apart: true, Run: func(p *credentials.Prompter) (signin.Result, error) {
		signing, err := c.codex.SignIn(p.Ctx, cfg, device)
		if err != nil {
			return signin.Result{}, err
		}
		p.Instructions(signing.URL, signing.Code)
		if err := signing.Wait(p.Ctx, cfg, p.Wait(signingWait)); err != nil {
			return signin.Result{}, err
		}
		// Codex keeps the account itself. When the account cannot be read back, the sign-in still counts as signed in.
		account, err := c.codex.Account(context.WithoutCancel(p.Ctx), cfg)
		if err != nil {
			listed := standing(cfg, nil)
			listed.State = signinv1.State_STATE_SIGNED_IN
			return signin.Result{SignIn: listed}, nil
		}
		listed := standing(cfg, &account)
		return signin.Result{SignIn: listed, Identity: listed.GetIdentity()}, nil
	}}, nil
}

// SignOut signs Codex out of its own account.
func (c codex) SignOut(ctx context.Context, cfg *config.Config, subject signin.Subject, _ bool) (signin.SignedOut, error) {
	if subject.Name != "" && subject != Subject {
		return signin.SignedOut{}, &signin.Unknown{}
	}
	held, err := c.codex.SignOut(ctx, cfg)
	switch {
	case err != nil:
		return signin.SignedOut{}, err
	case !held:
		return signin.SignedOut{Said: "Codex was not signed in to an account of its own."}, nil
	}
	return signin.SignedOut{Cleared: []signin.Subject{Subject}, Said: "Codex is signed out. Sessions using Codex's own account cannot " +
		"continue until signed in again with /codex signin."}, nil
}
