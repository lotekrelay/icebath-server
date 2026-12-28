package server

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	batchv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Service is the runner service that runs batches, and serviceTitle is its display name.
const (
	Service      = "batches"
	serviceTitle = "Batches"
)

// countsRows is the unit for the progress of batches.
const countsRows = "rows"

// phases gives the display label for each ended batch state.
var phases = map[string]string{Done: "Done", Stopped: "Stopped", Cut: "Cut off", Failed: "Failed"}

// Task returns a batch record from cfg's profile as a background job for the service. The job ID is the batch name. The progress counts the
// rows that need no more work in the current run, whichever way they ended.
func (b *Batches) Task(cfg *config.Config, record *Record) runner.Task {
	t, _ := b.current(cfg, record)
	return t
}

// current returns a batch record from cfg's profile in its current state, as a background job and in full. The background job carries the
// full batch as its record.
func (b *Batches) current(cfg *config.Config, record *Record) (runner.Task, *batchv1.Batch) {
	here := b.Here(cfg, record.Name)
	if record.State == Running && !here {
		// The run may have ended since record was read, so only a record read again says that another process runs the batch.
		if now, err := b.Record(cfg, record.Name); err == nil {
			record, here = now, b.Here(cfg, record.Name)
		}
	}
	// A run leaves the running list a moment after its record says how it ended. By then nothing runs the batch.
	here = here && record.State == Running
	actions := Actions(record, here)
	batch := &batchv1.Batch{Options: protoOptions(record.Options), State: record.State, Started: stamp(record.Started),
		Ended: stamp(record.Ended), Reason: record.Reason, Total: int32(record.Total), Done: int32(record.Done),
		Discarded: int32(record.Discarded), Failed: int32(record.Failed), Running: int32(len(b.Running(cfg, record.Name))),
		Skipped: int32(record.Skipped), Batches: int32(record.Batches), BatchesDone: int32(record.BatchesDone), Usage: protoUsage(record.Usage),
		Folder: record.Folder, Here: here, Trajectories: record.Trajectories, Compressed: record.Compressed, Compression: record.Compression,
		Actions: actions, Model: cmp.Or(record.Model, record.Ran)}
	stoppable := slices.Contains(actions, ActionStop)
	t := runner.Task{ID: record.Name, Owner: Service, OwnerTitle: serviceTitle, Kind: "run", Title: record.Name, State: record.State,
		Phase: phases[record.State], Done: int64(record.Done + record.Discarded + record.Failed + record.Skipped), Total: int64(record.Total),
		Counts: countsRows, Started: record.Started, Ended: record.Ended, Stoppable: stoppable, Pauses: stoppable,
		Resumable: slices.Contains(actions, ActionContinue), Removable: slices.Contains(actions, ActionRemove),
		Deletes: "its output files and its rows' sessions", Facts: facts(batch), Record: batch}
	switch record.State {
	case Running:
		t.Phase = "Running rows"
		if !here {
			t.Detail = "Another icebath process runs the batch, so it can be stopped only there."
		}
	case Failed:
		t.Error = record.Reason
	case Done:
		if record.Failed > 0 {
			t.Detail = strs.Count(record.Failed, "row") + " failed. Resume the batch to run them again."
		}
	default:
		t.Detail = record.Reason
	}
	return t, batch
}

// facts returns what batch says about its main options, its rows by state, its sub-batches, its usage and its files.
func facts(batch *batchv1.Batch) []runner.Fact {
	const subBatches = "sub-batches"
	var out []runner.Fact
	text := func(key, title, value string) {
		if value != "" {
			out = append(out, runner.Fact{Key: key, Title: title, Value: value})
		}
	}
	o, u := batch.GetOptions(), batch.GetUsage()
	text("dataset", "Dataset", o.GetDataset())
	if o.GetRestricted() {
		text("toolsets", "Toolsets", cmp.Or(strings.Join(o.GetToolsets(), ", "), "none"))
	} else {
		text("distribution", "Distribution", o.GetDistribution())
	}
	text("provider", "Provider", o.GetProvider())
	text("model", "Model", batch.GetModel())
	text("effort", "Reasoning effort", o.GetEffort())
	text("speed", "Speed", o.GetSpeed())
	out = append(out,
		runner.Numbered("batch_size", "Rows per sub-batch", o.GetBatchSize(), countsRows),
		runner.Numbered("workers", "Workers", o.GetWorkers(), "workers"),
		runner.Numbered("completed", "Rows completed", batch.GetDone(), countsRows),
		runner.Numbered("discarded", "Rows discarded", batch.GetDiscarded(), countsRows),
		runner.Numbered("failed", "Rows failed", batch.GetFailed(), countsRows),
		runner.Numbered("running", "Rows running", batch.GetRunning(), countsRows),
		runner.Numbered("skipped", "Rows completed earlier", batch.GetSkipped(), countsRows),
		runner.Numbered("batches", "Sub-batches", batch.GetBatches(), subBatches),
		runner.Numbered("batches_done", "Sub-batches done", batch.GetBatchesDone(), subBatches),
		runner.Numbered("usage.input", "Input tokens", u.GetInput(), runner.CountsTokens),
		runner.Numbered("usage.output", "Output tokens", u.GetOutput(), runner.CountsTokens),
		runner.Numbered("usage.cache_read", "Tokens read from cache", u.GetCacheRead(), runner.CountsTokens),
		runner.Numbered("usage.cache_write", "Tokens written to cache", u.GetCacheWrite(), runner.CountsTokens),
		runner.Numbered("usage.reasoning", "Reasoning tokens", u.GetReasoning(), runner.CountsTokens),
		runner.Numbered("usage.api_calls", "Model calls", u.GetApiCalls(), "calls"),
		runner.Numbered("usage.cost", "Cost in US dollars", u.GetCost(), runner.CountsDollars))
	text("folder", "Folder", batch.GetFolder())
	text("trajectories", "Trajectories", batch.GetTrajectories())
	text("compressed", "Compressed trajectories", batch.GetCompressed())
	text("compression", "Compression job", batch.GetCompression())
	return out
}
