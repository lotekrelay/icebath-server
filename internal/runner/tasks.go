package runner

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Background job states.
const (
	TaskRunning = "running"
	// TaskPaused is a job that stopped and kept what it did, for a resume to continue.
	TaskPaused  = "paused"
	TaskStopped = "stopped"
	TaskDone    = "done"
	TaskFailed  = "failed"
	// TaskCut is a job that was still running when its icebath process exited.
	TaskCut = "cut"
)

// Progress units for background jobs. A service may use its own plural noun instead.
const (
	CountsBytes   = "bytes"
	CountsPercent = "percent"
)

// removeWait is how long RemoveTask waits for a job to end after it told the job to stop, on top of what StopTask itself waits.
const removeWait = time.Minute

// Units for the numbers in facts, besides CountsBytes and CountsPercent. A service may use its own plural noun instead.
const (
	CountsSeconds = "seconds"
	CountsTokens  = "tokens"
	CountsDollars = "USD"
)

// Fact is one labelled thing only one kind of background job has. Key is the word a program finds it by.
type Fact struct {
	Key, Title, Value string
	// Number is the value as a number, or nil for a value in words. Unit is what it counts, or empty for a number without a unit.
	Number *float64
	Unit   string
}

// Numbered returns the fact for number, counted in unit, or without a unit when unit is empty.
func Numbered[T int32 | int64 | float64](key, title string, number T, unit string) Fact {
	as := float64(number)
	value := strconv.FormatInt(int64(number), 10)
	if _, ok := any(number).(float64); ok {
		value = strconv.FormatFloat(as, 'f', -1, 64)
	}
	return Fact{Key: key, Title: title, Value: value, Number: &as, Unit: unit}
}

// Task is one background job that a service runs, such as a download, an installation, a compression or a run over a dataset.
type Task struct {
	// ID is unique within Owner. Owner is the service name, and OwnerTitle is the service title.
	ID, Owner, OwnerTitle string
	// Kind is what the job does and Title what it works on, as shown to a person.
	Kind, Title string
	State       string
	// Phase is the current step, and Detail says more about it, or how the job ended.
	Phase, Detail string
	// Error is why the job failed, or empty.
	Error string
	// Done and Total count the progress in Counts, and are 0 when unknown. Rate is the progress per second, and Left is the remaining time.
	Done, Total    int64
	Counts         string
	Rate           float64
	Left           time.Duration
	Started, Ended time.Time
	// Stoppable, Resumable and Removable say what the job accepts in its current state. Pauses says that the job keeps what it did when it
	// stops. A job that runs in this process is removable, because removing it stops it first. A job that runs in another process is not.
	Stoppable, Pauses, Resumable, Removable bool
	// Deletes says what removing the job deletes besides its record, such as "its output files", or is empty when all it made stays.
	Deletes string
	Facts   []Fact
	// Record is the service's own typed message for the job, with the same numbers as Facts. runner.proto lists the message for each service
	// (Job.record). The message stays unchanged once it is in a task.
	Record proto.Message
}

