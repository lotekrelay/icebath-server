package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/approvals"
	"github.com/lotekrelay/icebath-server/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/mcp/connections"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/mcp/events"
	mcpsignin "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/mcp/signin"
	mcptools "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinserver "github.com/lotekrelay/icebath-server/v2/internal/signin/server"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	mcpv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/mcp/v1"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

// repeats sends call with the request ID request-a twice and fails unless the work took effect once, as effects counts it, and the
// second answer equals the first. It then sends call with the request ID request-b and with no request ID, and fails unless again
// reports from each answer, and from whether effects grew, that the work ran again.
func repeats[T proto.Message](t *testing.T, what string, call func(id string) (T, error), effects func() int,
	again func(answer T, err error, grew bool) bool) {
	t.Helper()
	before := effects()
	first, err := call("request-a")
	if err != nil {
		t.Fatalf("%s with a request ID = %v", what, err)
	}
	if done := effects() - before; done != 1 {
		t.Fatalf("%s with a request ID took effect %d times, want once", what, done)
	}
	repeat, err := call("request-a")
	if err != nil || !proto.Equal(first, repeat) {
		t.Fatalf("%s sent again with the same request ID = %v, %v, want the first answer %v", what, repeat, err, first)
	}
	if done := effects() - before; done != 1 {
		t.Fatalf("%s sent again with the same request ID took effect again, %d times in all, want once", what, done)
	}
	for _, id := range []string{"request-b", ""} {
		was := effects()
		answer, err := call(id)
		if !again(answer, err, effects() > was) {
			t.Errorf("%s with the request ID %q = %v, %v, want the work done again", what, id, answer, err)
		}
	}
}

// doneAgain reports that a later call did the work again and it took effect.
func doneAgain[T proto.Message](_ T, err error, grew bool) bool {
	return err == nil && grew
}

// refusedWith returns an again for repeats that reports a later call did the work again and was refused with code, because the first
// call had already done it.
func refusedWith[T proto.Message](code connect.Code) func(T, error, bool) bool {
	return func(_ T, err error, grew bool) bool {
		return !grew && connect.CodeOf(err) == code
	}
}

// searching offers web_search, one of the agent's tools icebath serves over MCP, and counts the times it runs.
type searching struct{ runs *atomic.Int32 }

func (s searching) Tools() []tools.Def {
	return []tools.Def{{Name: "web_search", Toolset: "web", Title: "Web search",
		Schema: map[string]any{"description": "Searches the web.", "parameters": map[string]any{"type": "object",
			"properties": map[string]any{"query": map[string]any{"type": "string"}}}},
		Handler: func(context.Context, *tools.Call) string {
			return `{"results": [], "search": ` + strconv.Itoa(int(s.runs.Add(1))) + `}`
		}}}
}

// fromSource is a catalog whose one entry installs from a git repository whose address git refuses, so an install stops at the clone.
type fromSource struct{}

func (fromSource) Catalog(*config.Config) []mcp.Entry {
	return []mcp.Entry{{Name: "built", Description: "Built from its source.", Launch: mcp.Launch{Type: "stdio", Command: "built-server"},
		Install: &mcp.GitInstall{URL: "-not-a-repository", Ref: "v1"}}}
}

// requesting returns the MCP service over the test's own settings folder for profile default, with web_search among the tools the
// profile's sessions hold, the fromSource catalog, and the manager's own connection operations. searches counts the runs of web_search.
func requesting(t *testing.T) (*service, *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_NO_CONFIRM", "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	mcpconfig.Register(cfg)
	// A source install runs git with the environment the terminal host builds for the profile.
	term := terminal.New(cfg, nil)
	t.Cleanup(func() { _ = term.Close() })
	searches := &atomic.Int32{}
	toolset := &tools.Registry{}
	toolset.Register(searching{runs: searches})
	catalog := &mcp.Registry{}
	catalog.Register(fromSource{})
	manager := mcptools.Register(toolset, &profile.Registry{}, cfg, catalog, mcptools.Helpers{Terminal: term}, nil)
	t.Cleanup(func() { manager.Close() })
	stores := sessions.New(cfg, nil)
	stores.Register(quietRegistrant{})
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
	// Sessions of the profile hold exactly web_search, so an MCP client can call it.
	if err := cfg.Set(toolsconfig.Held, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(toolsconfig.Only, []string{"web_search"}); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, manager: manager, sessions: &stores.Registry, tools: toolset, bridges: map[string]*bridge{}}, searches
}

