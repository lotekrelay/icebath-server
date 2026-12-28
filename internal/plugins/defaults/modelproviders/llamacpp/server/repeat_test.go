package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	llamacppconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacppprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/provider"
	llamacppserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/llamacpp/server"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	llamacppv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
)

// localKind declares the llama.cpp provider kind, at the address of the server icebath runs, so a test can add llama.cpp providers.
type localKind struct{}

func (localKind) Specs() []provider.Spec {
	return []provider.Spec{{Name: llamacppconfig.Name, DisplayName: llamacppconfig.Title, Mode: provider.ModeChatCompletions,
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d/v1", llamacppconfig.DefaultPort), Auth: provider.AuthNone, Local: true}}
}

// providing mounts the services the way served does, over a provider registry that knows the llama.cpp kind. It returns their clients, the
// engine, the default profile's settings and the provider registry.
func providing(t *testing.T) (clients, *engine.Engine, *config.Config, *provider.Provider) {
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
	providers.Register(localKind{})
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
	return mounted(t, cfg, e), e, cfg, providers
}

// downloaded puts a model file in the local models folder of e and returns the ID the engine lists it by.
func downloaded(t *testing.T, e *engine.Engine) string {
	t.Helper()
	if err := os.MkdirAll(e.ModelsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.ModelsDir(), "model-x-Q4_K_M.gguf"), []byte("not a model"), 0o600); err != nil {
		t.Fatal(err)
	}
	models := e.Models()
	if len(models) != 1 {
		t.Fatalf("models after one model file = %v, want one", models)
	}
	return models[0].ID
}

// ended pauses each job of ids that still runs, which an install waiting out the retries of a download it cannot make needs, and follows
// it to its end, so no job of the test still writes into its folder when the test ends. A job that ended already refuses the pause.
func ended(t *testing.T, ctx context.Context, client clients, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := client.stop(ctx, id, ""); err != nil &&
			connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("StopJob of job %s: %v", id, err)
		}
		followed(t, ctx, client, id)
	}
}

// TestAJobSentAgainWithItsRequestIDStartsOnce sends Install, Use, Check and a server start through RunnerService.Control again with an
// earlier request ID. It verifies that each answers with the first request's job and does not start a second job, and that a request with
// another ID or without an ID starts another job.
func TestAJobSentAgainWithItsRequestIDStartsOnce(t *testing.T) {
	through(t, "http://127.0.0.1:1")
	client, _, _ := served(t)
	ctx := bounded(t)
	model := func(id string) *llamacppv1.ModelRequest {
		return &llamacppv1.ModelRequest{Profile: "default", Model: "model-a", RequestId: id}
	}
	for _, call := range []struct {
		name  string
		start func(id string) (interface{ GetJob() *runnerv1.Job }, error)
	}{
		{"Install", func(id string) (interface{ GetJob() *runnerv1.Job }, error) {
			return client.Install(ctx, &llamacppv1.InstallRequest{Profile: "default", RequestId: id})
		}},
		{"Use", func(id string) (interface{ GetJob() *runnerv1.Job }, error) { return client.Use(ctx, model(id)) }},
		{"Check", func(id string) (interface{ GetJob() *runnerv1.Job }, error) { return client.Check(ctx, model(id)) }},
		{"Control", func(id string) (interface{ GetJob() *runnerv1.Job }, error) {
			return client.services.Control(ctx, &runnerv1.ControlRequest{Profile: "default", Name: owner, Unit: llamacppconfig.Unit,
				Verb: runner.VerbUp, RequestId: id})
		}},
	} {
		started := func(id string) *runnerv1.Job {
			t.Helper()
			answer, err := call.start(id)
			if err != nil || answer.GetJob().GetId() == "" {
				t.Fatalf("%s with request ID %q = %v, %v, want a job", call.name, id, answer, err)
			}
			return answer.GetJob()
		}
		first := started(call.name + "-a")
		if again := started(call.name + "-a"); !proto.Equal(again, first) {
			t.Fatalf("%s sent again with its request ID = %v, want the first answer %v", call.name, again, first)
		}
		other, bare := started(call.name+"-b"), started("")
		ids := []string{first.GetId(), other.GetId(), bare.GetId()}
		if ids[1] == ids[0] || ids[2] == ids[0] || ids[2] == ids[1] {
			t.Fatalf("%s started jobs %v, want another job for another request ID and for none", call.name, ids)
		}
		ended(t, ctx, client, ids...)
		listed, kind := client.jobs(t, ctx), 0
		for _, j := range listed {
			if j.GetKind() == first.GetKind() {
				kind++
			}
		}
		if kind != 3 {
			t.Fatalf("%s left %d jobs with the same kind in %v, want three", call.name, kind, listed)
		}
	}
}

