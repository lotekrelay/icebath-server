package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	llamacppconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacpppackages "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	llamacpprunner "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/runner"
	llamacppserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/server"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	runnerserver "github.com/lotekrelay/icebath-server/v2/internal/runner/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	llamacppv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
	providerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/provider/v1"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
)

// paused is the detail of a download job that paused.
const paused = "Partial download saved. Resume the job to continue it."

// owner is the service that holds the jobs.
const owner = llamacppconfig.Service

// clients calls LocalModelsService, and RunnerService for the server and the jobs, which host runs.
type clients struct {
	llamacppv1connect.LocalModelsServiceClient
	services runnerv1connect.RunnerServiceClient
	host     *runner.Runner
}

// jobs returns the jobs of local models, newest first.
func (c clients) jobs(t *testing.T, ctx context.Context) []*runnerv1.Job {
	t.Helper()
	listed, err := c.services.Jobs(ctx, &runnerv1.JobsRequest{Profile: "default", Owner: owner})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	return listed.GetJobs()
}

// stop stops the job id as a request with the request ID request does.
func (c clients) stop(ctx context.Context, id, request string) (*runnerv1.StopJobResponse, error) {
	return c.services.StopJob(ctx, &runnerv1.StopJobRequest{Profile: "default", Owner: owner, Id: id, RequestId: request})
}

// resume runs the job id again as a request with the request ID request does.
func (c clients) resume(ctx context.Context, id, request string) (*runnerv1.ResumeJobResponse, error) {
	return c.services.ResumeJob(ctx, &runnerv1.ResumeJobRequest{Profile: "default", Owner: owner, Id: id, RequestId: request})
}

// mounted mounts LocalModelsService and RunnerService over e with the plugin's wiring and returns their clients.
func mounted(t *testing.T, cfg *config.Config, e *engine.Engine) clients {
	t.Helper()
	srv, verbs := server.New(cfg), llamacppserver.NewVerbs(e)
	services := runner.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { services.Close() })
	llamacpprunner.Register(&services.Registry, cfg, e, verbs)
	runnerserver.Register(srv, cfg, services)
	llamacppserver.Register(&srv.Registry, cfg, e, verbs)
	conn := connect.NewClient(connectinprocess.New(srv.Services()))
	return clients{LocalModelsServiceClient: llamacppv1connect.NewLocalModelsServiceClient(conn),
		services: runnerv1connect.NewRunnerServiceClient(conn), host: services}
}

// served mounts the local models services over an engine in a separate settings folder and returns their clients, the engine and the
// default profile's settings.
func served(t *testing.T) (clients, *engine.Engine, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("USERPROFILE", filepath.Join(dir, "home"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	llamacppconfig.Register(cfg)
	pk := packages.New(cfg)
	providers := provider.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	e := engine.New(cfg, pk, nil, &providers.Registry, nil)
	return mounted(t, cfg, e), e, cfg
}

// through sends every Hugging Face request of the test through proxy and nothing else.
func through(t *testing.T, proxy string) {
	t.Helper()
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, proxy)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

// silent listens on loopback and holds every connection open without answering, so a download sent through it as a proxy waits on
// it until the download's context ends. That keeps a download job running until the test pauses it.
func silent(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			conn.Close()
		}
	})
	return "http://" + listener.Addr().String()
}

// repo is the repository that downloading downloads from.
const repo = "vendor/model-a-GGUF"

// about verifies that job carries the model it works on, both as its record and as its fact, or that it has no such fact when model is
// empty.
func about(t *testing.T, job *runnerv1.Job, model string) {
	t.Helper()
	record, ok := client.RecordOf[providerv1.ModelJob](job)
	if !ok || record.GetModel() != model || record.GetProvider() != "" {
		t.Errorf("record of job %v = %v, want the model %q", job, record, model)
	}
	said := ""
	for _, fact := range job.GetFacts() {
		if fact.GetKey() == "model" {
			said = fact.GetValue()
		}
	}
	if said != model {
		t.Errorf("fact model of job %v = %q, want %q", job, said, model)
	}
}

