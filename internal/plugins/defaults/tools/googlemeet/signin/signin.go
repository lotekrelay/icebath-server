package signin

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
)

// Subject is the meeting bot's Google account as something to sign in to.
var Subject = signin.Subject{Kind: signin.Tool, Name: "google_meet"}

// method is the only way to sign the bot in, through a window its own browser opens.
const method = "window"

// bot offers the sign-in to the meeting bot's Google account.
type bot struct {
	calls *meet.Meet
}

func Register(registry *signin.Registry, calls *meet.Meet) {
	registry.Register(bot{calls: calls})
}

func (bot) Kinds() []string { return []string{signin.Tool} }

// SignIns returns the bot's Google sign-in as it was found when it was last checked.
func (b bot) SignIns(_ context.Context, cfg *config.Config, asked signin.Asked) ([]*signinv1.SignIn, error) {
	if !asked.Of(Subject) {
		if asked.Name == "" {
			return nil, nil
		}
		return nil, &signin.Unknown{}
	}
	out := &signinv1.SignIn{Subject: Subject.Message(), Title: "Google Meet", About: "The Google account the meeting bot joins calls with",
		State: signinv1.State_STATE_SIGNED_OUT, Renews: true,
		Methods: []*signinv1.Method{{Name: method, Title: "Browser window", About: "Sign in in a window that opens on the icebath computer",
			Type: method, Kind: signinv1.MethodKind_METHOD_KIND_SIGN_IN, ReadsComputer: true, Attended: true}}}
	if signed, at := meet.Signed(cfg); signed {
		out.State, out.SignsOut = signinv1.State_STATE_SIGNED_IN, true
		out.Detail = "Checked " + at.Local().Format("2006-01-02 15:04") + "."
	}
	return []*signinv1.SignIn{out}, nil
}

// Plan opens Google's sign-in page in the bot's browser on the server's computer, waits until the user says they signed in there, and
// checks that they did. A sign-in that is cancelled closes the window.
func (b bot) Plan(_ context.Context, cfg *config.Config, request signin.Request) (signin.Plan, error) {
	if request.Subject != Subject {
		return signin.Plan{}, &signin.Unknown{}
	}
	if err := request.Takes(method); err != nil {
		return signin.Plan{}, err
	}
	if err := b.calls.CanSignIn(cfg); err != nil {
		return signin.Plan{}, err
	}
	return signin.Plan{Title: "Google Meet", Local: true, Run: func(p *credentials.Prompter) (signin.Result, error) {
		again, _ := meet.Signed(cfg)
		// The window opens whole and closes whole, so a client that leaves meanwhile cuts neither short.
		ctx := context.WithoutCancel(p.Ctx)
		if err := b.calls.SignIn(ctx, cfg); err != nil {
			return signin.Result{}, err
		}
		if !p.Done("Sign in to the bot's Google account in the browser window that opened on the server's computer, then say you " +
			"are done.") {
			b.calls.Abandon(cfg)
			return signin.Result{}, credentials.ErrCancelled
		}
		signed, err := b.calls.SignedIn(ctx, cfg)
		if err != nil {
			return signin.Result{}, err
		}
		if !signed {
			return signin.Result{}, &signin.Empty{Err: errors.New(meet.SignedSaid(false))}
		}
		return signin.Result{Again: again}, nil
	}}, nil
}

// Renew checks the bot's saved Google sign-in again.
func (b bot) Renew(ctx context.Context, cfg *config.Config, subject signin.Subject) (string, error) {
	if subject != Subject {
		return "", &signin.Unknown{}
	}
	signed, err := b.calls.SignedIn(ctx, cfg)
	if err != nil {
		return "", err
	}
	return meet.SignedSaid(signed), nil
}

// SignOut clears the bot's browser profile, so it joins calls as a guest.
func (b bot) SignOut(_ context.Context, cfg *config.Config, subject signin.Subject, _ bool) (signin.SignedOut, error) {
	if subject.Name != "" && subject != Subject {
		return signin.SignedOut{}, &signin.Unknown{}
	}
	signed, _ := meet.Signed(cfg)
	if err := b.calls.SignOut(cfg); err != nil {
		return signin.SignedOut{}, err
	}
	out := signin.SignedOut{Said: meet.SignedOutSaid}
	if signed {
		out.Cleared = []signin.Subject{Subject}
	}
	return out, nil
}