// TestAToolCallWithARequestIDRunsOnce verifies that CallTool sent again with the same request ID answers as the first request did without
// running the tool again, and that the same request with another request ID or with none runs it again.
func TestAToolCallWithARequestIDRunsOnce(t *testing.T) {
	s, searches := requesting(t)
	folder := t.TempDir()
	repeats(t, "CallTool", func(id string) (*mcpv1.CallToolResponse, error) {
		return s.CallTool(t.Context(), &mcpv1.CallToolRequest{Name: "web_search", Arguments: `{"query": "icebath"}`, Directory: folder,
			RequestId: id})
	}, func() int { return int(searches.Load()) }, doneAgain[*mcpv1.CallToolResponse])
}

// TestAReloadWithARequestIDReconnectsOnce verifies that Reload sent again with the same request ID answers as the first request did
// without reconnecting the servers again, and that the same request with another request ID or with none reconnects them again.
func TestAReloadWithARequestIDReconnectsOnce(t *testing.T) {
	s, _ := requesting(t)
	repeats(t, "Reload", func(id string) (*mcpv1.ReloadResponse, error) {
		return s.Reload(t.Context(), &mcpv1.ReloadRequest{RequestId: id})
	}, func() int { return int(s.manager.Reloads("default")) }, doneAgain[*mcpv1.ReloadResponse])
}

// TestASourceInstallWithARequestIDRunsOnce verifies that GitInstall sent again with the same request ID answers as the first request did
// without starting the install again, and that the same request with another request ID or with none starts it again. Every install
// makes the folder installs go into before it looks for git, so the folder is the mark of each install that started.
func TestASourceInstallWithARequestIDRunsOnce(t *testing.T) {
	s, _ := requesting(t)
	installs := filepath.Join(s.config.ProfileDir("default"), "mcp-installs")
	started := 0
	effects := func() int {
		if fsx.IsDir(installs) {
			started++
			if err := os.RemoveAll(installs); err != nil {
				t.Fatal(err)
			}
		}
		return started
	}
	repeats(t, "GitInstall", func(id string) (*mcpv1.GitInstallResponse, error) {
		return s.GitInstall(t.Context(), &mcpv1.GitInstallRequest{Entry: "built", RequestId: id})
	}, effects, func(answer *mcpv1.GitInstallResponse, err error, grew bool) bool {
		return err == nil && grew && answer.GetError() != ""
	})
}

// TestAnEventActionWithARequestIDActsOnce verifies that EventAction sent again with the same request ID answers as the first request did,
// and that the same request with another request ID or with none acts again, which is refused because the subscription is gone.
func TestAnEventActionWithARequestIDActsOnce(t *testing.T) {
	s, _ := requesting(t)
	state := &events.State{Subscriptions: map[string]*events.Subscription{"route-a": {Route: "route-a", Server: "notes", Event: "changed"}}}
	file := filepath.Join(s.config.ProfileDir("default"), events.File)
	if err := os.WriteFile(file, state.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	removed := func() int {
		if s.manager.Subscriptions(s.config).Subscriptions["route-a"] == nil {
			return 1
		}
		return 0
	}
	repeats(t, "EventAction", func(id string) (*mcpv1.EventActionResponse, error) {
		return s.EventAction(t.Context(), &mcpv1.EventActionRequest{Route: "route-a", Action: "remove", RequestId: id})
	}, removed, refusedWith[*mcpv1.EventActionResponse](connect.CodeFailedPrecondition))
}

// answering is the work behind a connection prompt in these tests: it counts the answers and the runs again the prompt hands it, and
// moves no row.
type answering struct{ answers, retries atomic.Int32 }

func (*answering) Prepare(context.Context, *connections.Operation) {}

func (*answering) Observe(context.Context, *connections.Operation) {}

func (a *answering) Answer(*connections.Operation, connections.Answer) error {
	a.answers.Add(1)
	return nil
}

func (a *answering) Retry(*connections.Operation, []string) error {
	a.retries.Add(1)
	return nil
}

func (*answering) Close(*connections.Operation) {}

// TestPromptAnswersWithARequestIDAreTakenOnce verifies that Respond and Retry sent again with the same request ID answer as the first
// request did without handing the prompt the answer or the run again, and that the same request with another request ID or with none
// hands it over again.
func TestPromptAnswersWithARequestIDAreTakenOnce(t *testing.T) {
	s, _ := requesting(t)
	ctx, stop := context.WithCancel(t.Context())
	work := &answering{}
	op := connections.New("", "default", "call-a", "authorize", []*connections.Target{
		{Name: "alpha", Kind: connections.MCP, Action: "authorize", State: connections.Pending},
		{Name: "beta", Kind: connections.MCP, Action: "authorize", State: connections.Failed}})
	live := s.manager.Operations()
	ran := make(chan error, 1)
	go func() { ran <- live.Run(ctx, op, work) }()
	t.Cleanup(func() {
		stop()
		<-ran
	})
	for deadline := time.Now().Add(10 * time.Second); live.ByID("default", op.ID) == nil; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("the connection prompt never opened")
		}
	}
	repeats(t, "Respond", func(id string) (*mcpv1.RespondResponse, error) {
		return s.Respond(ctx, &mcpv1.RespondRequest{Id: op.ID, Answers: []*mcpv1.TargetAnswer{{Name: "alpha", Status: "approved"}},
			RequestId: id})
	}, func() int { return int(work.answers.Load()) }, doneAgain[*mcpv1.RespondResponse])
	repeats(t, "Retry", func(id string) (*mcpv1.RetryResponse, error) {
		return s.Retry(ctx, &mcpv1.RetryRequest{Id: op.ID, Names: []string{"beta"}, RequestId: id})
	}, func() int { return int(work.retries.Load()) }, doneAgain[*mcpv1.RetryResponse])
}