// downloading starts a download of a chosen build that waits on the silent proxy, and returns its job.
func downloading(t *testing.T, ctx context.Context, client clients) *runnerv1.Job {
	t.Helper()
	started, err := client.Download(ctx, &llamacppv1.DownloadRequest{Profile: "default", Repo: repo,
		Paths: []string{"model-a-Q4_K_M.gguf"}})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if started.GetJob().GetState() != engine.Running || started.GetJob().GetKind() != engine.Download {
		t.Fatalf("Download answered %v, want a running download job", started.GetJob())
	}
	about(t, started.GetJob(), repo)
	return started.GetJob()
}

// followed follows the job id to its end and returns every message, failing the test when two messages in a row are equal.
func followed(t *testing.T, ctx context.Context, client clients, id string) []*runnerv1.Job {
	t.Helper()
	stream, err := client.services.FollowJob(ctx, &runnerv1.JobRequest{Profile: "default", Owner: owner, Id: id})
	if err != nil {
		t.Fatalf("FollowJob: %v", err)
	}
	defer stream.Close()
	var seen []*runnerv1.Job
	for {
		j, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return seen
		}
		if err != nil {
			t.Fatalf("FollowJob ended with %v after %v", err, seen)
		}
		if len(seen) > 0 && proto.Equal(j, seen[len(seen)-1]) {
			t.Fatalf("FollowJob sent %v twice in a row", j)
		}
		seen = append(seen, j)
	}
}

// bounded returns a context that ends with the test or after half a minute, so a stream that never sends fails the test.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestFollowStreamsAJobUntilItPauses verifies that FollowJob sends a running job at once, sends it again as it changes, ends once it
// pauses with the paused job last, answers a job that no longer runs with how it ended and ends, and answers NotFound for a job the
// server does not hold.
func TestFollowStreamsAJobUntilItPauses(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	job := downloading(t, ctx, client)
	stream, err := client.services.FollowJob(ctx, &runnerv1.JobRequest{Profile: "default", Owner: owner, Id: job.GetId()})
	if err != nil {
		t.Fatalf("FollowJob: %v", err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatalf("FollowJob first message: %v", err)
	}
	if first.GetId() != job.GetId() || first.GetState() != engine.Running || !first.GetPauses() || first.GetResumable() {
		t.Fatalf("FollowJob first message = %v, want the running download, pausable and not resumable", first)
	}
	about(t, first, repo)
	if _, err := client.stop(ctx, job.GetId(), ""); err != nil {
		t.Fatalf("StopJob: %v", err)
	}
	seen := []*runnerv1.Job{first}
	for {
		j, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("FollowJob ended with %v after %v", err, seen)
		}
		if proto.Equal(j, seen[len(seen)-1]) {
			t.Fatalf("FollowJob sent %v twice in a row", j)
		}
		seen = append(seen, j)
	}
	last := seen[len(seen)-1]
	if len(seen) < 2 || last.GetState() != engine.Paused || last.GetDetail() != paused || !last.GetResumable() || last.GetPauses() {
		t.Fatalf("FollowJob sent %v, want it to end with the paused, resumable download", seen)
	}
	about(t, last, repo)
	if again := followed(t, ctx, client, job.GetId()); len(again) != 1 || !proto.Equal(again[0], last) {
		t.Fatalf("FollowJob for the paused job sent %v, want only how it ended", again)
	}
	gone, err := client.services.FollowJob(ctx, &runnerv1.JobRequest{Profile: "default", Owner: owner, Id: "job-gone"})
	if err == nil {
		_, err = gone.Receive()
		gone.Close()
	}
	if connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), engine.ErrGone.Error()) {
		t.Fatalf("FollowJob for a job missing from the server = %v, want NotFound saying the server restarted", err)
	}
}

