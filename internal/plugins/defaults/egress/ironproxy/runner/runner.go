package runner

import (
	"context"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/server"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
)

// look is how often the service checks whether a proxy that another icebath process started still runs, because the end of such a proxy is
// not reported here. The service also checks the process files this often while file notifications cannot be trusted.
const look = 5 * time.Second

const (
	title     = "Key proxy"
	unitTitle = "key proxy"
)

type service struct {
	config *config.Config
	egress *terminal.Egress
	verbs  *server.Verbs
}

// Register registers the service that watches each profile's key proxy and starts, stops and restarts it when asked.
func Register(registry *runner.Registry, cfg *config.Config, egress *terminal.Egress, verbs *server.Verbs) {
	registry.Register(service{config: cfg, egress: egress, verbs: verbs})
}

func (service) Sources() []runner.Source {
	return nil
}

func (service) Service() runner.Service {
	return runner.Service{Name: ironconfig.Service, Title: title,
		About: "Watches the proxy that keeps API keys out of each profile's Docker sandboxes"}
}

// Start tells the units' followers when a proxy that another icebath process started or stopped comes or goes, until ctx ends. The proxies
// run on without it: a sandbox needs its proxy for as long as the sandbox runs.
func (s service) Start(ctx context.Context, _ *runner.Runner) error {
	watch := fsx.NewWatch()
	defer watch.Close()
	moved := make(chan struct{}, 1)
	wake := func() {
		select {
		case moved <- struct{}{}:
		default:
		}
	}
	defer s.config.FollowProfiles(wake)()
	defer s.egress.Listen(wake)()
	seen := map[string]int{}
	for {
		names, err := profile.Names(s.config)
		if err != nil {
			return err
		}
		files := make([]string, 0, len(names))
		running, unheard := map[string]int{}, false
		for _, name := range names {
			cfg := s.config.In(name)
			files = append(files, s.egress.PidFile(cfg))
			if pid := s.egress.Running(cfg); pid != 0 {
				running[name] = pid
				unheard = unheard || !s.egress.Hears(cfg, pid)
			}
		}
		if changed(seen, running) {
			seen = running
			s.egress.Moved()
		}
		watch.Set(files...)
		var timer *time.Timer
		var due <-chan time.Time
		if unheard || !watch.Trusted() {
			timer = time.NewTimer(look)
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-moved:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// changed reports whether other profiles run a proxy in now than in before, or the same ones in another process.
func changed(before, now map[string]int) bool {
	if len(before) != len(now) {
		return true
	}
	for name, pid := range now {
		if before[name] != pid {
			return true
		}
	}
	return false
}

// Units returns the proxy of cfg's profile while Hide is on, or while the proxy still runs.
func (s service) Units(_ context.Context, cfg *config.Config) []runner.Unit {
	on := cfg.GetBool(ironconfig.Enabled)
	pid, listening, port, since := s.egress.Process(cfg)
	if !on && pid == 0 {
		return nil
	}
	unit := runner.Unit{Name: ironconfig.Unit, Title: title, Profile: cfg.Profile(), State: runner.UnitStopped, Said: "Not running"}
	switch {
	case pid == 0:
		if cfg.GetBool(ironconfig.Enforce) {
			unit.Unwell = "Docker sandboxes in this profile cannot start until the key proxy runs."
		}
		unit.Verbs = []string{runner.VerbUp}
		return []runner.Unit{unit}
	case listening:
		unit.State, unit.Said = runner.UnitRunning, "Running on port "+strconv.Itoa(port)
	default:
		unit.State, unit.Said = runner.UnitStarting, "Running, not listening on port "+strconv.Itoa(port)+" yet"
	}
	unit.PID, unit.Since = pid, since
	unit.Verbs = []string{runner.VerbDown}
	if on {
		unit.Verbs = []string{runner.VerbRestart, runner.VerbDown}
	}
	return []runner.Unit{unit}
}

func (service) HoldsUnit(_, verb string) bool {
	return server.Holds(verb)
}

// ControlUnit starts, stops or restarts the proxy of cfg's profile.
func (s service) ControlUnit(ctx context.Context, cfg *config.Config, unit, verb string) (runner.Acted, error) {
	if unit != ironconfig.Unit {
		return runner.Acted{}, runner.NoUnit(title, unit, ironconfig.Unit)
	}
	switch verb {
	case runner.VerbUp:
		return s.verbs.Start(ctx, cfg)
	case runner.VerbDown:
		return s.verbs.Stop(ctx, cfg)
	case runner.VerbRestart:
		return s.verbs.Restart(ctx, cfg)
	}
	return runner.Acted{}, runner.NoVerb("The "+unitTitle, verb, runner.VerbUp, runner.VerbDown, runner.VerbRestart)
}

// FollowUnits calls moved whenever a proxy on this computer may have started or ended.
func (s service) FollowUnits(ctx context.Context, moved func()) {
	defer s.egress.Listen(moved)()
	<-ctx.Done()
}