// signInClient returns a client of the SignInService that signs in to the MCP servers of s.
func signInClient(t *testing.T, s *service) signinv1connect.SignInServiceClient {
	t.Helper()
	signIns := signin.New(s.config)
	t.Cleanup(func() { signIns.Close() })
	mcpsignin.Register(&signIns.Registry, s.manager)
	registry := &server.Registry{}
	signinserver.Register(registry, s.config, signIns)
	services := connect.NewServer()
	registry.Mount(services)
	return signinv1connect.NewSignInServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// TestACallbackWithARequestIDIsHandedOverOnce verifies how SignInService.Answer passes a pasted address to a sign-in that an MCP server's
// owner began itself. The request identifies the sign-in by its ID. When it is sent again with the same request ID, it returns the first
// answer. With another request ID, or without a request ID, it passes the address on again and finds that the sign-in it ended is gone. The
// sign-in waits on a server that never answers, and the pasted words skip it.
func TestACallbackWithARequestIDIsHandedOverOnce(t *testing.T) {
	s, _ := requesting(t)
	reached, hold := make(chan struct{}, 1), make(chan struct{})
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case reached <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-hold:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(web.Close)
	t.Cleanup(func() { close(hold) })
	attempt, err := s.manager.LoginWith(s.config, "remote", map[string]any{"url": web.URL + "/mcp", "auth": "oauth"},
		mcptools.Browsing{Flow: "browser"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the sign-in never reached the server it signs in to")
	}
	// A sign-in the address was handed to ends, and once it has ended no address reaches it.
	ended := func() int {
		select {
		case <-attempt.Login.Ended():
		default:
			return 0
		}
		select {
		case <-attempt.Done:
		case <-time.After(30 * time.Second):
			t.Fatal("the skipped sign-in never finished")
		}
		return 1
	}
	client := signInClient(t, s)
	repeats(t, "Answer", func(id string) (*signinv1.AnswerResponse, error) {
		return client.Answer(t.Context(), &signinv1.AnswerRequest{Id: attempt.ID, Pasted: "skip", RequestId: id})
	}, ended, refusedWith[*signinv1.AnswerResponse](connect.CodeNotFound))
}

// TestABridgeCallWithARequestIDAnswersOnce verifies that Bridge sent again with the same request ID answers as the first request did
// without answering the approval again, and that the same request with another request ID or with none answers it again, which finds the
// approval gone.
func TestABridgeCallWithARequestIDAnswersOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_NO_CONFIRM", "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	store := &slowStore{entered: make(chan struct{}), release: make(chan struct{})}
	close(store.release)
	stores.Register(slowRegistrant{store: store})
	checks := approvals.New(cfg, &auxiliary.Auxiliary{}, nil)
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
	checks.Watch("sess-1", func() {})
	asking, stopAsking := context.WithCancel(context.Background())
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		checks.Confirm(asking, approvals.Context{Session: "sess-1", Config: cfg, Viewer: true}, "reset", "confirm reset")
	}()
	t.Cleanup(func() {
		stopAsking()
		<-asked
	})
	for deadline := time.Now().Add(5 * time.Second); len(checks.Waiting()["sess-1"]) == 0; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("the approval prompt never opened")
		}
	}
	s := &service{config: cfg, sessions: &stores.Registry, approvals: checks, bridges: map[string]*bridge{}}
	t.Cleanup(func() {
		s.mu.Lock()
		for _, b := range s.bridges {
			b.stop()
		}
		s.mu.Unlock()
	})
	open := func() []map[string]any {
		listed, err := s.Bridge(t.Context(), &mcpv1.BridgeRequest{Name: "permissions_list_open"})
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Approvals []map[string]any `json:"approvals"`
		}
		if err := json.Unmarshal([]byte(listed.GetResult()), &out); err != nil {
			t.Fatal(err)
		}
		return out.Approvals
	}
	waiting := open()
	if len(waiting) != 1 {
		t.Fatalf("open approvals = %v, want the one prompt", waiting)
	}
	approval, _ := waiting[0]["id"].(string)
	arguments, err := json.Marshal(map[string]any{"id": approval, "decision": "deny"})
	if err != nil {
		t.Fatal(err)
	}
	repeats(t, "Bridge", func(id string) (*mcpv1.BridgeResponse, error) {
		return s.Bridge(t.Context(), &mcpv1.BridgeRequest{Name: "permissions_respond", Arguments: string(arguments), RequestId: id})
	}, func() int { return 1 - len(open()) }, func(answer *mcpv1.BridgeResponse, err error, grew bool) bool {
		return err == nil && !grew && strings.Contains(answer.GetResult(), "Approval not found")
	})
}

