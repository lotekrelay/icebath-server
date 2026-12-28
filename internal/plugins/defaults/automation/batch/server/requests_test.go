package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	batchconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/batch/config"
	batchrunner "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/batch/runner"
	batchserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	runnerserver "github.com/lotekrelay/icebath-server/v2/internal/runner/server"
	runnerslash "github.com/lotekrelay/icebath-server/v2/internal/runner/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/status"
	"github.com/lotekrelay/icebath-server/v2/internal/surface"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/trajectories"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	batchv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	trajectoriesv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/trajectories/v1"
)

// owner is the service that holds the batches.
const owner = batchserver.Service

// lasting is an agent driver that keeps its runs going until they are stopped.
type lasting struct{}

func (lasting) Sources() []runner.Source { return nil }

func (lasting) Drive(ctx context.Context, _ *runner.Run) (runner.Reply, error) {
	<-ctx.Done()
	return runner.Reply{Stopped: true}, nil
}

func (lasting) Note(context.Context, string, string) error { return nil }

func (lasting) Idle(string) bool { return true }

// desk serves BatchService and RunnerService over the batches in the profiles default and helper, wired the same way the plugin does it,
// and calls them from a window in default.
type desk struct {
	cfg     *config.Config
	srv     *server.Server
	host    *runner.Runner
	batches *batchserver.Batches
	rpc     batchv1connect.BatchServiceClient
	jobs    runnerv1connect.RunnerServiceClient
	// dataset has one prompt
	dataset string
}

