package runner

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/trajectories"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	trajectoriesv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/trajectories/v1"
)

// Service is the name of the runner service that compresses trajectories.
const Service = "trajectories"

// title is the service's display name.
const title = "Trajectories"

// counted is the unit for the jobs' progress and for most of their counts.
const counted = "trajectories"

// look is how often the jobs are read again while the file system does not tell reliably when a job another process runs saves its record.
const look = 2 * time.Second

type holding struct {
	trajectories *trajectories.Trajectories
}

// Register adds the trajectories background service to the runner host.
func Register(host *runner.Runner, tj *trajectories.Trajectories) {
	tj.Bind(host)
	host.Register(holding{trajectories: tj})
}

// Sources returns nil because compression jobs are not agent runs.
func (holding) Sources() []runner.Source {
	return nil
}

func (holding) Service() runner.Service {
	return runner.Service{Name: Service, Title: title, About: "Compresses trajectories to a token budget",
		Limit: trajectories.Stopping, Claims: true}
}

func (h holding) Start(ctx context.Context, _ *runner.Runner) error {
	return h.trajectories.Hold(ctx)
}

func (h holding) Stop(profile string) error {
	return h.trajectories.StopProfile(profile)
}

// Refused adds a Connect code to an error from the trajectories service. The code says what kind of refusal it is.
func Refused(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if _, ok := errors.AsType[*trajectories.StateError](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	switch {
	case errors.Is(err, trajectories.ErrNoJob):
		return connect.NewError(connect.CodeNotFound, err.Error())
	case errors.Is(err, trajectories.ErrDown):
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Options returns o as clients get it.
func Options(o trajectories.Options) *trajectoriesv1.CompressOptions {
	return &trajectoriesv1.CompressOptions{Input: o.Input, Output: o.Output, Tokenizer: o.Tokenizer, Target: int32(o.Target),
		Summary: int32(o.Summary), Sample: o.Sample, Seed: o.Seed, Dry: o.Dry, Model: o.Model}
}

// recorded returns the compression job as clients get it in full. here is whether this process runs it.
func recorded(job *trajectories.Job, here bool) *trajectoriesv1.Job {
	out := &trajectoriesv1.Job{Id: job.ID, Options: Options(job.Options), State: job.State, Started: stamp(job.Started),
		Ended: stamp(job.Ended), Reason: job.Reason, Total: int32(job.Total), Done: int32(job.Done), Compressed: int32(job.Compressed),
		Skipped: int32(job.Skipped), Failed: int32(job.Failed), Timeouts: int32(job.Timeouts), InFlight: int32(job.Flight),
		Summaries: int32(job.Calls), Output: job.Output, MetricsFile: job.MetricsFile, Here: here}
	if a := job.Totals; a != nil {
		ratios, saved := a.Spread()
		out.Metrics = &trajectoriesv1.Metrics{Total: int32(a.Total), Compressed: int32(a.Compressed), Skipped: int32(a.Skipped),
			OverLimit: int32(a.OverLimit), Failed: int32(a.Failed), TokensBefore: a.TokensBefore, TokensAfter: a.TokensAfter,
			TokensSaved: a.TokensSaved, Ratio: a.Ratio(), TurnsBefore: a.TurnsBefore, TurnsAfter: a.TurnsAfter, TurnsRemoved: a.TurnsRemoved,
			AverageRatio: a.AverageRatio(), AverageSaved: a.AverageSaved(), AverageRemoved: a.AverageRemoved(), Summaries: int32(a.Calls),
			SummaryErrors: int32(a.Errors), SuccessRate: a.SuccessRate(), DurationSeconds: a.Seconds, RatioMin: ratios[0], RatioMax: ratios[1],
			RatioMedian: ratios[2], SavedMin: int64(saved[0]), SavedMax: int64(saved[1]), SavedMedian: int64(saved[2])}
	}
	return out
}

// Current returns job in its current state, as a background job and in full. The background job carries the full job as its record. job was
// read a moment ago, so when its run ended since then, Current reads it again. Only a job that still runs in another process is then
// reported that way.
func Current(tj *trajectories.Trajectories, cfg *config.Config, job *trajectories.Job) (runner.Task, *trajectoriesv1.Job) {
	here := tj.Here(cfg, job.ID)
	if job.State == trajectories.Running && !here {
		if now, err := tj.Job(cfg, job.ID); err == nil {
			job, here = now, tj.Here(cfg, job.ID)
		}
	}
	running := job.State == trajectories.Running
	// A run leaves the running list a moment after its record says how it ended. By then nothing runs the job.
	here = here && running
	record := recorded(job, here)
	t := runner.Task{ID: job.ID, Owner: Service, OwnerTitle: title, Kind: "compress", Title: filepath.Base(job.Input), State: job.State,
		Done: int64(job.Done), Total: int64(job.Total), Counts: counted, Started: job.Started, Ended: job.Ended, Stoppable: here, Pauses: here,
		Resumable: !running && job.State != trajectories.Done, Removable: !running || here, Facts: facts(record), Record: record}
	switch {
	case job.State == trajectories.Failed:
		t.Phase, t.Error = "Failed", job.Reason
	case running:
		t.Phase, t.Detail = "Compressing", job.Reason
		if job.Dry {
			t.Phase = "Planning"
		}
		if !here {
			t.Detail = "Another icebath process runs the job, so it can be stopped only there."
		}
	default:
		t.Phase, t.Detail = map[string]string{trajectories.Done: "Done", trajectories.Stopped: "Stopped", trajectories.Cut: "Cut off"}[job.State],
			job.Reason
	}
	return t, record
}

// facts returns what record says about its options, its files, its counts and, once the job is done, what it saved.
func facts(record *trajectoriesv1.Job) []runner.Fact {
	const requests, turns = "requests", "turns"
	var out []runner.Fact
	text := func(key, title, value string) {
		if value != "" {
			out = append(out, runner.Fact{Key: key, Title: title, Value: value})
		}
	}
	o := record.GetOptions()
	text("input", "Input", o.GetInput())
	text("output", "Output", record.GetOutput())
	text("metrics_file", "Metrics file", record.GetMetricsFile())
	text("model", "Summary model", o.GetModel())
	text("tokenizer", "Tokenizer", o.GetTokenizer())
	out = append(out,
		runner.Numbered("target", "Token budget", o.GetTarget(), runner.CountsTokens),
		runner.Numbered("summary", "Summary size", o.GetSummary(), runner.CountsTokens),
		runner.Numbered("sample", "Sample percentage", o.GetSample(), runner.CountsPercent),
		runner.Numbered("seed", "Sample seed", o.GetSeed(), ""))
	text("dry", "Dry run", strconv.FormatBool(o.GetDry()))
	out = append(out,
		runner.Numbered("compressed", "Compressed", record.GetCompressed(), counted),
		runner.Numbered("skipped", "Under budget", record.GetSkipped(), counted),
		runner.Numbered("failed", "Failed", record.GetFailed(), counted),
		runner.Numbered("timeouts", "Timed out", record.GetTimeouts(), counted),
		runner.Numbered("in_flight", "In progress", record.GetInFlight(), counted),
		runner.Numbered("summaries", "Summary requests", record.GetSummaries(), requests))
	m := record.GetMetrics()
	if m == nil {
		return out
	}
	return append(out,
		runner.Numbered("metrics.total", "Trajectories", m.GetTotal(), counted),
		runner.Numbered("metrics.compressed", "Trajectories compressed", m.GetCompressed(), counted),
		runner.Numbered("metrics.skipped", "Trajectories under budget", m.GetSkipped(), counted),
		runner.Numbered("metrics.over_limit", "Trajectories still over budget", m.GetOverLimit(), counted),
		runner.Numbered("metrics.failed", "Trajectories failed", m.GetFailed(), counted),
		runner.Numbered("metrics.tokens_before", "Tokens before", m.GetTokensBefore(), runner.CountsTokens),
		runner.Numbered("metrics.tokens_after", "Tokens after", m.GetTokensAfter(), runner.CountsTokens),
		runner.Numbered("metrics.tokens_saved", "Tokens saved", m.GetTokensSaved(), runner.CountsTokens),
		runner.Numbered("metrics.ratio", "Compression ratio", m.GetRatio(), ""),
		runner.Numbered("metrics.turns_before", "Turns before", m.GetTurnsBefore(), turns),
		runner.Numbered("metrics.turns_after", "Turns after", m.GetTurnsAfter(), turns),
		runner.Numbered("metrics.turns_removed", "Turns removed", m.GetTurnsRemoved(), turns),
		runner.Numbered("metrics.average_ratio", "Average compression ratio", m.GetAverageRatio(), ""),
		runner.Numbered("metrics.average_saved", "Average tokens saved", m.GetAverageSaved(), runner.CountsTokens),
		runner.Numbered("metrics.average_removed", "Average turns removed", m.GetAverageRemoved(), turns),
		runner.Numbered("metrics.summaries", "Summaries requested", m.GetSummaries(), requests),
		runner.Numbered("metrics.summary_errors", "Summaries failed", m.GetSummaryErrors(), requests),
		runner.Numbered("metrics.success_rate", "Summary success rate", m.GetSuccessRate(), ""),
		runner.Numbered("metrics.duration_seconds", "Duration in seconds", m.GetDurationSeconds(), runner.CountsSeconds),
		runner.Numbered("metrics.ratio_min", "Lowest compression ratio", m.GetRatioMin(), ""),
		runner.Numbered("metrics.ratio_max", "Highest compression ratio", m.GetRatioMax(), ""),
		runner.Numbered("metrics.ratio_median", "Median compression ratio", m.GetRatioMedian(), ""),
		runner.Numbered("metrics.saved_min", "Fewest tokens saved", m.GetSavedMin(), runner.CountsTokens),
		runner.Numbered("metrics.saved_max", "Most tokens saved", m.GetSavedMax(), runner.CountsTokens),
		runner.Numbered("metrics.saved_median", "Median tokens saved", m.GetSavedMedian(), runner.CountsTokens))
}

// Tasks returns the compression jobs in cfg's profile, including jobs that run in another icebath process.
func (h holding) Tasks(cfg *config.Config) []runner.Task {
	var out []runner.Task
	for _, job := range h.trajectories.Jobs(cfg) {
		t, _ := Current(h.trajectories, cfg, job)
		out = append(out, t)
	}
	return out
}

func (h holding) Task(cfg *config.Config, id string) (runner.Task, error) {
	job, err := h.trajectories.Job(cfg, id)
	if err != nil {
		return runner.Task{}, Refused(err)
	}
	t, _ := Current(h.trajectories, cfg, job)
	return t, nil
}

// AgentReads reports false: a process the agent started reads none of the trajectories service.
func (holding) AgentReads() bool {
	return false
}

// HoldsTask reports false, because a compression writes only the output that its user chose.
func (holding) HoldsTask(runner.TaskAction) bool {
	return false
}

func (h holding) StopTask(cfg *config.Config, id string) (string, error) {
	said, err := h.trajectories.Stop(cfg, id)
	return said, Refused(err)
}

func (h holding) ResumeTask(cfg *config.Config, id string) (runner.Task, error) {
	job, err := h.trajectories.Continue(cfg, id)
	if err != nil {
		return runner.Task{}, Refused(err)
	}
	t, _ := Current(h.trajectories, cfg, job)
	return t, nil
}

func (h holding) RemoveTask(ctx context.Context, cfg *config.Config, id string) (string, error) {
	said, err := h.trajectories.Remove(ctx, cfg, id)
	return said, Refused(err)
}

// FollowTasks calls moved when this process starts, saves, ends or removes a job in cfg's profile. It also calls moved when the file system
// says that a job record changed, which happens for a job that runs in another process.
func (h holding) FollowTasks(ctx context.Context, cfg *config.Config, moved func()) {
	wake := make(chan struct{}, 1)
	defer h.trajectories.Listen(func(profile string) {
		if profile != cfg.Profile() {
			return
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	})()
	records := fsx.NewWatch()
	defer records.Close()
	for {
		paths := []string{trajectories.JobsFolder(cfg)}
		for _, job := range h.trajectories.Jobs(cfg) {
			paths = append(paths, job.Record())
		}
		records.Set(paths...)
		moved()
		var timer *time.Timer
		var tick <-chan time.Time
		if !records.Trusted() {
			timer = time.NewTimer(look)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-records.Changed():
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}