// TestMCPServersAreSignedInToByName verifies that the servers which sign in with OAuth are listed, and that the method their settings
// choose comes first. Any server is listed by its name, with the reason it cannot sign in. A sign-in that cannot start is refused before
// any step. Signing out says which servers had a sign-in, and says when there was none.
func TestMCPServersAreSignedInToByName(t *testing.T) {
	s, _ := requesting(t)
	// The servers are off, so nothing connects to them.
	for name, settings := range map[string]map[string]any{
		"remote": {"url": "https://mcp.example.com/mcp", "auth": "oauth", "enabled": false, "oauth": map[string]any{"flow": "device"}},
		"keyed":  {"url": "https://mcp.example.com/mcp", "enabled": false, "headers": map[string]any{"X-Key": "${KEY_A}"}},
		"local":  {"command": "run-local", "enabled": false},
	} {
		if issues, err := s.manager.Save(s.config, name, settings); err != nil || len(issues) > 0 {
			t.Fatalf("saving %s: %v, %v", name, issues, err)
		}
	}
	client, ctx := signInClient(t, s), t.Context()
	list := func(name string) []*signinv1.SignIn {
		t.Helper()
		listed, err := client.List(ctx, &signinv1.ListRequest{Subject: mcpsignin.Subject(name).Message()})
		if err != nil {
			t.Fatalf("List(%q) = %v", name, err)
		}
		return listed.GetSignIns()
	}
	every := list("")
	if len(every) != 1 || every[0].GetTitle() != "remote" || every[0].GetState() != signinv1.State_STATE_SIGNED_OUT || every[0].GetSignsOut() ||
		!every[0].GetDrafts() || every[0].GetUnready() != "" || len(every[0].GetMethods()) != 2 || every[0].GetMethods()[0].GetName() != "device" {
		t.Errorf("List of every server = %v, want remote alone, signed out, with the code first", every)
	}
	for name, want := range map[string]string{"local": "runs locally", "keyed": "another way"} {
		if one := list(name); len(one) != 1 || !strings.Contains(one[0].GetUnready(), want) {
			t.Errorf("List(%s) = %v, want why it cannot sign in: %q", name, one, want)
		}
	}
	if _, err := client.List(ctx, &signinv1.ListRequest{Subject: mcpsignin.Subject("nothing").Message()}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("List of an unknown server = %v, want NotFound", err)
	}
	for _, c := range []struct {
		name, method, draft string
		want                connect.Code
	}{
		{"remote", "pigeon", "", connect.CodeNotFound},
		{"remote", "", "{not JSON", connect.CodeInvalidArgument},
		{"nothing", "", "", connect.CodeNotFound},
		{"local", "", "", connect.CodeFailedPrecondition},
		{"drafted", "", `{"command": "run-local"}`, connect.CodeFailedPrecondition},
	} {
		stream, err := client.Start(ctx, &signinv1.StartRequest{Subject: mcpsignin.Subject(c.name).Message(), Method: c.method, Draft: c.draft})
		if err == nil {
			_, err = stream.Receive()
			stream.Close()
		}
		if connect.CodeOf(err) != c.want {
			t.Errorf("Start of %s with method %q and draft %q = %v, want %v", c.name, c.method, c.draft, err, c.want)
		}
	}
	store := mcp.NewStore(filepath.Join(s.config.ProfileDir("default"), "mcp-tokens"), "remote")
	signOut := func(name string, said string, cleared int) {
		t.Helper()
		out, err := client.SignOut(ctx, &signinv1.SignOutRequest{Subject: mcpsignin.Subject(name).Message(), All: name == ""})
		if err != nil || !strings.HasPrefix(out.GetSaid(), said) || len(out.GetCleared()) != cleared {
			t.Errorf("SignOut(%q) = %v, %v, want %d cleared and %q", name, out, err, cleared, said)
		}
	}
	for _, name := range []string{"remote", ""} {
		if err := store.SetTokens(&mcp.Token{AccessToken: "an-access-token"}); err != nil {
			t.Fatal(err)
		}
		if held := list("remote"); held[0].GetState() != signinv1.State_STATE_SIGNED_IN || !held[0].GetSignsOut() {
			t.Errorf("a server with tokens = %v, want it signed in", held)
		}
		signOut(name, "Signed out of remote.", 1)
	}
	signOut("remote", "remote has no saved sign-in.", 0)
	signOut("", "No MCP server has a saved sign-in.", 0)
	if _, err := client.SignOut(ctx, &signinv1.SignOutRequest{Subject: mcpsignin.Subject("nothing").Message()}); err == nil {
		t.Error("SignOut of an unknown server succeeded, want it refused")
	}
}