// opened returns a desk with its batches service running. Without a driver every row fails at once.
func opened(t *testing.T, drivers ...runner.Registrant) *desk {
	t.Helper()
	dir := fsx.Written(t.TempDir())
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	batchconfig.Register(cfg, batchserver.Choices)
	toolset := tools.New(cfg, nil)
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, nil)
	for _, driver := range drivers {
		host.Register(driver)
	}
	srv := server.New(cfg)
	batches := batchserver.Register(&srv.Registry, cfg, host, &toolset.Registry, nil, &trajectories.Registry{})
	batchrunner.Register(&host.Registry, batches)
	runnerserver.Register(srv, cfg, host)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "helper"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host.Serve()
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() {
		defer close(over)
		_ = batches.Start(ctx, host)
	}()
	t.Cleanup(func() {
		cancel()
		<-over
		host.Close()
		stores.Close()
		srv.Close()
		cfg.Close()
	})
	conn := client.InProcess(srv.Services, client.NewIdentity("default"))
	d := &desk{cfg: cfg, srv: srv, host: host, batches: batches, rpc: batchv1connect.NewBatchServiceClient(conn),
		jobs: runnerv1connect.NewRunnerServiceClient(conn), dataset: filepath.Join(dir, "prompts.jsonl")}
	if err := os.WriteFile(d.dataset, []byte(`{"prompt":"First prompt."}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The service takes batches once Start runs.
	profile := cfg.In("default")
	d.until(t, "the batches service to start", func() bool {
		_, err := batches.Begin(profile, batchserver.Options{Name: "ready", Dataset: d.dataset, Restricted: true})
		if err != nil && !errors.Is(err, batchserver.ErrDown) {
			t.Fatal(err)
		}
		return err == nil
	})
	if _, err := batches.Remove(t.Context(), profile, "ready"); err != nil {
		t.Fatal(err)
	}
	return d
}

// until waits until met returns true.
func (d *desk) until(t *testing.T, what string, met func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !met(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// kept writes the record for a batch in profile that does not run anywhere, and returns its folder.
func (d *desk) kept(t *testing.T, profile string, record batchserver.Record) string {
	t.Helper()
	record.Dataset, record.Size, record.Workers, record.Restricted, record.Speed = d.dataset, 1, 1, true, "normal"
	folder := filepath.Join(batchserver.Folder(d.cfg.In(profile)), record.Name)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.Replace(filepath.Join(folder, "batch.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return folder
}

// listed returns the batches RunnerService.Jobs lists for profile.
func (d *desk) listed(t *testing.T, profile string) []*runnerv1.Job {
	t.Helper()
	answer, err := d.jobs.Jobs(t.Context(), &runnerv1.JobsRequest{Profile: profile, Owner: owner})
	if err != nil {
		t.Fatalf("Jobs for %s: %v", profile, err)
	}
	return answer.GetJobs()
}

// one returns the job for the batch name in the default profile.
func (d *desk) one(t *testing.T, name string) *runnerv1.Job {
	t.Helper()
	for _, job := range d.listed(t, "default") {
		if job.GetId() == name {
			return job
		}
	}
	t.Fatalf("Jobs does not list batch %s", name)
	return nil
}

func (d *desk) stop(t *testing.T, name, request string) (*runnerv1.StopJobResponse, error) {
	return d.jobs.StopJob(t.Context(), &runnerv1.StopJobRequest{Profile: "default", Owner: owner, Id: name, RequestId: request})
}

func (d *desk) resume(t *testing.T, name, request string) (*runnerv1.ResumeJobResponse, error) {
	return d.jobs.ResumeJob(t.Context(), &runnerv1.ResumeJobRequest{Profile: "default", Owner: owner, Id: name, RequestId: request})
}

func (d *desk) remove(t *testing.T, name, request string) (*runnerv1.RemoveJobResponse, error) {
	return d.jobs.RemoveJob(t.Context(), &runnerv1.RemoveJobRequest{Profile: "default", Owner: owner, Id: name, RequestId: request})
}

// fact returns the value that job gives for the fact key.
func fact(job *runnerv1.Job, key string) string {
	for _, each := range job.GetFacts() {
		if each.GetKey() == key {
			return each.GetValue()
		}
	}
	return ""
}

// full returns the batch that job carries as its record, and verifies that the job and its facts say the same numbers.
func full(t *testing.T, job *runnerv1.Job) *batchv1.Batch {
	t.Helper()
	batch, ok := client.RecordOf[batchv1.Batch](job)
	if !ok {
		t.Fatalf("job %v carries no batch as its record", job)
	}
	if batch.GetOptions().GetName() != job.GetId() || batch.GetState() != job.GetState() || int64(batch.GetTotal()) != job.GetTotal() ||
		int64(batch.GetDone()+batch.GetDiscarded()+batch.GetFailed()+batch.GetSkipped()) != job.GetDone() ||
		batch.GetHere() != job.GetStoppable() || slices.Contains(batch.GetActions(), batchserver.ActionContinue) != job.GetResumable() {
		t.Errorf("the record %v differs from its job %v", batch, job)
	}
	numbers := map[string]float64{"batch_size": float64(batch.GetOptions().GetBatchSize()), "workers": float64(batch.GetOptions().GetWorkers()),
		"completed": float64(batch.GetDone()), "discarded": float64(batch.GetDiscarded()), "failed": float64(batch.GetFailed()),
		"running": float64(batch.GetRunning()), "skipped": float64(batch.GetSkipped()), "batches": float64(batch.GetBatches()),
		"batches_done": float64(batch.GetBatchesDone()), "usage.input": float64(batch.GetUsage().GetInput()),
		"usage.output": float64(batch.GetUsage().GetOutput()), "usage.cache_read": float64(batch.GetUsage().GetCacheRead()),
		"usage.cache_write": float64(batch.GetUsage().GetCacheWrite()), "usage.reasoning": float64(batch.GetUsage().GetReasoning()),
		"usage.api_calls": float64(batch.GetUsage().GetApiCalls()), "usage.cost": batch.GetUsage().GetCost()}
	seen := 0
	for _, each := range job.GetFacts() {
		want, counted := numbers[each.GetKey()]
		if !counted {
			if each.Number != nil {
				t.Errorf("fact %v has a number, want only its words", each)
			}
			continue
		}
		seen++
		said, err := strconv.ParseFloat(each.GetValue(), 64)
		if err != nil || said != want || each.Number == nil || each.GetNumber() != want || each.GetUnit() == "" {
			t.Errorf("fact %v, want the %v in the record with its unit", each, want)
		}
	}
	if seen != len(numbers) {
		t.Errorf("the facts %v give %d of the record's %d numbers", job.GetFacts(), seen, len(numbers))
	}
	return batch
}

// ids returns the IDs of jobs in order.
func ids(jobs []*runnerv1.Job) []string {
	out := make([]string, len(jobs))
	for i, job := range jobs {
		out[i] = job.GetId()
	}
	return out
}

// TestABatchIsAJobInTheListOfEveryService verifies that RunnerService lists a profile's batches newest first, among the jobs from every
// service. Each has its state, how it ended, its rows as progress, its counts, usage and files as facts, and exactly the actions it takes.
// Each also carries the batch as its record, with the same numbers. It also verifies that BatchService.Get and FollowJob answer the same
// job, that Get gives the batch typed, and that StartOptions gives the choices for a new batch.
func TestABatchIsAJobInTheListOfEveryService(t *testing.T) {
	d := opened(t)
	started := time.Now().Add(-time.Hour)
	named := func(name string) batchserver.Options { return batchserver.Options{Name: name} }
	folder := d.kept(t, "default", batchserver.Record{Options: named("complete"), State: batchserver.Done, Started: started,
		Ended: started.Add(time.Minute), Total: 6, Done: 3, Discarded: 1, Skipped: 2, Batches: 4, BatchesDone: 4,
		Usage: batchserver.Usage{Input: 1200, Output: 300, Calls: 4, Cost: 0.5}, Trajectories: "/data/trajectories.jsonl", Compression: "c-1"})
	d.kept(t, "default", batchserver.Record{Options: named("retriable"), State: batchserver.Done, Started: started.Add(-time.Minute),
		Ended: started, Total: 5, Done: 3, Failed: 2})
	d.kept(t, "default", batchserver.Record{Options: named("halted"), State: batchserver.Stopped, Started: started.Add(-2 * time.Minute),
		Ended: started, Reason: "Stopped by user.", Total: 5, Done: 2})
	d.kept(t, "default", batchserver.Record{Options: named("broken"), State: batchserver.Failed, Started: started.Add(-3 * time.Minute),
		Ended: started, Reason: "The dataset is empty."})
	// A record that says running without its lock held was left by a process that exited.
	d.kept(t, "default", batchserver.Record{Options: named("orphan"), State: batchserver.Running, Started: started.Add(-4 * time.Minute),
		Total: 5, Done: 1})
	every, err := d.jobs.Jobs(t.Context(), &runnerv1.JobsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(every.GetJobs()), []string{"complete", "retriable", "halted", "broken", "orphan"}; !slices.Equal(got, want) {
		t.Fatalf("the jobs from every service = %v, want %v", got, want)
	}
	for _, want := range []struct {
		name, state, detail, failure string
		done, total                  int64
		resumable                    bool
	}{
		{name: "complete", state: "done", done: 6, total: 6},
		{name: "retriable", state: "done", detail: "2 rows failed. Resume the batch to run them again.", done: 5, total: 5, resumable: true},
		{name: "halted", state: "stopped", detail: "Stopped by user.", done: 2, total: 5, resumable: true},
		{name: "broken", state: "failed", failure: "The dataset is empty.", resumable: true},
		{name: "orphan", state: "cut", detail: "The running process exited before the batch finished.", done: 1, total: 5, resumable: true},
	} {
		job := d.one(t, want.name)
		full(t, job)
		if job.GetOwner() != owner || job.GetOwnerTitle() != "Batches" || job.GetTitle() != want.name || job.GetKind() != "run" ||
			job.GetState() != want.state || job.GetDetail() != want.detail || job.GetError() != want.failure {
			t.Errorf("job for batch %s = %v, want it %s with detail %q and error %q", want.name, job, want.state, want.detail, want.failure)
		}
		if job.GetDone() != want.done || job.GetTotal() != want.total || job.GetUnit() != "rows" {
			t.Errorf("progress for batch %s = %d of %d %s, want %d of %d rows", want.name, job.GetDone(), job.GetTotal(), job.GetUnit(),
				want.done, want.total)
		}
		if job.GetStoppable() || job.GetPauses() || job.GetResumable() != want.resumable || !job.GetRemovable() || job.GetDeletes() == "" {
			t.Errorf("actions for batch %s = stop %v, pause %v, resume %v, remove %v deleting %q, want only resume %v and remove",
				want.name, job.GetStoppable(), job.GetPauses(), job.GetResumable(), job.GetRemovable(), job.GetDeletes(), want.resumable)
		}
	}
	complete := d.one(t, "complete")
	for key, want := range map[string]string{"dataset": d.dataset, "toolsets": "none", "completed": "3", "discarded": "1", "failed": "0",
		"running": "0", "skipped": "2", "batches": "4", "batches_done": "4", "usage.input": "1200", "usage.output": "300",
		"usage.api_calls": "4", "usage.cost": "0.5", "folder": folder, "trajectories": "/data/trajectories.jsonl", "compression": "c-1"} {
		if got := fact(complete, key); got != want {
			t.Errorf("fact %s for the complete batch = %q, want %q", key, got, want)
		}
	}
	batch := full(t, complete)
	if batch.GetTotal() != 6 || batch.GetDone() != 3 || batch.GetDiscarded() != 1 || batch.GetFailed() != 0 || batch.GetSkipped() != 2 ||
		batch.GetBatches() != 4 || batch.GetBatchesDone() != 4 || batch.GetHere() {
		t.Errorf("counts in the complete batch = %v, want the ones in its record file", batch)
	}
	if usage := batch.GetUsage(); usage.GetInput() != 1200 || usage.GetOutput() != 300 || usage.GetApiCalls() != 4 || usage.GetCost() != 0.5 {
		t.Errorf("usage of the complete batch = %v, want 1200 and 300 tokens, 4 calls and a cost of 0.5", usage)
	}
	if batch.GetFolder() != folder || batch.GetTrajectories() != "/data/trajectories.jsonl" || batch.GetCompression() != "c-1" ||
		!slices.Equal(batch.GetActions(), []string{batchserver.ActionRemove}) {
		t.Errorf("the complete batch = %v, want its files, its compression and only its removal", batch)
	}
	read, err := d.rpc.Get(t.Context(), &batchv1.GetRequest{Profile: "default", Name: "complete"})
	if err != nil || !proto.Equal(read.GetJob(), complete) || !proto.Equal(read.GetBatch(), batch) ||
		read.GetOptions().GetDataset() != d.dataset {
		t.Errorf("Get = %v, %v, want the job RunnerService lists, the batch in full and its options", read, err)
	}
	stream, err := d.jobs.FollowJob(t.Context(), &runnerv1.JobRequest{Profile: "default", Owner: owner, Id: "complete"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if followed, err := stream.Receive(); err != nil || !proto.Equal(followed, complete) {
		t.Errorf("FollowJob = %v, %v, want the job that Jobs lists", followed, err)
	}
	if other, ok := client.RecordOf[trajectoriesv1.Job](complete); ok {
		t.Errorf("a batch read as a compression = %v, want it refused", other)
	}
	offered, err := d.rpc.StartOptions(t.Context(), &batchv1.StartOptionsRequest{Profile: "default"})
	if err != nil || offered.GetDefaults().GetBatchSize() != 10 || !slices.ContainsFunc(offered.GetDistributions(),
		func(each *batchv1.Distribution) bool {
			return each.GetName() == offered.GetDefaults().GetDistribution()
		}) {
		t.Errorf("StartOptions = %v, %v, want the settings and the distribution they name", offered, err)
	}
}

// TestARunningBatchStopsResumesAndGoesAsAJob verifies that a batch Start began runs as a job that StopJob stops, keeping its rows for
// ResumeJob, that ResumeJob refuses it while it runs, that StopJob refuses it once it stopped, and that RemoveJob on the running batch
// stops it and deletes its folder. Each call sent again with its request ID gets the first answer and does nothing twice, while a removal
// with another request ID or none finds the batch gone.
func TestARunningBatchStopsResumesAndGoesAsAJob(t *testing.T) {
	d := opened(t, lasting{})
	begun, err := d.rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default",
		Options: &batchv1.Options{Name: "demo", Dataset: d.dataset, Restricted: true}})
	if err != nil {
		t.Fatal(err)
	}
	if job := begun.GetJob(); job.GetId() != "demo" || job.GetOwner() != owner || job.GetState() != "running" {
		t.Fatalf("Start = %v, want the running job for batch demo", job)
	}
	if batch := begun.GetBatch(); !proto.Equal(batch, full(t, begun.GetJob())) || batch.GetState() != batchserver.Running || !batch.GetHere() ||
		batch.GetOptions().GetDataset() != d.dataset || !slices.Contains(batch.GetActions(), batchserver.ActionStop) {
		t.Fatalf("the typed batch from Start = %v, want the job's record, running here", batch)
	}
	running := func(job *runnerv1.Job) bool {
		return job.GetState() == "running" && job.GetStoppable() && job.GetPauses() && !job.GetResumable() && job.GetRemovable()
	}
	d.until(t, "the row to run", func() bool { return fact(d.one(t, "demo"), "running") == "1" })
	if job := d.one(t, "demo"); !running(job) || job.GetTotal() != 1 || job.GetDone() != 0 || full(t, job).GetRunning() != 1 {
		t.Fatalf("job for the running batch = %v, want it stoppable, pausing and removable at 0 of 1 rows", job)
	}
	if _, err := d.resume(t, "demo", ""); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("ResumeJob on a running batch = %v, want FailedPrecondition", err)
	}
	halted, err := d.stop(t, "demo", "halt-1")
	if err != nil || halted.GetDone() != "Stopped batch demo. Continue it to run remaining rows." {
		t.Fatalf("StopJob = %v, %v, want the batch stopped", halted, err)
	}
	if job := halted.GetJob(); job.GetState() != "stopped" || job.GetDetail() != "Stopped by user." || job.GetStoppable() ||
		!job.GetResumable() || !job.GetRemovable() || full(t, job).GetReason() != "Stopped by user." {
		t.Fatalf("job for the stopped batch = %v, want it resumable and removable", job)
	}
	if again, err := d.stop(t, "demo", "halt-1"); err != nil || !proto.Equal(again, halted) {
		t.Fatalf("a stop sent again answered %v, %v, want %v", again, err, halted)
	}
	if _, err := d.stop(t, "demo", "halt-2"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("StopJob on a stopped batch = %v, want FailedPrecondition", err)
	}
	resumed, err := d.resume(t, "demo", "on-1")
	if err != nil || !running(resumed.GetJob()) || !full(t, resumed.GetJob()).GetHere() {
		t.Fatalf("ResumeJob = %v, %v, want the batch running again", resumed, err)
	}
	if again, err := d.resume(t, "demo", "on-1"); err != nil || !proto.Equal(again, resumed) {
		t.Fatalf("a resume sent again answered %v, %v, want %v", again, err, resumed)
	}
	folder := fact(d.one(t, "demo"), "folder")
	removed, err := d.remove(t, "demo", "drop-1")
	if err != nil || !strings.HasPrefix(removed.GetDone(), "Removed batch demo ") {
		t.Fatalf("RemoveJob on the running batch = %v, %v, want it stopped and removed", removed, err)
	}
	if fsx.Exists(folder) || d.batches.Here(d.cfg.In("default"), "demo") {
		t.Errorf("RemoveJob left the batch's folder or its run")
	}
	if again, err := d.remove(t, "demo", "drop-1"); err != nil || !proto.Equal(again, removed) {
		t.Fatalf("a remove sent again answered %v, %v, want %v", again, err, removed)
	}
	for _, request := range []string{"drop-2", ""} {
		if _, err := d.remove(t, "demo", request); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("RemoveJob on the gone batch with request ID %q = %v, want NotFound", request, err)
		}
	}
	if left := d.listed(t, "default"); len(left) != 0 {
		t.Errorf("Jobs after the removal = %v, want an empty list", left)
	}
}

// TestAResumeSentAgainRunsTheBatchOnce verifies that a resume sent again with the same request ID gets the first answer without running the
// batch again, while another request ID and no request ID each run it again.
func TestAResumeSentAgainRunsTheBatchOnce(t *testing.T) {
	d := opened(t)
	d.kept(t, "default", batchserver.Record{Options: batchserver.Options{Name: "demo"}, State: batchserver.Stopped,
		Started: time.Now().Add(-time.Hour)})
	resume := func(request string) *runnerv1.ResumeJobResponse {
		t.Helper()
		resumed, err := d.resume(t, "demo", request)
		if err != nil {
			t.Fatalf("ResumeJob with request ID %q: %v", request, err)
		}
		d.until(t, "the batch to end", func() bool { return !d.batches.Here(d.cfg.In("default"), "demo") })
		return resumed
	}
	started := func() time.Time { return d.one(t, "demo").GetStarted().AsTime() }
	first := resume("on-1")
	ran := started()
	if again := resume("on-1"); !proto.Equal(again, first) || !started().Equal(ran) {
		t.Fatalf("a resume sent again answered %v and ran the batch from %v, want %v and the run from %v", again, started(), first, ran)
	}
	for _, request := range []string{"on-2", ""} {
		before := started()
		resume(request)
		if started().Equal(before) {
			t.Fatalf("a resume with request ID %q did not run the batch again", request)
		}
	}
}

// TestResumeJobRefusesACompleteBatchAndKeepsItsRecord verifies that ResumeJob refuses a batch with nothing left to run with
// FailedPrecondition, in the same sentence as Continue, and leaves its record unchanged.
func TestResumeJobRefusesACompleteBatchAndKeepsItsRecord(t *testing.T) {
	d := opened(t)
	folder := d.kept(t, "default", batchserver.Record{Options: batchserver.Options{Name: "demo"}, State: batchserver.Done,
		Started: time.Now().Add(-time.Hour), Total: 4, Done: 4})
	before, err := os.ReadFile(filepath.Join(folder, "batch.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.resume(t, "demo", ""); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "Batch demo is complete. Remove it or start another.") {
		t.Fatalf("ResumeJob on a complete batch = %v, want FailedPrecondition saying it is complete", err)
	}
	after, err := os.ReadFile(filepath.Join(folder, "batch.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || d.batches.Here(d.cfg.In("default"), "demo") {
		t.Fatalf("a refused ResumeJob changed the batch record:\n%s\nwant\n%s", after, before)
	}
}

// TestResumingABatchIsHeldAsStartingOne verifies that starting a batch and resuming one lower a protection, that stopping and removing one
// do not, that the approvals guard knows both calls, and that a process the agent started may read the batches.
func TestResumingABatchIsHeldAsStartingOne(t *testing.T) {
	d := opened(t)
	d.kept(t, "default", batchserver.Record{Options: batchserver.Options{Name: "demo"}, State: batchserver.Stopped, Started: time.Now()})
	cfg := d.cfg.In("default")
	for action, want := range map[runner.TaskAction]bool{runner.StopsTask: false, runner.ResumesTask: true, runner.RemovesTask: false} {
		for _, service := range []string{owner, ""} {
			if got := d.host.HoldsTask(cfg, service, "demo", action); got != want {
				t.Errorf("HoldsTask(%q, demo, %s) = %v, want %v", service, action, got, want)
			}
		}
	}
	guarded := d.srv.Guarding(server.CanLower)
	for _, procedure := range []string{batchv1connect.BatchServiceStartProcedure, runnerv1connect.RunnerServiceResumeJobProcedure} {
		if !slices.Contains(guarded, procedure) {
			t.Errorf("Guarding(CanLower) = %v, want %s among them", guarded, procedure)
		}
	}
	if seen, err := d.host.Tasks(cfg, owner, true); err != nil || len(seen) != 1 || seen[0].ID != "demo" {
		t.Errorf("the batches visible to a process the agent started = %v, %v, want demo", seen, err)
	}
}

// TestAProfileSeesItsOwnBatchesAlone verifies that Jobs lists the batches of the profile asked for, that an action on a batch of another
// profile finds none, and that a connection held to one profile gets the batches of that profile and is refused any other.
func TestAProfileSeesItsOwnBatchesAlone(t *testing.T) {
	d := opened(t)
	for profile, name := range map[string]string{"default": "mine", "helper": "theirs"} {
		d.kept(t, profile, batchserver.Record{Options: batchserver.Options{Name: name}, State: batchserver.Stopped, Started: time.Now()})
	}
	for profile, want := range map[string]string{"default": "mine", "helper": "theirs"} {
		if got := ids(d.listed(t, profile)); !slices.Equal(got, []string{want}) {
			t.Errorf("Jobs for %s = %v, want only %s", profile, got, want)
		}
	}
	if _, err := d.remove(t, "theirs", ""); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("RemoveJob on another profile's batch = %v, want NotFound", err)
	}
	hosted, err := d.srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	scoped := func(body string) (int, string) {
		t.Helper()
		var issued server.TicketAnswer
		if err := server.Query(t.Context(), d.cfg.Dir(), server.VerbTicket, server.TicketAsk{Profile: "helper", Instance: d.srv.Instance(),
			Purpose: server.PurposeInteractive, Scope: server.ScopeProfile}, &issued); err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://"+hosted.Address()+runnerv1connect.RunnerServiceJobsProcedure, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(server.TicketHeader, issued.Ticket)
		request.Header.Set(server.ProfileHeader, "helper")
		response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		said, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(said)
	}
	if status, said := scoped(`{"owner":"batches"}`); status != http.StatusOK || !strings.Contains(said, `"theirs"`) ||
		strings.Contains(said, `"mine"`) {
		t.Errorf("Jobs over a connection held to helper = %d %s, want only its own batch", status, said)
	}
	if status, said := scoped(`{"owner":"batches","profile":"default"}`); status != http.StatusForbidden || strings.Contains(said, `"mine"`) {
		t.Errorf("Jobs for default over a connection held to helper = %d %s, want it refused", status, said)
	}
}

// silent never reports a status.
type silent struct{}

func (silent) Sections(context.Context, status.Ask) []status.Section { return nil }

// TestRunsCommandActsOnBatches verifies that /runs lists a batch, resumes, pauses and removes it, and that a chat sender limited to some
// commands, or one that asks for another profile, cannot change it.
func TestRunsCommandActsOnBatches(t *testing.T) {
	d := opened(t, lasting{})
	folder := d.kept(t, "default", batchserver.Record{Options: batchserver.Options{Name: "demo"}, State: batchserver.Stopped,
		Started: time.Now().Add(-time.Hour)})
	host := slash.New()
	runnerslash.Viewing(host, d.host, silent{})
	cfg := d.cfg.In("default")
	commands := host.Commands(cfg)
	at := slices.IndexFunc(commands, func(each slash.Command) bool { return each.Name == "runs" })
	runs := func(platform, argument string, allowed ...string) (string, error) {
		return commands[at].Run(t.Context(), &slash.Call{Config: cfg, Argument: argument, Platform: platform, Commands: allowed})
	}
	for _, verb := range []string{"pause", "resume", "remove"} {
		if _, err := runs("telegram", verb+" demo", "runs"); err == nil || !strings.Contains(err.Error(), "Only command admins") {
			t.Errorf("/runs %s demo from a limited chat sender = %v, want it refused", verb, err)
		}
		if _, err := runs("telegram", "@helper "+verb+" demo"); err == nil || !strings.Contains(err.Error(), "the chat's own profile") {
			t.Errorf("/runs @helper %s demo from a chat = %v, want it refused", verb, err)
		}
	}
	if said, err := runs(surface.Web, "jobs batches"); err != nil || !strings.HasPrefix(said, "demo: Batches, run demo, stopped.") ||
		!strings.Contains(said, "/runs resume demo") || !strings.Contains(said, "/runs remove demo deletes its output files") {
		t.Errorf("/runs jobs batches = %q, %v, want demo stopped, and its actions", said, err)
	}
	if said, err := runs(surface.Web, "resume demo"); err != nil || said != "Job demo runs again: demo." {
		t.Fatalf("/runs resume demo = %q, %v", said, err)
	}
	if said, err := runs(surface.Web, "pause demo"); err != nil || !strings.HasPrefix(said, "Stopped batch demo.") {
		t.Fatalf("/runs pause demo = %q, %v", said, err)
	}
	if said, err := runs(surface.Web, "remove demo"); err != nil || !strings.HasPrefix(said, "Removed batch demo ") || fsx.Exists(folder) {
		t.Fatalf("/runs remove demo = %q, %v, want its folder gone", said, err)
	}
}

// TestWatchJobsSendsBatchesOnceEachTimeTheyChange verifies that WatchJobs sends the batches at once and again after each change, including
// a change by another process, and stays quiet when a wake changes nothing.
func TestWatchJobsSendsBatchesOnceEachTimeTheyChange(t *testing.T) {
	d := opened(t)
	record := batchserver.Record{Options: batchserver.Options{Name: "demo"}, State: batchserver.Stopped, Started: time.Now().Add(-time.Hour)}
	folder := d.kept(t, "default", record)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := d.jobs.WatchJobs(ctx, &runnerv1.JobsRequest{Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := first.GetJobs(); len(got) != 1 || got[0].GetState() != "stopped" || got[0].GetDetail() != "" ||
		full(t, got[0]).GetReason() != "" {
		t.Fatalf("first WatchJobs answer = %v, want the stopped batch demo", got)
	}
	// Another process saving the batch reaches the stream through its record file.
	record.Reason = "Stopped by user."
	d.kept(t, "default", record)
	second, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := second.GetJobs(); len(got) != 1 || got[0].GetDetail() != "Stopped by user." ||
		full(t, got[0]).GetReason() != "Stopped by user." {
		t.Fatalf("second WatchJobs answer = %v, want demo stopped by the user", got)
	}
	// Saving the same record again wakes the stream and changes nothing, so the next answer is the removal.
	d.kept(t, "default", record)
	time.Sleep(time.Second)
	if _, err := d.remove(t, "demo", ""); err != nil {
		t.Fatal(err)
	}
	third, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := third.GetJobs(); len(got) != 0 || fsx.Exists(folder) {
		t.Fatalf("third WatchJobs answer = %v, want an empty list (an unchanged answer was sent again)", got)
	}
}