// TestWatchJobsSendsTheJobsThenEachChange verifies that WatchJobs sends the jobs at once, then a new job as it starts and again as it
// pauses, never the same message twice in a row.
func TestWatchJobsSendsTheJobsThenEachChange(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	stream, err := client.services.WatchJobs(ctx, &runnerv1.JobsRequest{Profile: "default", Owner: owner})
	if err != nil {
		t.Fatalf("WatchJobs: %v", err)
	}
	defer stream.Close()
	last, err := stream.Receive()
	if err != nil {
		t.Fatalf("first message of WatchJobs: %v", err)
	}
	if len(last.GetJobs()) != 0 {
		t.Fatalf("first message of WatchJobs = %v, want no jobs yet", last)
	}
	// until receives messages until one holds the job id in state, and returns that job.
	until := func(id, state string) *runnerv1.Job {
		t.Helper()
		for {
			message, err := stream.Receive()
			if err != nil {
				t.Fatalf("WatchJobs ended with %v while waiting for job %s to be %s", err, id, state)
			}
			if proto.Equal(message, last) {
				t.Fatalf("WatchJobs sent %v twice in a row", message)
			}
			last = message
			for _, j := range message.GetJobs() {
				if j.GetId() == id && j.GetState() == state {
					about(t, j, repo)
					return j
				}
			}
		}
	}
	job := downloading(t, ctx, client)
	until(job.GetId(), engine.Running)
	if _, err := client.stop(ctx, job.GetId(), ""); err != nil {
		t.Fatalf("StopJob: %v", err)
	}
	if j := until(job.GetId(), engine.Paused); j.GetDetail() != paused || !j.GetResumable() {
		t.Fatalf("paused job in WatchJobs = %v, want it resumable with the paused detail", j)
	}
}

// TestResumeStartsAPausedJobAgainUnderItsID verifies that ResumeJob runs a paused download again under the same ID and that the
// server still lists one job. ResumeJob refuses the download while it runs and answers NotFound for a job missing from the server. The
// resumed download can pause again, and RemoveJob stops it and takes it off the list while it runs.
func TestResumeStartsAPausedJobAgainUnderItsID(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	job := downloading(t, ctx, client)
	pause := func() {
		t.Helper()
		if _, err := client.stop(ctx, job.GetId(), ""); err != nil {
			t.Fatalf("StopJob: %v", err)
		}
		seen := followed(t, ctx, client, job.GetId())
		if last := seen[len(seen)-1]; last.GetState() != engine.Paused || !last.GetResumable() {
			t.Fatalf("download after StopJob = %v, want it paused and resumable", last)
		}
	}
	pause()
	resumed, err := client.resume(ctx, job.GetId(), "")
	if err != nil {
		t.Fatalf("ResumeJob for the paused download: %v", err)
	}
	if got := resumed.GetJob(); got.GetId() != job.GetId() || got.GetState() != engine.Running || got.GetKind() != engine.Download ||
		got.GetResumable() || !got.GetPauses() {
		t.Fatalf("ResumeJob answered %v, want the same download running again", got)
	}
	about(t, resumed.GetJob(), repo)
	if listed := client.jobs(t, ctx); len(listed) != 1 || listed[0].GetId() != job.GetId() {
		t.Fatalf("jobs after ResumeJob = %v, want the one resumed job", listed)
	} else {
		about(t, listed[0], repo)
	}
	if _, err := client.resume(ctx, job.GetId(), ""); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("ResumeJob for a running job = %v, want FailedPrecondition", err)
	}
	pause()
	if _, err := client.resume(ctx, job.GetId(), ""); err != nil {
		t.Fatalf("ResumeJob for the paused download: %v", err)
	}
	if _, err := client.services.RemoveJob(ctx, &runnerv1.RemoveJobRequest{Profile: "default", Owner: owner, Id: job.GetId()}); err != nil {
		t.Fatalf("RemoveJob for the running download: %v", err)
	}
	if listed := client.jobs(t, ctx); len(listed) != 0 {
		t.Fatalf("jobs after RemoveJob = %v, want an empty list", listed)
	}
	if _, err := client.resume(ctx, "job-gone", ""); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("ResumeJob for a job missing from the server = %v, want NotFound", err)
	}
	if _, err := client.resume(ctx, "", ""); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ResumeJob without a job ID = %v, want InvalidArgument", err)
	}
}

