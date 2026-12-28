package runner

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
)

type running struct {
	batches *server.Batches
}

// Register registers batches with the background runner: as a source of runs, a service that takes cut off runs up and stops with its
// profile, and that service's background jobs.
func Register(registry *runner.Registry, batches *server.Batches) {
	registry.Register(running{batches: batches})
}

func (r running) Sources() []runner.Source {
	return r.batches.Sources()
}

func (r running) Service() runner.Service {
	return r.batches.Service()
}

func (r running) Start(ctx context.Context, host *runner.Runner) error {
	return r.batches.Start(ctx, host)
}

func (r running) TakeUp(ctx context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	return r.batches.TakeUp(ctx, cfg, cut)
}

func (r running) Stop(profile string) error {
	return r.batches.StopProfile(profile)
}

// Tasks returns the batches in cfg's profile, including those another icebath process runs.
func (r running) Tasks(cfg *config.Config) []runner.Task {
	records := r.batches.Records(cfg)
	out := make([]runner.Task, len(records))
	for i, record := range records {
		out[i] = r.batches.Task(cfg, record)
	}
	return out
}

func (r running) Task(cfg *config.Config, id string) (runner.Task, error) {
	record, err := r.batches.Record(cfg, id)
	if err != nil {
		return runner.Task{}, server.Refused(err)
	}
	return r.batches.Task(cfg, record), nil
}

// AgentReads reports true: BatchService lets a process the agent started read a batch and its rows as well.
func (running) AgentReads() bool {
	return true
}

// HoldsTask guards resuming a batch, because that lets its rows write to its folders without asking. BatchService guards starting a batch
// the same way.
func (running) HoldsTask(action runner.TaskAction) bool {
	return action == runner.ResumesTask
}

func (r running) StopTask(cfg *config.Config, id string) (string, error) {
	record, err := r.batches.Record(cfg, id)
	if err != nil {
		return "", server.Refused(err)
	}
	if record.State != server.Running {
		return "", connect.NewError(connect.CodeFailedPrecondition, "Batch "+record.Name+" is not running, so there is nothing to stop.")
	}
	said, err := r.batches.Stop(cfg, record.Name)
	return said, server.Refused(err)
}

func (r running) ResumeTask(cfg *config.Config, id string) (runner.Task, error) {
	record, err := r.batches.Continue(cfg, id)
	if err != nil {
		return runner.Task{}, server.Refused(err)
	}
	return r.batches.Task(cfg, record), nil
}

func (r running) RemoveTask(ctx context.Context, cfg *config.Config, id string) (string, error) {
	said, err := r.batches.Remove(ctx, cfg, id)
	return said, server.Refused(err)
}

func (r running) FollowTasks(ctx context.Context, cfg *config.Config, moved func()) {
	r.batches.Follow(ctx, cfg, moved)
}