// TestASignInOtherWorkBeganIsCancelledByItsID verifies that the list shows a running sign-in that an add or a prompt began, and that
// SignInService.Cancel ends it by its ID. A sign-in that a client starts with unsaved settings ends as cancelled. Neither is found once it
// ended.
func TestASignInOtherWorkBeganIsCancelledByItsID(t *testing.T) {
	s, _ := requesting(t)
	hold := make(chan struct{})
	reached := make(chan struct{}, 16)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case reached <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-hold:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(web.Close)
	t.Cleanup(func() { close(hold) })
	awaited := func() {
		t.Helper()
		select {
		case <-reached:
		case <-time.After(30 * time.Second):
			t.Fatal("the sign-in never reached the server it signs in to")
		}
	}
	settings := map[string]any{"url": web.URL + "/mcp", "auth": "oauth", "enabled": false}
	if issues, err := s.manager.Save(s.config, "remote", settings); err != nil || len(issues) > 0 {
		t.Fatalf("saving remote: %v, %v", issues, err)
	}
	client, ctx := signInClient(t, s), t.Context()
	attempt, err := s.manager.LoginWith(s.config, "remote", settings, mcptools.Browsing{Flow: "browser"})
	if err != nil {
		t.Fatal(err)
	}
	awaited()
	listed, err := client.List(ctx, &signinv1.ListRequest{Subject: mcpsignin.Subject("remote").Message()})
	if err != nil || listed.GetSignIns()[0].GetFlow() != attempt.ID {
		t.Fatalf("List during the sign-in = %v, %v, want its ID %s", listed, err, attempt.ID)
	}
	if _, err := client.Cancel(ctx, &signinv1.CancelRequest{Id: attempt.ID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-attempt.Done:
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled sign-in never ended")
	}
	if attempt.Err == nil {
		t.Error("the cancelled sign-in ended as signed in")
	}
	if _, err := client.Answer(ctx, &signinv1.AnswerRequest{Id: attempt.ID, Pasted: "skip"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Answer to the ended sign-in = %v, want NotFound", err)
	}
	draft, err := json.Marshal(map[string]any{"url": web.URL + "/drafted", "auth": "oauth"})
	if err != nil {
		t.Fatal(err)
	}
	for len(reached) > 0 {
		<-reached
	}
	stream, err := client.Start(ctx, &signinv1.StartRequest{Subject: mcpsignin.Subject("drafted").Message(), Draft: string(draft)})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil || first.GetId() == "" {
		t.Fatalf("the first step = %v, %v, want the ID of the sign-in", first, err)
	}
	awaited()
	if _, err := client.Cancel(ctx, &signinv1.CancelRequest{Id: first.GetId()}); err != nil {
		t.Fatal(err)
	}
	for {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("the sign-in ended without its last step: %v", err)
		}
		if step.GetDone() {
			if step.GetFailure() != signinv1.Failure_FAILURE_CANCELLED || step.GetSignIn() != nil {
				t.Errorf("the cancelled sign-in ended with %v, want it cancelled", step)
			}
			break
		}
	}
}
