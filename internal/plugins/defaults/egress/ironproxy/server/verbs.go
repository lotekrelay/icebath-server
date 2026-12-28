package server

import (
	"context"
	"fmt"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	egressv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/egress/v1"
)

// Verbs runs the key proxy actions for /egress and for the runner service's units, through the same code as EgressService.
type Verbs struct {
	service *service
}

// Turned is what one key proxy turn said, in order, and how it ended.
type Turned struct {
	// Lines are the progress lines, with one line for each stand-in token the turn minted.
	Lines []*egressv1.TurnLine
	// Done is how the turn ended.
	Done *egressv1.TurnDone
}

// Started is how a start of the proxy went: the process that runs, or why the start checks did not let it start.
type Started struct {
	PID, Port int
	// Listening is whether the proxy accepts connections already.
	Listening bool
	// Refusal is why the start checks refused, and Hint what to do about it.
	Refusal, Hint string
	// Notes are what the credential source had to say.
	Notes []string
}

// acted words how a start went after done, what was done before it.
func (s Started) acted(done string) runner.Acted {
	acted := runner.Acted{Done: done, Refusal: s.Refusal, Hint: s.Hint, Notes: s.Notes}
	if s.Refusal != "" {
		acted.Refusal = "The key proxy did not start. " + s.Refusal
		return acted
	}
	state := "listening"
	if !s.Listening {
		state = "not listening yet"
	}
	if done != "" {
		acted.Done += " "
	}
	acted.Done += fmt.Sprintf("The key proxy is running as process %d on port %d and is %s.", s.PID, s.Port, state)
	return acted
}

// Turn turns key hiding on or off for cfg as request asks, running setup, rotation or a source change on the way, and collects what
// the turn said.
func (v *Verbs) Turn(ctx context.Context, cfg *config.Config, request *egressv1.TurnRequest) Turned {
	var turned Turned
	t := v.service.turn(ctx, cfg, request, func(event *egressv1.TurnEvent) error {
		switch kind := event.GetKind().(type) {
		case *egressv1.TurnEvent_Line:
			turned.Lines = append(turned.Lines, kind.Line)
		case *egressv1.TurnEvent_Minted:
			for _, m := range kind.Minted.GetMappings() {
				turned.Lines = append(turned.Lines, &egressv1.TurnLine{Text: "Stand-in token for " + m.GetEnv() + ".",
					Tone: egressv1.Tone_TONE_DETAIL})
			}
		}
		return nil
	})
	turned.Done = t.ended
	return turned
}

// Status reports the key proxy of cfg as EgressService.Status does.
func (v *Verbs) Status(ctx context.Context, cfg *config.Config) *egressv1.StatusResponse {
	return v.service.status(ctx, cfg)
}

// Holds reports whether a control verb lowers a protection: stopping the proxy, for good or for a restart, leaves Docker sandboxes
// without it while it does not run.
func Holds(verb string) bool {
	return verb == runner.VerbDown || verb == runner.VerbRestart
}

// Start starts the key proxy of cfg once its start checks pass, answering their refusal and hint otherwise.
func (v *Verbs) Start(ctx context.Context, cfg *config.Config) (runner.Acted, error) {
	started, err := v.service.start(ctx, cfg)
	if err != nil {
		return runner.Acted{}, err
	}
	return started.acted(""), nil
}

// Stop stops the key proxy of cfg and says whether one was running.
func (v *Verbs) Stop(ctx context.Context, cfg *config.Config) (runner.Acted, error) {
	stopped, err := v.service.stop(ctx, cfg)
	switch {
	case err != nil:
		return runner.Acted{}, err
	case stopped:
		return runner.Acted{Done: "Stopped the key proxy. While " + ironconfig.Enforce + " is on, Docker sandboxes cannot start until it " +
			"runs again."}, nil
	}
	return runner.Acted{Done: "The key proxy is not running."}, nil
}

// Restart stops the key proxy of cfg and starts it again, so it reads changed API keys.
func (v *Verbs) Restart(ctx context.Context, cfg *config.Config) (runner.Acted, error) {
	stopped, started, err := v.service.restart(ctx, cfg)
	if err != nil {
		return runner.Acted{}, err
	}
	done := ""
	if stopped {
		done = "Stopped the key proxy."
	}
	return started.acted(done), nil
}

// Stores returns the secret stores the proxy of cfg can take the keys from.
func (v *Verbs) Stores(cfg *config.Config) []secrets.Spec {
	var out []secrets.Spec
	for _, store := range v.service.secrets.Host().Ordered(cfg) {
		out = append(out, store.Spec())
	}
	return out
}

// Reload asks the running key proxy of cfg to read its rules again without dropping connections.
func (v *Verbs) Reload(ctx context.Context, cfg *config.Config) error {
	return v.service.egress.Reload(ctx, cfg)
}

// Text is the plain-text status report for the key proxy of cfg, with the stand-in tokens whole when tokens is true.
func (v *Verbs) Text(ctx context.Context, cfg *config.Config, tokens bool) string {
	return v.service.egress.Text(ctx, cfg, tokens)
}
