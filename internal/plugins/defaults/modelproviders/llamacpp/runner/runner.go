package runner

import (
	"context"
	"strconv"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	llamacppconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/server"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
)

// serverTitle is the server's display name.
const serverTitle = "Local model server"

type supervising struct {
	config *config.Config
	engine *engine.Engine
	verbs  *server.Verbs
}

// Register registers llama.cpp server supervision, the server and the background jobs of local models with the background runner.
func Register(registry *runner.Registry, cfg *config.Config, e *engine.Engine, verbs *server.Verbs) {
	registry.Register(supervising{config: cfg, engine: e, verbs: verbs})
}

// Sources returns nil because server supervision is a background service, not an interactive run source.
func (supervising) Sources() []runner.Source {
	return nil
}

func (supervising) Service() runner.Service {
	return runner.Service{Name: llamacppconfig.Service, Title: llamacppconfig.Title,
		About: "Supervises the local model server, restarting on crashes, unloading idle models, and stopping when unused"}
}

// Start supervises the shared llama.cpp server for the settings directory, waiting to take over if another instance owns the lock.
func (s supervising) Start(ctx context.Context, _ *runner.Runner) error {
	return s.engine.Supervise(ctx, s.config)
}

// Unready returns the reason the server supervisor is not ready, if any.
func (s supervising) Unready() string {
	return s.engine.Unready()
}

// Units returns the server, which every profile shares.
func (s supervising) Units(context.Context, *config.Config) []runner.Unit {
	unit := runner.Unit{Name: llamacppconfig.Unit, Title: serverTitle, State: runner.UnitStopped, Unwell: s.engine.Unready()}
	if r, ok := s.engine.Running(); ok {
		unit.State, unit.Since, unit.PID, unit.Said = runner.UnitRunning, r.Since, r.PID, "Running on port "+strconv.Itoa(r.Port)
		unit.Verbs = []string{runner.VerbRestart, runner.VerbDown}
		return []runner.Unit{unit}
	}
	unit.Said, unit.Verbs = "Stopped", []string{runner.VerbUp}
	switch {
	case s.engine.Restarting():
		unit.State, unit.Said = runner.UnitWaiting, "Waiting to restart"
	case s.engine.Enabled():
		unit.Said = "Stopped, starts when a local model is used"
	}
	return []runner.Unit{unit}
}

// HoldsUnit reports false, because starting or stopping the server does not change a default or give anyone more access.
func (supervising) HoldsUnit(string, string) bool {
	return false
}

// ControlUnit starts, stops or restarts the server. A background job does the start.
func (s supervising) ControlUnit(_ context.Context, cfg *config.Config, unit, verb string) (runner.Acted, error) {
	if unit != llamacppconfig.Unit {
		return runner.Acted{}, runner.NoUnit(llamacppconfig.Title, unit, llamacppconfig.Unit)
	}
	switch verb {
	case runner.VerbUp:
		return starting("", s.verbs.Start(cfg)), nil
	case runner.VerbDown:
		return runner.Acted{Done: s.verbs.Stop(cfg)}, nil
	case runner.VerbRestart:
		said, j := s.verbs.Restart(cfg)
		return starting(said, j), nil
	}
	return runner.Acted{}, runner.NoVerb("The local model server", verb, runner.VerbUp, runner.VerbDown, runner.VerbRestart)
}

// starting says that the job j starts the server, after what said was done before it.
func starting(said string, j engine.Job) runner.Acted {
	task := server.Task(j)
	done := "Started job " + j.ID + ": " + j.Title + ". Check progress with /llamacpp jobs."
	if said != "" {
		done = said + " " + done
	}
	return runner.Acted{Done: done, Task: &task}
}

// FollowUnits calls moved whenever the server may have started or stopped.
func (s supervising) FollowUnits(ctx context.Context, moved func()) {
	follow(ctx, s.engine.OverviewChanged, moved)
}

// follow calls moved each time a channel changed returned closes, and once at the start, until ctx ends. The channel is taken before
// moved is called, so a change made while the caller reads is never missed.
func follow(ctx context.Context, changed func() <-chan struct{}, moved func()) {
	for {
		signal := changed()
		moved()
		select {
		case <-ctx.Done():
			return
		case <-signal:
		}
	}
}

// Tasks returns the jobs of local models, which every profile shares.
func (s supervising) Tasks(*config.Config) []runner.Task {
	jobs := s.verbs.Jobs()
	out := make([]runner.Task, len(jobs))
	for i, j := range jobs {
		out[i] = server.Task(j)
	}
	return out
}

func (s supervising) Task(_ *config.Config, id string) (runner.Task, error) {
	j, err := s.verbs.Job(id)
	if err != nil {
		return runner.Task{}, err
	}
	return server.Task(j), nil
}

// AgentReads reports false: a process the agent started reads nothing of local models.
func (supervising) AgentReads() bool {
	return false
}

func (supervising) HoldsTask(action runner.TaskAction) bool {
	return server.Holds(action)
}

func (s supervising) StopTask(_ *config.Config, id string) (string, error) {
	return s.verbs.Pause(id)
}

func (s supervising) ResumeTask(cfg *config.Config, id string) (runner.Task, error) {
	j, err := s.verbs.Resume(cfg, id)
	if err != nil {
		return runner.Task{}, err
	}
	return server.Task(j), nil
}

func (s supervising) RemoveTask(_ context.Context, _ *config.Config, id string) (string, error) {
	return s.verbs.Remove(id)
}

// FollowTasks calls moved whenever a job may have started, moved, paused, ended or gone.
func (s supervising) FollowTasks(ctx context.Context, _ *config.Config, moved func()) {
	follow(ctx, s.engine.JobsChanged, moved)
}
