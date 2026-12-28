package loader

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	lmstudioconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	lmstudiomodels "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/models"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	providerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// jobKept is how long a job that ended stays listed.
const jobKept = time.Hour

// job is one user-requested load, which runs in the background.
type job struct {
	profile, provider string
	task              runner.Task
	cancel            context.CancelFunc
	// runs counts the runs of the job, so a step left over from a run that ended changes nothing.
	runs int
}

// gone refuses a call about a job that is not in this process. Jobs live in memory, so a restart forgets them.
func gone() error {
	return connect.NewError(connect.CodeNotFound, "The job is gone because the server restarted. Load the model again.")
}

// JobsChanged returns a channel that closes the next time a job starts, moves, ends or is removed. A watcher takes the channel before it
// reads the jobs, so no change between the read and the wait goes unseen.
func (l *Loader) JobsChanged() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}

// notify wakes the job watchers. Caller must hold l.mu.
func (l *Loader) notify() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// find returns the job id of profile, or nil. Caller must hold l.mu.
func (l *Loader) find(profile, id string) *job {
	id = strings.TrimSpace(id)
	for _, j := range l.jobs {
		if j.profile == profile && j.task.ID == id {
			return j
		}
	}
	return nil
}

// Jobs returns the loads of cfg's profile, oldest first: the running ones and those that ended within the last hour.
func (l *Loader) Jobs(cfg *config.Config) []runner.Task {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []runner.Task
	for _, j := range l.jobs {
		if j.profile == cfg.Profile() {
			out = append(out, j.task)
		}
	}
	return out
}

// Job returns the load id of cfg's profile, and the provider it loads its model with.
func (l *Loader) Job(cfg *config.Config, id string) (runner.Task, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j := l.find(cfg.Profile(), id)
	if j == nil {
		return runner.Task{}, "", gone()
	}
	return j.task, j.provider, nil
}

// Start loads model in the LM Studio server route reaches, in the background, and returns the job.
func (l *Loader) Start(cfg *config.Config, route provider.Route, model string) runner.Task {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.jobs = slices.DeleteFunc(l.jobs, func(old *job) bool {
		return old.task.State != runner.TaskRunning && time.Since(old.task.Ended) > jobKept
	})
	j := &job{profile: cfg.Profile(), provider: route.Provider, task: runner.Task{ID: strs.Random(10), Owner: lmstudioconfig.Service,
		OwnerTitle: lmstudioconfig.Title, Kind: "load", Title: model, Started: time.Now(),
		Facts:  []runner.Fact{{Key: "model", Title: "Model", Value: model}, {Key: "provider", Title: "Provider", Value: route.Provider}},
		Record: &providerv1.ModelJob{Model: model, Provider: route.Provider}}}
	l.jobs = append(l.jobs, j)
	return l.run(cfg, j, route)
}

// run sets j running and loads its model in the background, returning how j looks once it runs. Caller must hold l.mu.
func (l *Loader) run(cfg *config.Config, j *job, route provider.Route) runner.Task {
	ctx, cancel := context.WithCancel(context.Background())
	j.runs++
	at, model := j.runs, j.task.Title
	j.cancel = cancel
	t := &j.task
	t.State, t.Phase, t.Detail, t.Error, t.Ended = runner.TaskRunning, "Asking LM Studio for its models", "", "", time.Time{}
	t.Stoppable, t.Resumable, t.Removable = true, false, true
	l.notify()
	step := func(phase string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if phase = strings.TrimSuffix(phase, "..."); j.runs != at || t.State != runner.TaskRunning || ctx.Err() != nil || t.Phase == phase {
			return
		}
		t.Phase = phase
		l.notify()
	}
	go func() {
		defer cancel()
		err := l.warm(ctx, cfg, route, model, step)
		l.mu.Lock()
		defer l.mu.Unlock()
		t.Ended, t.Stoppable, j.cancel = time.Now(), false, nil
		switch {
		case err == nil:
			t.State, t.Phase, t.Detail = runner.TaskDone, "Loaded", model+" is loaded in LM Studio."
		case ctx.Err() != nil:
			t.State, t.Phase, t.Detail, t.Resumable = runner.TaskStopped, "Stopped", "Stopped before "+model+" was loaded.", true
		default:
			t.State, t.Phase, t.Error, t.Resumable = runner.TaskFailed, "Failed", strs.Full(err.Error()), true
			log.Warn().Str("model", model).Err(err).Msg("Failed to load an LM Studio model on request")
		}
		l.notify()
	}()
	return *t
}