// TestADownloadPauseAndResumeSentAgainWithTheirRequestIDActOnce verifies that Download sent again with its request ID answers with the
// job it started, that StopJob and ResumeJob sent again with theirs answer as the first did instead of finding the job no longer running or
// running already, and that another request ID, or none, acts again: a second download, or a refusal of what the job's state no longer
// allows.
func TestADownloadPauseAndResumeSentAgainWithTheirRequestIDActOnce(t *testing.T) {
	through(t, silent(t))
	client, _, _ := served(t)
	ctx := bounded(t)
	download := func(id string) *runnerv1.Job {
		t.Helper()
		started, err := client.Download(ctx, &llamacppv1.DownloadRequest{Profile: "default", Repo: "vendor/model-a-GGUF",
			Paths: []string{"model-a-Q4_K_M.gguf"}, RequestId: id})
		if err != nil || started.GetJob().GetState() != engine.Running {
			t.Fatalf("Download with request ID %q = %v, %v, want a running download", id, started, err)
		}
		return started.GetJob()
	}
	pause := func(job, id string) (*runnerv1.StopJobResponse, error) { return client.stop(ctx, job, id) }
	resume := func(job, id string) (*runnerv1.ResumeJobResponse, error) { return client.resume(ctx, job, id) }
	stopped := func(job string) {
		t.Helper()
		if _, err := pause(job, ""); err != nil {
			t.Fatalf("StopJob of job %s: %v", job, err)
		}
		followed(t, ctx, client, job)
	}
	job := download("download-a")
	if again := download("download-a"); !proto.Equal(again, job) {
		t.Fatalf("Download sent again with its request ID = %v, want the first job %v", again, job)
	}
	for _, id := range []string{"download-b", ""} {
		if other := download(id); other.GetId() == job.GetId() {
			t.Fatalf("Download with request ID %q answered the first job %v, want another", id, other)
		} else {
			stopped(other.GetId())
		}
	}

	paused, err := pause(job.GetId(), "pause-a")
	if err != nil {
		t.Fatalf("StopJob for the running download: %v", err)
	}
	followed(t, ctx, client, job.GetId())
	if again, err := pause(job.GetId(), "pause-a"); err != nil || !proto.Equal(again, paused) {
		t.Fatalf("StopJob sent again with its request ID = %v, %v, want the first answer %v", again, err, paused)
	}
	for _, id := range []string{"pause-b", ""} {
		if _, err := pause(job.GetId(), id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("StopJob for the paused download with request ID %q = %v, want FailedPrecondition", id, err)
		}
	}

	resumed, err := resume(job.GetId(), "resume-a")
	if err != nil || resumed.GetJob().GetState() != engine.Running {
		t.Fatalf("ResumeJob for the paused download = %v, %v, want it running again", resumed, err)
	}
	if again, err := resume(job.GetId(), "resume-a"); err != nil || !proto.Equal(again, resumed) {
		t.Fatalf("ResumeJob sent again with its request ID = %v, %v, want the first answer %v", again, err, resumed)
	}
	for _, id := range []string{"resume-b", ""} {
		if _, err := resume(job.GetId(), id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("ResumeJob for the running download with request ID %q = %v, want FailedPrecondition", id, err)
		}
	}
	stopped(job.GetId())
}

// TestADeleteSentAgainWithItsRequestIDAnswersAsTheFirst verifies that Delete sent again with the request ID of the delete that removed a
// model answers as that one did instead of NotFound, and that another request ID, or none, deletes again and finds the model gone.
func TestADeleteSentAgainWithItsRequestIDAnswersAsTheFirst(t *testing.T) {
	client, e, _ := served(t)
	ctx := bounded(t)
	model := downloaded(t, e)
	remove := func(id string) (*llamacppv1.ActionResponse, error) {
		return client.Delete(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: model, RequestId: id})
	}
	first, err := remove("delete-a")
	if err != nil || !strings.HasPrefix(first.GetSaid(), "Deleted "+model) || len(e.Models()) != 0 {
		t.Fatalf("Delete = %v, %v with models %v, want the model deleted", first, err, e.Models())
	}
	if again, err := remove("delete-a"); err != nil || !proto.Equal(again, first) {
		t.Fatalf("Delete sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"delete-b", ""} {
		if _, err := remove(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("Delete of the deleted model with request ID %q = %v, want NotFound", id, err)
		}
	}
}