func stamped(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Message returns t as clients get it.
func (t Task) Message() *runnerv1.Job {
	out := &runnerv1.Job{Id: t.ID, Owner: t.Owner, OwnerTitle: t.OwnerTitle, Kind: t.Kind, Title: t.Title, State: t.State, Phase: t.Phase,
		Detail: t.Detail, Error: t.Error, Done: t.Done, Total: t.Total, Unit: t.Counts, Rate: t.Rate, Started: stamped(t.Started),
		Ended: stamped(t.Ended), Stoppable: t.Stoppable, Pauses: t.Pauses, Resumable: t.Resumable, Removable: t.Removable,
		Deletes: t.Deletes}
	if t.Left > 0 {
		out.Left = durationpb.New(t.Left)
	}
	for _, fact := range t.Facts {
		out.Facts = append(out.Facts, &runnerv1.Fact{Key: fact.Key, Title: fact.Title, Value: fact.Value, Number: fact.Number, Unit: fact.Unit})
	}
	if t.Record != nil {
		// The same record always packs to the same bytes, so a watch that compares its answers does not send an unchanged job again.
		packed := &anypb.Any{}
		if err := anypb.MarshalFrom(packed, t.Record, proto.MarshalOptions{Deterministic: true}); err != nil {
			log.Error().Err(err).Str("service", t.Owner).Str("job", t.ID).Msg("Failed to pack a background job's record")
		} else {
			out.Record = packed
		}
	}
	return out
}

// TaskAction is something a caller does to a background job.
type TaskAction string

const (
	StopsTask   TaskAction = "stop"
	ResumesTask TaskAction = "resume"
	RemovesTask TaskAction = "remove"
)

// Worker is an optional Starter ability for a service that runs background jobs. Its refusals are Connect errors: NotFound for a job it
// does not have, and FailedPrecondition when the job's state does not allow the action.
type Worker interface {
	Starter
	// Tasks returns the jobs cfg's profile sees, each with the service's typed message for it (Task.Record).
	Tasks(cfg *config.Config) []Task
	// Task returns the job id in the same form as Tasks.
	Task(cfg *config.Config, id string) (Task, error)
	// AgentReads reports whether a process started by the agent may read the jobs. It may when the jobs show only what the user's account
	// can read anyway, and the service also lets such a process read them elsewhere.
	AgentReads() bool
	// HoldsTask reports whether action lowers a protection when it is done to one of the service's jobs. Only a caller with permission to
	// lower a protection may then take the action.
	HoldsTask(action TaskAction) bool
	// StopTask stops the running job id and returns a sentence that reports it.
	StopTask(cfg *config.Config, id string) (string, error)
	// ResumeTask runs the job id again under the same ID.
	ResumeTask(cfg *config.Config, id string) (Task, error)
	// RemoveTask removes the job id from the service's records, deletes what Deletes lists, and returns a sentence that reports it. The
	// runner calls it once the job no longer runs in this process. It refuses a job that runs in another process.
	RemoveTask(ctx context.Context, cfg *config.Config, id string) (string, error)
	// FollowTasks calls moved once it listens and again each time what Tasks returns for cfg may have changed, until ctx ends. moved returns
	// at once.
	FollowTasks(ctx context.Context, cfg *config.Config, moved func())
}

// workers returns the services that run background jobs, or only the service named owner when owner is not empty. When agent is set, the
// caller is a process started by the agent. workers then leaves out the services that keep their jobs from such a process, and refuses when
// owner is such a service.
func (r *Runner) workers(owner string, agent bool) ([]Worker, error) {
	owner = strings.ToLower(strings.TrimSpace(owner))
	var out []Worker
	var names []string
	for _, starter := range r.starters() {
		worker, ok := starter.(Worker)
		if !ok {
			continue
		}
		name := worker.Service().Name
		if agent && !worker.AgentReads() {
			if name == owner {
				return nil, connect.NewError(connect.CodePermissionDenied, "Processes started by the agent cannot read the background jobs that "+
					worker.Service().Title+" runs. Read them from a client that answers server requests, or from a terminal you opened yourself.")
			}
			continue
		}
		names = append(names, name)
		if owner == "" || name == owner {
			out = append(out, worker)
		}
	}
	switch {
	case owner == "" || len(out) > 0:
		return out, nil
	case len(names) == 0:
		return nil, connect.NewError(connect.CodeNotFound, "No service in this icebath server runs background jobs.")
	}
	return nil, connect.NewError(connect.CodeNotFound, "No service named "+strs.Typed(owner)+" runs background jobs. Services that do: "+
		strs.And(names)+".")
}

// owned returns t as a job of worker.
func owned(worker Worker, t Task) Task {
	service := worker.Service()
	t.Owner, t.OwnerTitle = service.Name, service.Title
	return t
}

// tasksOf returns the jobs that worker shows to cfg's profile.
func tasksOf(worker Worker, cfg *config.Config) []Task {
	tasks := worker.Tasks(cfg)
	out := make([]Task, len(tasks))
	for i, t := range tasks {
		out[i] = owned(worker, t)
	}
	return out
}

// newest joins job lists from several services, newest first.
func newest(lists [][]Task) []Task {
	out := slices.Concat(lists...)
	slices.SortStableFunc(out, func(a, b Task) int { return b.Started.Compare(a.Started) })
	return out
}

// Tasks returns the background jobs that cfg's profile sees, newest first. When owner is not empty, it returns only the jobs from the
// service named owner. agent is whether the caller is a process started by the agent. Such a process sees only the jobs from services that
// allow it (Worker.AgentReads).
func (r *Runner) Tasks(cfg *config.Config, owner string, agent bool) ([]Task, error) {
	workers, err := r.workers(owner, agent)
	if err != nil {
		return nil, err
	}
	lists := make([][]Task, len(workers))
	for i, worker := range workers {
		lists[i] = tasksOf(worker, cfg)
	}
	return newest(lists), nil
}

// holder returns the service that holds the job id. It looks through every service when owner is empty. When agent is set, it looks only
// through the services that let a process started by the agent read their jobs.
func (r *Runner) holder(cfg *config.Config, owner, id string, agent bool) (Worker, Task, error) {
	if strings.TrimSpace(id) == "" {
		return nil, Task{}, connect.NewError(connect.CodeInvalidArgument, "Give a background job ID from the /runs jobs list.")
	}
	workers, err := r.workers(owner, agent)
	if err != nil {
		return nil, Task{}, err
	}
	for _, worker := range workers {
		var t Task
		if t, err = worker.Task(cfg, id); err == nil {
			return worker, owned(worker, t), nil
		}
		if connect.CodeOf(err) != connect.CodeNotFound {
			return nil, Task{}, err
		}
	}
	// One service that was asked says in its own words why it does not hold the job.
	if len(workers) == 1 && err != nil {
		return nil, Task{}, err
	}
	return nil, Task{}, connect.NewError(connect.CodeNotFound, "No service holds a background job with the ID "+strs.Typed(id)+
		". /runs jobs lists the jobs.")
}

// Task returns the background job id from the service named owner, or from the service that holds the job when owner is empty.
func (r *Runner) Task(cfg *config.Config, owner, id string) (Task, error) {
	_, t, err := r.holder(cfg, owner, id, false)
	return t, err
}

// HoldsTask reports whether action on the job id lowers a protection. Removing a running job stops it, so the removal also lowers a
// protection when a stop does. For a job that no service has, HoldsTask returns false, because the action will not find the job either.
func (r *Runner) HoldsTask(cfg *config.Config, owner, id string, action TaskAction) bool {
	worker, t, err := r.holder(cfg, owner, id, false)
	return err == nil && (worker.HoldsTask(action) || action == RemovesTask && t.State == TaskRunning && worker.HoldsTask(StopsTask))
}

// StopTask stops the running background job id. It returns the service's answer and the job in its new state.
func (r *Runner) StopTask(cfg *config.Config, owner, id string) (string, Task, error) {
	worker, t, err := r.holder(cfg, owner, id, false)
	if err != nil {
		return "", Task{}, err
	}
	said, err := worker.StopTask(cfg, t.ID)
	if err != nil {
		return "", Task{}, err
	}
	if after, err := worker.Task(cfg, t.ID); err == nil {
		t = owned(worker, after)
	}
	return said, t, nil
}

// ResumeTask runs the background job id again under the same ID, and returns what it did and the job.
func (r *Runner) ResumeTask(cfg *config.Config, owner, id string) (string, Task, error) {
	worker, t, err := r.holder(cfg, owner, id, false)
	if err != nil {
		return "", Task{}, err
	}
	resumed, err := worker.ResumeTask(cfg, t.ID)
	if err != nil {
		return "", Task{}, err
	}
	resumed = owned(worker, resumed)
	return "Job " + resumed.ID + " runs again: " + resumed.Title + ".", resumed, nil
}

// RemoveTask removes the background job id from its service's records and returns a sentence that reports it. When the job runs in this
// process, RemoveTask stops it first, whichever service it belongs to, and removes it once it ended.
func (r *Runner) RemoveTask(ctx context.Context, cfg *config.Config, owner, id string) (string, error) {
	worker, t, err := r.holder(cfg, owner, id, false)
	if err != nil {
		return "", err
	}
	// A running job that is not removable runs in another process. Its service refuses the removal in its own words.
	if t.State == TaskRunning && t.Removable {
		if err := r.endTask(ctx, cfg, worker, t); err != nil {
			return "", err
		}
	}
	return worker.RemoveTask(ctx, cfg, t.ID)
}

// endTask stops worker's running job t and waits until it no longer runs. It waits at most removeWait after the service answered the stop.
func (r *Runner) endTask(ctx context.Context, cfg *config.Config, worker Worker, t Task) error {
	if t.Stoppable {
		// FailedPrecondition says that the job ended or began to stop since it was read, so endTask waits for that job as well.
		if _, err := worker.StopTask(cfg, t.ID); err != nil && connect.CodeOf(err) != connect.CodeFailedPrecondition {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, removeWait)
	defer cancel()
	ended := false
	err := r.FollowTask(ctx, cfg, t.Owner, t.ID, false, func(now Task) error {
		ended = now.State != TaskRunning
		return nil
	})
	if err != nil || ended {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, "Job "+t.ID+" is still stopping, so it was not removed. Remove it once it stopped.")
}

// FollowTasks calls look with the jobs Tasks returns at once and again each time they may have changed, until ctx ends, which returns nil,
// or look returns an error, which FollowTasks returns. It reads the jobs again only from the services that changed. agent has the same
// meaning as for Tasks.
func (r *Runner) FollowTasks(ctx context.Context, cfg *config.Config, owner string, agent bool, look func(tasks []Task) error) error {
	workers, err := r.workers(owner, agent)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var following sync.WaitGroup
	defer following.Wait()
	defer cancel()
	var mu sync.Mutex
	moved := make(chan struct{}, 1)
	// stale marks the services that need another read.
	stale := make([]bool, len(workers))
	for i, worker := range workers {
		stale[i] = true
		following.Go(func() {
			worker.FollowTasks(ctx, cfg, func() {
				mu.Lock()
				stale[i] = true
				mu.Unlock()
				told(moved)
			})
		})
	}
	lists := make([][]Task, len(workers))
	for {
		mu.Lock()
		due := slices.Clone(stale)
		clear(stale)
		mu.Unlock()
		for i, worker := range workers {
			if due[i] {
				lists[i] = tasksOf(worker, cfg)
			}
		}
		if err := look(newest(lists)); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-moved:
		}
	}
}

// FollowTask calls look with the job id at once and again each time it may have changed, until it no longer runs or ctx ends, which returns
// nil, or look returns an error, which FollowTask returns. It returns NotFound once the service no longer has the job. agent has the same
// meaning as for Tasks.
func (r *Runner) FollowTask(ctx context.Context, cfg *config.Config, owner, id string, agent bool, look func(t Task) error) error {
	worker, t, err := r.holder(cfg, owner, id, agent)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var following sync.WaitGroup
	defer following.Wait()
	defer cancel()
	moved := make(chan struct{}, 1)
	following.Go(func() { worker.FollowTasks(ctx, cfg, func() { told(moved) }) })
	for {
		if err := look(t); err != nil {
			return err
		}
		if t.State != TaskRunning {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-moved:
		}
		if t, err = worker.Task(cfg, t.ID); err != nil {
			return err
		}
		t = owned(worker, t)
	}
}