// Stop cancels the running load id of cfg's profile.
func (l *Loader) Stop(cfg *config.Config, id string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j := l.find(cfg.Profile(), id)
	switch {
	case j == nil:
		return "", gone()
	case j.task.State != runner.TaskRunning || j.cancel == nil:
		return "", connect.NewError(connect.CodeFailedPrecondition, "Job "+j.task.ID+" is not running, so there is nothing to stop.")
	}
	j.task.Phase, j.task.Stoppable = "Stopping", false
	j.cancel()
	l.notify()
	return "Stopping job " + j.task.ID + ". LM Studio may finish a load it has begun.", nil
}

// Resume runs the load id of cfg's profile again through route, after it stopped or failed.
func (l *Loader) Resume(cfg *config.Config, id string, route provider.Route) (runner.Task, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j := l.find(cfg.Profile(), id)
	switch {
	case j == nil:
		return runner.Task{}, gone()
	case !j.task.Resumable:
		return runner.Task{}, connect.NewError(connect.CodeFailedPrecondition, "Job "+j.task.ID+" is "+j.task.State+", so it cannot run again.")
	}
	return l.run(cfg, j, route), nil
}

// Remove takes the load id of cfg's profile, which does not run, off the list.
func (l *Loader) Remove(cfg *config.Config, id string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j := l.find(cfg.Profile(), id)
	switch {
	case j == nil:
		return "", gone()
	case j.task.State == runner.TaskRunning:
		return "", connect.NewError(connect.CodeFailedPrecondition, "Job "+j.task.ID+" is running, so it was not removed. Stop it first.")
	}
	l.jobs = slices.DeleteFunc(l.jobs, func(each *job) bool { return each == j })
	l.notify()
	return "Removed job " + j.task.ID + ".", nil
}

// halt cancels every running load, as the server stops.
func (l *Loader) halt() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, j := range l.jobs {
		if j.cancel != nil {
			j.cancel()
		}
	}
}

// warm loads model on route's server unless it is already loaded, and reports the progress to step. Unlike Prepare, it ignores the Load
// models setting, because a user asked for the load.
func (l *Loader) warm(ctx context.Context, cfg *config.Config, route provider.Route, model string, step func(string)) error {
	root := lmstudiomodels.Root(route.BaseURL)
	key := root + "\x00" + model
	lock := l.lock(key)
	lock.Lock()
	defer lock.Unlock()
	s := l.server(cfg, route)
	if _, status, err := s.list(ctx); status == http.StatusNotFound {
		return fmt.Errorf("LM Studio at %s is too old to load models when asked. Update LM Studio, or load the model there", s.shown)
	} else if err != nil {
		log.Debug().Err(err).Str("server", s.shown).Msg("LM Studio did not list its models, so the load says why")
	}
	return l.ensure(ctx, l.settings(cfg, route.Provider), s, model, key, step)
}

// server returns the LM Studio server route reaches.
func (l *Loader) server(cfg *config.Config, route provider.Route) *server {
	return &server{root: lmstudiomodels.Root(route.BaseURL), shown: lmstudiomodels.Root(route.Shown()), key: route.APIKey,
		form: route.ModelsKeyForm(), env: cfg.Getenv}
}

// Unload unloads every instance of model from the LM Studio server route reaches, and refuses a model that is not loaded.
func (l *Loader) Unload(ctx context.Context, cfg *config.Config, route provider.Route, model string) (string, error) {
	s := l.server(cfg, route)
	key := s.root + "\x00" + model
	lock := l.lock(key)
	lock.Lock()
	defer lock.Unlock()
	listed, _, err := s.list(ctx)
	if err != nil {
		return "", fmt.Errorf("LM Studio did not list its models at %s: %s Start its server or check the URL in /providers.", s.shown,
			strs.Full(cmp.Or(said(err), err.Error())))
	}
	entry := find(listed, model)
	if entry == nil {
		return "", connect.NewError(connect.CodeNotFound, "Model "+model+" is not in LM Studio at "+s.shown+".")
	}
	instances, _ := entry["loaded_instances"].([]any)
	unloaded := 0
	for _, raw := range instances {
		loaded, _ := raw.(map[string]any)
		id := cast.ToString(loaded["id"])
		if id == "" {
			continue
		}
		if err := s.unload(ctx, id); err != nil {
			return "", fmt.Errorf("LM Studio did not unload %s: %s", model, strs.Full(cmp.Or(said(err), err.Error())))
		}
		unloaded++
	}
	if unloaded == 0 {
		return "", fmt.Errorf("%s is not loaded in LM Studio.", model)
	}
	l.released(key, Asked)
	return "Unloaded " + model + " from LM Studio.", nil
}