// TestAServerFoundIsAddedOnceAndChooseSentAgainAddsNoProvider verifies that Servers reports what ProviderService.Add needs to
// add a llama.cpp server found on this computer. Adding the server again does not add a second provider, and /llamacpp add refuses it as
// already added. Choose sent again with its request ID gives the first answer and keeps one provider for the server that icebath runs.
func TestAServerFoundIsAddedOnceAndChooseSentAgainAddsNoProvider(t *testing.T) {
	found := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/props":
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":4096}}`)
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"model-y","status":{"value":"loaded"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(found.Close)
	address, err := url.Parse(found.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	client, e, cfg, providers := providing(t)
	if err := cfg.Set(llamacppconfig.DetectPorts, []string{strconv.Itoa(port)}); err != nil {
		t.Fatal(err)
	}
	ctx := bounded(t)
	kinds := func() int {
		n := 0
		for _, instance := range providers.Instances(cfg) {
			if instance.Spec.Name == llamacppconfig.Name {
				n++
			}
		}
		return n
	}
	servers := func() *llamacppv1.Other {
		t.Helper()
		listed, err := client.Servers(ctx, &llamacppv1.ServersRequest{Profile: "default"})
		if err != nil || len(listed.GetServers()) != 1 {
			t.Fatalf("Servers = %v, %v, want the one server found", listed, err)
		}
		return listed.GetServers()[0]
	}
	other := servers()
	if other.GetSpec() != llamacppconfig.Name || other.GetTitle() != "llama.cpp on port "+strconv.Itoa(port) || other.GetProvider() != "" {
		t.Fatalf("server found = %v, want the kind and title to add it with, and no provider yet", other)
	}
	var id string
	for range 2 {
		added, err := providers.Add(cfg, other.GetSpec(), "", other.GetTitle(), other.GetAddress())
		if err != nil || kinds() != 1 || id != "" && added.ID != id || added.Label() != other.GetTitle() {
			t.Fatalf("adding the server = %+v, %v with %d llama.cpp providers, want a single provider with the server's title", added, err, kinds())
		}
		id = added.ID
	}
	if got := servers().GetProvider(); got != id {
		t.Fatalf("provider for the found server = %q, want %q", got, id)
	}
	if _, err := llamacppserver.NewVerbs(e).AddServer(ctx, cfg, port); connect.CodeOf(err) != connect.CodeFailedPrecondition || kinds() != 1 {
		t.Fatalf("/llamacpp add for the same server = %v with %d providers, want FailedPrecondition and one provider", err, kinds())
	}

	model := downloaded(t, e)
	choose := func(id string) *llamacppv1.ActionResponse {
		t.Helper()
		said, err := client.Choose(ctx, &llamacppv1.ModelRequest{Profile: "default", Model: model, RequestId: id})
		if err != nil {
			t.Fatalf("Choose with request ID %q: %v", id, err)
		}
		return said
	}
	chosen := choose("choose-a")
	if again := choose("choose-a"); !proto.Equal(again, chosen) || kinds() != 2 {
		t.Fatalf("Choose sent again with its request ID = %v with %d providers, want the first answer %v and the managed provider added "+
			"once", again, kinds(), chosen)
	}
	for _, id := range []string{"choose-b", ""} {
		if other := choose(id); other.GetSaid() != chosen.GetSaid() || kinds() != 2 {
			t.Fatalf("Choose with request ID %q = %v with %d providers, want the same choice and no third provider", id, other, kinds())
		}
	}
}

// TestTheProviderLoadsAndUnloadsThroughTheEngine verifies that the provider for the server that icebath runs loads and unloads models
// when it gets the calls that ProviderService.Load and Unload make. A load is a local models job, and an unload asks the server once. A
// test server replaces the server that icebath runs. It is recorded under the test's own process so the engine finds it running.
func TestTheProviderLoadsAndUnloadsThroughTheEngine(t *testing.T) {
	var unloads atomic.Int32
	running := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models/unload":
			unloads.Add(1)
			fmt.Fprint(w, `{"success":true}`)
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"model-x","status":{"value":"unloaded"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(running.Close)
	address, err := url.Parse(running.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	client, e, cfg := served(t)
	record, err := json.Marshal(engine.Record{PID: os.Getpid(), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Dir(), "server.json"), record, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Running(); !ok {
		t.Fatal("the engine does not find the recorded server running")
	}
	ctx := bounded(t)
	specs := &provider.Registry{}
	llamacppprovider.Register(specs, e, llamacppserver.NewVerbs(e))
	managed := provider.Instance{Spec: provider.Spec{Name: llamacppconfig.Name}}
	loader, ok := specs.Loader(managed)
	if !ok {
		t.Fatal("the provider for the server that icebath runs does not load models")
	}
	elsewhere := provider.Instance{Spec: provider.Spec{Name: llamacppconfig.Name, BaseURL: "http://192.0.2.1:8080/v1"}}
	if _, ok := specs.Loader(elsewhere); ok {
		t.Error("a llama.cpp server on another computer loads models when asked, want it left out")
	}
	said, err := loader.Unload(ctx, cfg, provider.Route{}, "model-x")
	if err != nil || said != "Unloaded model-x." || unloads.Load() != 1 {
		t.Fatalf("Unload = %q, %v after %d asks, want the model unloaded with one", said, err, unloads.Load())
	}
	job, err := loader.Load(ctx, cfg, provider.Route{}, "model-missing")
	if err != nil || job.GetOwner() != owner || job.GetKind() != engine.Load {
		t.Fatalf("Load = %v, %v, want a load job of local models", job, err)
	}
	ended(t, ctx, client, job.GetId())
	if _, err := loader.Load(ctx, cfg, provider.Route{}, " "); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Load without a model = %v, want InvalidArgument", err)
	}
}
