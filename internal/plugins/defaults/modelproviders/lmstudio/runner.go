package lmstudio

import (
	"context"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	lmstudioconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
)

type loading struct {
	loader      *loader.Loader
	providers   *provider.Registry
	credentials *credentials.Registry
}

// registerRunner registers the service for user-requested loads. The service also unloads idle-configured models on exit.
func registerRunner(registry *runner.Registry, l *loader.Loader, providers *provider.Registry, creds *credentials.Registry) {
	registry.Register(loading{loader: l, providers: providers, credentials: creds})
}

// Sources returns nil because loading a model is not an agent run.
func (loading) Sources() []runner.Source {
	return nil
}

func (loading) Service() runner.Service {
	return runner.Service{Name: lmstudioconfig.Service, Title: "LM Studio models",
		About: "Loads LM Studio models when asked, and at shutdown unloads models that icebath loaded if Idle timeout is set"}
}

// Start waits for shutdown and unloads models managed by the loader.
func (s loading) Start(ctx context.Context, _ *runner.Runner) error {
	<-ctx.Done()
	if err := s.loader.Close(); err != nil {
		log.Warn().Err(err).Msg("Failed to unload some LM Studio models on shutdown")
	}
	return nil
}

// Tasks returns the loads cfg's profile asked for.
func (s loading) Tasks(cfg *config.Config) []runner.Task {
	return s.loader.Jobs(cfg)
}

func (s loading) Task(cfg *config.Config, id string) (runner.Task, error) {
	t, _, err := s.loader.Job(cfg, id)
	return t, err
}

// AgentReads reports false: a process the agent started reads nothing of the loads.
func (loading) AgentReads() bool {
	return false
}

// HoldsTask reports false, because a load does not change a default or let anyone do more than before.
func (loading) HoldsTask(runner.TaskAction) bool {
	return false
}

func (s loading) StopTask(cfg *config.Config, id string) (string, error) {
	return s.loader.Stop(cfg, id)
}

// ResumeTask loads the job's model again, with the provider's current address and key.
func (s loading) ResumeTask(cfg *config.Config, id string) (runner.Task, error) {
	_, name, err := s.loader.Job(cfg, id)
	if err != nil {
		return runner.Task{}, err
	}
	instance, ok := s.providers.Instance(cfg, name)
	if !ok {
		return runner.Task{}, connect.NewError(connect.CodeFailedPrecondition, "Provider "+name+" is gone, so the model cannot be loaded with it.")
	}
	route, err := s.credentials.Route(context.Background(), instance, "", nil)
	if err != nil {
		return runner.Task{}, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return s.loader.Resume(cfg, id, route)
}

func (s loading) RemoveTask(_ context.Context, cfg *config.Config, id string) (string, error) {
	return s.loader.Remove(cfg, id)
}

// FollowTasks calls moved whenever a load may have started, moved, ended or gone.
func (s loading) FollowTasks(ctx context.Context, _ *config.Config, moved func()) {
	for {
		// The signal is taken before moved is called, so a change made while the caller reads is never missed.
		signal := s.loader.JobsChanged()
		moved()
		select {
		case <-ctx.Done():
			return
		case <-signal:
		}
	}
}
