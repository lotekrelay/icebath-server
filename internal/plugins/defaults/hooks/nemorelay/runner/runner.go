package runner

import (
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	nemorelayconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// look is the runtime health check interval, and limit is the shutdown timeout.
const (
	look  = 5 * time.Second
	limit = 20 * time.Second
)

// Unit is the name for a profile's runtime among the service's units.
const Unit = "runtime"

// unitTitle is what people call a profile's runtime.
const unitTitle = "NeMo Relay runtime"

type service struct {
	runtimes *runtimes.Runtimes
}

// Register registers the NeMo Relay runner service, ordered last so final turn scopes flush before shutdown.
func Register(registry *runner.Registry, rt *runtimes.Runtimes) {
	registry.Register(service{runtimes: rt})
}

func (service) Sources() []runner.Source {
	return nil
}

func (service) Service() runner.Service {
	return runner.Service{Name: nemorelayconfig.Service, Title: "NeMo Relay", About: "Manages NeMo Relay plugin runtimes for enabled profiles",
		Limit: limit, Last: true}
}

// Start polls runtimes until ctx cancels, stopping runtimes for disabled profiles and closing all runtimes on shutdown.
func (s service) Start(ctx context.Context, _ *runner.Runner) error {
	s.runtimes.Open()
	err := runner.Every(ctx, func() time.Duration { return look }, func(ctx context.Context) error {
		s.runtimes.Tend(ctx)
		return nil
	})
	if ctx.Err() == nil {
		return err
	}
	ending, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit-time.Second)
	defer cancel()
	s.runtimes.Close(ending)
	return nil
}

// Stop shuts down and evicts the NeMo Relay runtime host for profile before directory relocation or deletion.
func (s service) Stop(profile string) error {
	return s.runtimes.StopProfile(profile)
}

// Units returns the runtime of cfg's profile while NeMo Relay is on, or while the runtime still runs or is being installed.
func (s service) Units(_ context.Context, cfg *config.Config) []runner.Unit {
	on := runtimes.On(cfg)
	phase, why, since, pid := s.runtimes.Phased(cfg.Profile())
	if !on && pid == 0 && phase != runtimes.Installing {
		return nil
	}
	unit := runner.Unit{Name: Unit, Title: unitTitle, Profile: cfg.Profile(), State: runner.UnitStopped, Since: since, PID: pid,
		Said: runtimes.PhaseSaid(on, phase)}
	switch phase {
	case runtimes.Installing, runtimes.Starting:
		unit.State = runner.UnitStarting
	case runtimes.Running:
		unit.State = runner.UnitRunning
	case runtimes.Waiting:
		unit.State, unit.Unwell = runner.UnitWaiting, strs.Full(why)
	case runtimes.Broken:
		unit.State, unit.Unwell = runner.UnitFailed, strs.Full(why)
	}
	switch {
	case !on:
	case unit.State == runner.UnitRunning:
		unit.Verbs = []string{runner.VerbRestart}
	default:
		unit.Verbs = []string{runner.VerbUp, runner.VerbRestart}
	}
	return []runner.Unit{unit}
}

// HoldsUnit reports false: starting and restarting a runtime runs the plugins the profile lets run already.
func (service) HoldsUnit(string, string) bool {
	return false
}

// ControlUnit starts the runtime of cfg's profile, or restarts it, and waits until it runs. Turning it off is the nemo_relay.enabled
// setting, since a stopped runtime starts again with the next message.
func (s service) ControlUnit(ctx context.Context, cfg *config.Config, unit, verb string) (runner.Acted, error) {
	if unit != Unit {
		return runner.Acted{}, runner.NoUnit("NeMo Relay", unit, Unit)
	}
	if verb != runner.VerbUp && verb != runner.VerbRestart {
		return runner.Acted{}, runner.NoVerb("The "+unitTitle, verb, runner.VerbUp, runner.VerbRestart)
	}
	h := s.runtimes.Of(cfg)
	if h == nil {
		return runner.Acted{}, errors.New("NeMo Relay is disabled for this profile. Enable it with /nemorelay on.")
	}
	if phase, _, _, _ := s.runtimes.Phased(cfg.Profile()); verb == runner.VerbUp && phase == runtimes.Running {
		return runner.Acted{Done: "The " + unitTitle + " is already running for this profile."}, nil
	}
	if err := h.Restart(ctx); err != nil {
		return runner.Acted{}, err
	}
	if verb == runner.VerbUp {
		return runner.Acted{Done: "Started the " + unitTitle + ". " + runtimes.Plugged(h.Standing().Plugins)}, nil
	}
	return runner.Acted{Done: runtimes.Restarted(h.Standing())}, nil
}

// FollowUnits calls moved whenever the state of a runtime may have changed.
func (s service) FollowUnits(ctx context.Context, moved func()) {
	defer s.runtimes.Listen(func(string) { moved() })()
	<-ctx.Done()
}
