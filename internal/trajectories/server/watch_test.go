package server

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lotekrelay/icebath-server/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/models"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	runnerserver "github.com/lotekrelay/icebath-server/v2/internal/runner/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath-server/v2/internal/trajectories"
	trajectoriesaux "github.com/lotekrelay/icebath-server/v2/internal/trajectories/auxiliary"
	trajectoriesrunner "github.com/lotekrelay/icebath-server/v2/internal/trajectories/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/transport"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	trajectoriesv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/trajectories/v1"
)

// controlling serves RunnerService for tj's compression jobs, like the composed server, and returns its client.
func controlling(t *testing.T, cfg *config.Config, tj *trajectories.Trajectories) runnerv1connect.RunnerServiceClient {
	t.Helper()
	srv := server.New(cfg)
	services := runner.New(cfg, nil, &sessions.Registry{}, nil)
	trajectoriesrunner.Register(services, tj)
	runnerserver.Register(srv, cfg, services)
	t.Cleanup(func() {
		services.Close()
		srv.Close()
	})
	return runnerv1connect.NewRunnerServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
}

// compressing starts the trajectories service for a default profile and serves its jobs. input is a one-line trajectory file and tok is a
// word tokenizer, so a dry compression can read the file without a model.
func compressing(t *testing.T) (svc *service, services runnerv1connect.RunnerServiceClient, input, tok string) {
	t.Helper()
	root := fsx.Resolved(t.TempDir())
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(root, "icebath"))
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	ax := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	trajectoriesaux.Register(ax)
	wires := transport.New(cfg)
	creds := credentials.New()
	tk := tokenizers.New(cfg, nil, &wires.Registry, nil)
	tj := trajectories.New(cfg, ax, &providers.Registry, &wires.Registry, &creds.Registry, tk)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tj.Hold(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	if _, err := tj.Begin(t.Context(), cfg, trajectories.Options{}); err == trajectories.ErrDown {
		t.Fatalf("trajectories service did not start: %v", err)
	}
	tok = filepath.Join(root, "tok")
	if err := os.MkdirAll(tok, 0o755); err != nil {
		t.Fatal(err)
	}
	const tokJSON = `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},"model":{"type":"WordLevel","vocab":{"<unk>":0,"hello":1},"unk_token":"<unk>"}}`
	if err := os.WriteFile(filepath.Join(tok, "tokenizer.json"), []byte(tokJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	input = filepath.Join(root, "in.jsonl")
	if err := os.WriteFile(input, []byte(`{"conversations":[{"from":"human","value":"hello"}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, trajectories: tj}, controlling(t, cfg, tj), input, tok
}

// typed returns the compression that job carries as its record, and verifies that the job and its facts agree with it: each numeric
// option, each count and each metric in the record has a fact with the same number, in words and as a number.
func typed(t *testing.T, job *runnerv1.Job) *trajectoriesv1.Job {
	t.Helper()
	record, ok := client.RecordOf[trajectoriesv1.Job](job)
	if !ok {
		t.Fatalf("job %v carries no compression as its record", job)
	}
	if record.GetId() != job.GetId() || record.GetState() != job.GetState() || int64(record.GetTotal()) != job.GetTotal() ||
		int64(record.GetDone()) != job.GetDone() || !proto.Equal(record.GetStarted(), job.GetStarted()) || record.GetHere() != job.GetStoppable() {
		t.Errorf("the record %v differs from its job %v", record, job)
	}
	facts := map[string]*runnerv1.Fact{}
	for _, fact := range job.GetFacts() {
		facts[fact.GetKey()] = fact
	}
	same := func(key string, from protoreflect.Message, field protoreflect.Name) {
		t.Helper()
		var want float64
		switch number := from.Get(from.Descriptor().Fields().ByName(field)).Interface().(type) {
		case int32:
			want = float64(number)
		case int64:
			want = float64(number)
		case float64:
			want = number
		default:
			t.Fatalf("field %s of %s is not a number", field, from.Descriptor().FullName())
		}
		fact := facts[key]
		said, err := strconv.ParseFloat(fact.GetValue(), 64)
		if err != nil || said != want || fact.Number == nil || fact.GetNumber() != want {
			t.Errorf("fact %s = %v, want the %v in the record", key, fact, want)
		}
	}
	for _, field := range []string{"target", "summary", "sample", "seed"} {
		same(field, record.GetOptions().ProtoReflect(), protoreflect.Name(field))
	}
	for _, field := range []string{"compressed", "skipped", "failed", "timeouts", "in_flight", "summaries"} {
		same(field, record.ProtoReflect(), protoreflect.Name(field))
	}
	if input := facts["input"]; input.GetValue() != record.GetOptions().GetInput() || input.Number != nil {
		t.Errorf("fact input = %v, want the path %s without a number", input, record.GetOptions().GetInput())
	}
	metrics := record.GetMetrics()
	if metrics == nil {
		if facts["metrics.total"] != nil {
			t.Errorf("the facts %v have metrics that the record lacks", job.GetFacts())
		}
		return record
	}
	fields := metrics.ProtoReflect().Descriptor().Fields()
	for i := range fields.Len() {
		name := fields.Get(i).Name()
		same("metrics."+string(name), metrics.ProtoReflect(), name)
	}
	for key, unit := range map[string]string{"metrics.total": "trajectories", "metrics.tokens_before": "tokens", "metrics.turns_before": "turns",
		"metrics.duration_seconds": "seconds", "metrics.ratio": ""} {
		if facts[key].GetUnit() != unit {
			t.Errorf("fact %s has the unit %q, want %q", key, facts[key].GetUnit(), unit)
		}
	}
	return record
}

// TestWatchFollowsAJobFromStartToRemoval verifies that RunnerService.WatchJobs first sends the profile's compression jobs. It then sends a
// job when it starts and when it ends, and sends the list without that job once it is removed. FollowJob sends a finished job once and then
// ends. Every job sent carries the compression as its record, with the same numbers as its facts, and TrajectoriesService.Job returns the
// same record to the job's own profile alone. Compress refuses a sample or a size that it does not take with InvalidArgument. StopJob and
// ResumeJob refuse a complete job with FailedPrecondition, and a removed job answers NotFound.
func TestWatchFollowsAJobFromStartToRemoval(t *testing.T) {
	s, services, input, tok := compressing(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const owner = trajectoriesrunner.Service
	stream, err := services.WatchJobs(ctx, &runnerv1.JobsRequest{Profile: "default", Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	received := make(chan *runnerv1.JobsResponse, 64)
	go func() {
		defer close(received)
		for {
			got, err := stream.Receive()
			if err != nil {
				return
			}
			received <- got
		}
	}()
	next := func(what string) []*runnerv1.Job {
		t.Helper()
		select {
		case got, ok := <-received:
			if !ok {
				t.Fatalf("the watch ended before %s", what)
			}
			return got.GetJobs()
		case <-time.After(30 * time.Second):
			t.Fatalf("no message came for %s", what)
		}
		return nil
	}
	if first := next("the jobs"); len(first) != 0 {
		t.Fatalf("first message without a job = %v, want an empty list", first)
	}
	request := func(options *trajectoriesv1.CompressOptions) (*trajectoriesv1.CompressResponse, error) {
		return s.Compress(context.Background(), &trajectoriesv1.CompressRequest{Profile: "default", Options: options})
	}
	for _, bad := range []struct {
		options *trajectoriesv1.CompressOptions
		want    string
	}{
		{&trajectoriesv1.CompressOptions{Input: input, Tokenizer: tok, Dry: true, Sample: 150}, "Sample percentage must be from 0 to 100."},
		{&trajectoriesv1.CompressOptions{Input: input, Tokenizer: tok, Dry: true, Target: -1}, "cannot be negative"},
		{&trajectoriesv1.CompressOptions{Input: input + ".missing", Tokenizer: tok, Dry: true}, "not found"},
	} {
		if _, err := request(bad.options); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("Compress(%v) = %v, want InvalidArgument saying %q", bad.options, err, bad.want)
		}
	}
	answer, err := request(&trajectoriesv1.CompressOptions{Input: input, Tokenizer: tok, Dry: true})
	started := answer.GetJob()
	if err != nil || started.GetOwner() != owner || started.GetId() == "" {
		t.Fatalf("Compress = %v, %v, want a trajectories service job", started, err)
	}
	id := started.GetId()
	if record := answer.GetCompression(); !proto.Equal(record, typed(t, started)) || record.GetOptions().GetInput() != input ||
		!record.GetOptions().GetDry() || record.GetOptions().GetTokenizer() != tok {
		t.Errorf("the typed job from Compress = %v, want the job's record with the options asked for", record)
	}
	var finished *trajectoriesv1.Job
	for {
		jobs := next("the job's end")
		if len(jobs) != 1 || jobs[0].GetId() != id {
			t.Fatalf("jobs while the job ran = %v, want the one job", jobs)
		}
		// The job is removable the whole time, since removing it while it runs stops it first.
		job := jobs[0]
		if !job.GetRemovable() {
			t.Fatalf("job in this process = %v, want it removable", job)
		}
		record := typed(t, job)
		if job.GetState() == trajectories.Done {
			if job.GetTotal() != 1 || job.GetDone() != 1 || job.GetUnit() != "trajectories" || job.GetStoppable() || job.GetResumable() {
				t.Errorf("finished job = %v, want its one trajectory done and nothing left but to remove it", job)
			}
			if record.GetTotal() != 1 || record.GetDone() != 1 || record.GetHere() || record.GetMetrics().GetTotal() != 1 ||
				record.GetMetrics().GetTokensBefore() < 1 {
				t.Errorf("the finished job's record = %v, want its one trajectory done, with its metrics", record)
			}
			finished = record
			break
		}
	}
	named := &runnerv1.JobRequest{Profile: "default", Owner: owner, Id: id}
	followed, err := services.FollowJob(ctx, named)
	if err != nil {
		t.Fatal(err)
	}
	defer followed.Close()
	if job, err := followed.Receive(); err != nil || job.GetId() != id || job.GetState() != trajectories.Done ||
		!proto.Equal(typed(t, job), finished) {
		t.Errorf("FollowJob for a complete job = %v, %v, want the job as it ended", job, err)
	}
	listed, err := services.Jobs(ctx, &runnerv1.JobsRequest{Profile: "default", Owner: owner})
	if err != nil || len(listed.GetJobs()) != 1 || !proto.Equal(typed(t, listed.GetJobs()[0]), finished) {
		t.Errorf("Jobs = %v, %v, want the complete job with its record", listed, err)
	}
	if read, err := s.Job(ctx, &trajectoriesv1.JobRequest{Profile: "default", Id: id}); err != nil || !proto.Equal(read.GetJob(), finished) {
		t.Errorf("Job = %v, %v, want %v", read, err, finished)
	}
	if err := os.MkdirAll(s.config.ProfileDir("helper"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, missing := range []*trajectoriesv1.JobRequest{{Profile: "default", Id: "missing"}, {Profile: "default"},
		{Profile: "helper", Id: id}} {
		if read, err := s.Job(ctx, missing); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("Job(%v) = %v, %v, want NotFound", missing, read, err)
		}
	}
	if job, err := followed.Receive(); !errors.Is(err, io.EOF) {
		t.Errorf("FollowJob after a complete job = %v, %v, want the stream ended", job, err)
	}
	if _, err := services.StopJob(ctx, &runnerv1.StopJobRequest{Profile: "default", Owner: owner, Id: id}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "nothing to stop") {
		t.Errorf("StopJob for a complete job = %v, want FailedPrecondition", err)
	}
	if _, err := services.ResumeJob(ctx, &runnerv1.ResumeJobRequest{Profile: "default", Owner: owner, Id: id}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "already complete") {
		t.Errorf("ResumeJob for a complete job = %v, want FailedPrecondition", err)
	}
	if _, err := services.RemoveJob(ctx, &runnerv1.RemoveJobRequest{Profile: "default", Owner: owner, Id: id}); err != nil {
		t.Fatal(err)
	}
	if left := next("the removal"); len(left) != 0 {
		t.Errorf("jobs after RemoveJob = %v, want an empty list", left)
	}
	if read, err := s.Job(ctx, &trajectoriesv1.JobRequest{Profile: "default", Id: id}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Job for a removed job = %v, %v, want NotFound", read, err)
	}
	gone, err := services.FollowJob(ctx, named)
	if err == nil {
		_, err = gone.Receive()
		gone.Close()
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("FollowJob for a removed job = %v, want NotFound", err)
	}
}