// TestRungsNameThePackageOfEachEngine verifies that every rung of the engine ladder names the package that installs its engine, by the
// name PackagesService takes, that an engine name no package installs names none, and that Overview carries the packages.
func TestRungsNameThePackageOfEachEngine(t *testing.T) {
	client, e, _ := served(t)
	var ladder []llamacpppackages.Step
	for _, b := range llamacpppackages.Backends() {
		ladder = append(ladder, llamacpppackages.Step{Backend: b, Why: "Listed by the test."})
	}
	for i, r := range llamacppserver.Overview(engine.Overview{Ladder: ladder}, e).GetLadder() {
		if want := ladder[i].Backend.Package; want == "" || r.GetPackage() != want || r.GetBackend() != ladder[i].Backend.Name {
			t.Fatalf("rung %d = %v, want backend %s with package %s", i, r, ladder[i].Backend.Name, want)
		}
	}
	unknown := llamacppserver.Rungs([]llamacpppackages.Step{{Backend: llamacpppackages.Backend{Name: "engine-x", Title: "engine-x"}, Out: true}}, nil, nil)
	if len(unknown) != 1 || unknown[0].GetPackage() != "" {
		t.Fatalf("rung of an unknown engine = %v, want no package", unknown)
	}
	overview, err := client.Overview(bounded(t), &llamacppv1.OverviewRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	for _, r := range overview.GetLadder() {
		if b, ok := llamacpppackages.Named(r.GetBackend()); !ok || r.GetPackage() != b.Package {
			t.Fatalf("rung %v of Overview, want the package of engine %s", r, r.GetBackend())
		}
	}
}

// TestWatchOverviewSendsTheOverviewThenEachChange verifies that WatchOverview sends the overview at once and again when a job starts
// and ends, never the same message twice in a row, with the engine packages on its ladder.
func TestWatchOverviewSendsTheOverviewThenEachChange(t *testing.T) {
	through(t, "http://127.0.0.1:1")
	client, _, _ := served(t)
	ctx := bounded(t)
	stream, err := client.WatchOverview(ctx, &llamacppv1.OverviewRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("WatchOverview: %v", err)
	}
	defer stream.Close()
	last, err := stream.Receive()
	if err != nil {
		t.Fatalf("first message of WatchOverview: %v", err)
	}
	if len(last.GetJobs()) != 0 || last.GetServer().GetRunning() {
		t.Fatalf("first message of WatchOverview = %v, want no jobs and no server", last)
	}
	for _, r := range last.GetLadder() {
		if b, ok := llamacpppackages.Named(r.GetBackend()); !ok || r.GetPackage() != b.Package {
			t.Fatalf("rung %v of WatchOverview, want the package of engine %s", r, r.GetBackend())
		}
	}
	started, err := client.Check(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: "model-a"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	id := started.GetJob().GetId()
	for {
		message, err := stream.Receive()
		if err != nil {
			t.Fatalf("WatchOverview ended with %v while waiting for job %s to fail", err, id)
		}
		if proto.Equal(message, last) {
			t.Fatalf("WatchOverview sent %v twice in a row", message)
		}
		last = message
		jobs := message.GetJobs()
		if len(jobs) == 1 && jobs[0].GetId() == id && jobs[0].GetState() == engine.Failed {
			if !strings.Contains(jobs[0].GetError(), "was not downloaded by icebath") || !jobs[0].GetResumable() {
				t.Fatalf("failed check in WatchOverview = %v, want it resumable with why it failed", jobs[0])
			}
			return
		}
	}
}

// offer writes a catalog of the repositories repos into the catalog cache of cfg's profile default, kept just now, so Catalog reads it
// without reaching Hugging Face.
func offer(t *testing.T, cfg *config.Config, repos ...string) {
	t.Helper()
	var offers []string
	for i, repo := range repos {
		offers = append(offers, fmt.Sprintf(`{"repo":{"ID":%q,"Downloads":%d,"Likes":1},"rank":%d,"builds":[{"Repo":%q,"Revision":"main",`+
			`"Paths":["model-Q4_K_M.gguf"],"Digests":[""],"Size":1048576,"Head":{"quant":"Q4_K_M"}}]}`, repo, 100-i, i+1, repo))
	}
	text := fmt.Sprintf(`{"at":%q,"offers":[%s]}`, time.Now().Format(time.RFC3339Nano), strings.Join(offers, ","))
	path := filepath.Join(cfg.ProfileDir("default"), "cache", "local_models_offers.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestWatchCatalogSendsTheCatalogThenEachChange verifies that WatchCatalog sends the catalog at once, and again when something the
// catalog depends on changes: here a job ends, after which the kept catalog holds another model.
func TestWatchCatalogSendsTheCatalogThenEachChange(t *testing.T) {
	through(t, "http://127.0.0.1:1")
	client, _, cfg := served(t)
	offer(t, cfg, "vendor/model-a-GGUF")
	ctx := bounded(t)
	stream, err := client.WatchCatalog(ctx, &llamacppv1.CatalogRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("WatchCatalog: %v", err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatalf("first message of WatchCatalog: %v", err)
	}
	if fits := first.GetFits(); len(fits) != 1 || fits[0].GetRepo() != "vendor/model-a-GGUF" {
		t.Fatalf("first message of WatchCatalog = %v, want the one kept model", first)
	}
	offer(t, cfg, "vendor/model-a-GGUF", "vendor/model-b-GGUF")
	if _, err := client.Check(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: "model-a"}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	next, err := stream.Receive()
	if err != nil {
		t.Fatalf("WatchCatalog after a change: %v", err)
	}
	if fits := next.GetFits(); len(fits) != 2 || fits[1].GetRepo() != "vendor/model-b-GGUF" {
		t.Fatalf("WatchCatalog after a change = %v, want both kept models", next)
	}
}

// recorded writes the record of a local model server that runs, or ran, as the process pid at port into e's folder.
func recorded(t *testing.T, e *engine.Engine, pid, port int) {
	t.Helper()
	record, err := json.Marshal(engine.Record{PID: pid, Port: port, Since: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Dir(), "server.json"), record, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestTheServerIsAUnitOfEveryProfile verifies that the local model server is one unit without a profile, and that the unit says
// whether the server starts automatically. Starting the server is a job. It does not change a server that already runs, and the unit then
// lists the port, the process and the verbs it takes. An unknown unit or verb is refused, and none of the server's verbs lowers a
// protection.
func TestTheServerIsAUnitOfEveryProfile(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(healthy.Close)
	client, e, cfg := served(t)
	ctx := bounded(t)
	control := func(unit, verb string) (*runnerv1.ControlResponse, error) {
		return client.services.Control(ctx, &runnerv1.ControlRequest{Profile: "default", Name: owner, Unit: unit, Verb: verb})
	}
	for on, said := range map[bool]string{false: "Stopped", true: "Stopped, starts when a local model is used"} {
		if err := cfg.Set(llamacppconfig.Enabled, on); err != nil {
			t.Fatal(err)
		}
		stopped, err := control(llamacppconfig.Unit, runner.VerbDown)
		if err != nil || stopped.GetDone() != "Local model server is not running." {
			t.Fatalf("stopping no server = %v, %v", stopped, err)
		}
		if unit := stopped.GetUnit(); unit.GetName() != llamacppconfig.Unit || unit.GetTitle() == "" || unit.GetProfile() != "" ||
			unit.GetState() != runner.UnitStopped || unit.GetSaid() != said || !slices.Equal(unit.GetVerbs(), []string{runner.VerbUp}) {
			t.Errorf("the stopped server with Autostart %v = %v, want it said as %q", on, unit, said)
		}
	}
	port := healthy.Listener.Addr().(*net.TCPAddr).Port
	recorded(t, e, os.Getpid(), port)
	started, err := control(llamacppconfig.Unit, runner.VerbUp)
	if err != nil || started.GetJob().GetKind() != engine.Serve || !strings.Contains(started.GetDone(), started.GetJob().GetId()) {
		t.Fatalf("starting the server = %v, %v, want the job that starts it", started, err)
	}
	about(t, started.GetJob(), "")
	if unit := started.GetUnit(); unit.GetState() != runner.UnitRunning || int(unit.GetPid()) != os.Getpid() || unit.GetSince() == nil ||
		unit.GetSaid() != "Running on port "+strconv.Itoa(port) || !slices.Equal(unit.GetVerbs(), []string{runner.VerbRestart, runner.VerbDown}) {
		t.Errorf("the running server = %v, want its process and its port", unit)
	}
	seen := followed(t, ctx, client, started.GetJob().GetId())
	if last := seen[len(seen)-1]; last.GetError() != "" || !strings.Contains(last.GetDetail(), "port "+strconv.Itoa(port)) {
		t.Errorf("the job ended as %v, want the server that ran already", last)
	}
	for _, refused := range []struct {
		unit, verb string
		code       connect.Code
	}{{"another", runner.VerbUp, connect.CodeNotFound}, {llamacppconfig.Unit, runner.VerbOnce, connect.CodeInvalidArgument}} {
		if _, err := control(refused.unit, refused.verb); connect.CodeOf(err) != refused.code {
			t.Errorf("%s of the unit %s = %v, want %v", refused.verb, refused.unit, err, refused.code)
		}
	}
	for _, verb := range []string{runner.VerbUp, runner.VerbDown, runner.VerbRestart} {
		if client.host.HoldsUnit(owner, llamacppconfig.Unit, verb) {
			t.Errorf("%s of the server lowers a protection, want it open", verb)
		}
	}
}

// TestAServerThatEndedByItselfIsStartedAgain verifies that a server which ended without being stopped waits to be started again, and that
// one which cannot start, here because no engine is installed, stays stopped with why, on the unit and on its service.
func TestAServerThatEndedByItselfIsStartedAgain(t *testing.T) {
	through(t, "http://127.0.0.1:1")
	client, e, _ := served(t)
	ctx := bounded(t)
	// A process ID no process can have on any system icebath runs on.
	recorded(t, e, 2147483646, 9)
	client.host.Start(ctx)
	stream, err := client.services.WatchServices(ctx, &runnerv1.ServicesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	waited := false
	for {
		answer, err := stream.Receive()
		if err != nil {
			t.Fatalf("the services ended before the server failed to start again (waiting seen: %v): %v", waited, err)
		}
		at := slices.IndexFunc(answer.GetServices(), func(each *runnerv1.Service) bool { return each.GetName() == owner })
		if at < 0 {
			t.Fatalf("the services %v lack the local models", answer)
		}
		service := answer.GetServices()[at]
		if len(service.GetUnits()) != 1 {
			continue
		}
		switch unit := service.GetUnits()[0]; unit.GetState() {
		case runner.UnitWaiting:
			waited = true
			if unit.GetSaid() != "Waiting to restart" || unit.GetPid() != 0 {
				t.Fatalf("the server that ended = %v, want it waiting to restart", unit)
			}
		case runner.UnitStopped:
			if !strings.Contains(unit.GetUnwell(), "Failed to restart") {
				continue
			}
			if !waited || !strings.Contains(unit.GetUnwell(), "No llama.cpp engine is installed") {
				t.Errorf("the server that cannot start = %v after waiting %v, want it to wait first and then say what to install", unit, waited)
			}
			return
		default:
			t.Fatalf("the server is %v, want it waiting or stopped", unit)
		}
	}
}
