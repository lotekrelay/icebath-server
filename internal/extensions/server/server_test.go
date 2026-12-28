package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath-server/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath-server/v2/internal/extensions/config"
	extensionssignin "github.com/lotekrelay/icebath-server/v2/internal/extensions/signin"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinserver "github.com/lotekrelay/icebath-server/v2/internal/signin/server"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

func newExtensionHarness(t *testing.T, extra ...extensions.Registrant) (*config.Config, *extensions.Extensions, *server.Server, *service, extensionsv1connect.ExtensionServiceClient) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	for _, r := range extra {
		host.Register(r)
	}
	checks := doctor.New(cfg)
	srv := server.New(cfg)
	verbs := Register(srv, cfg, host, checks, doctorserver.Register(srv, cfg, checks))
	signIns := signin.New(cfg)
	extensionssignin.Register(&signIns.Registry, host)
	signinserver.Register(&srv.Registry, cfg, signIns)
	verbs.SigningIn(signIns)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		signIns.Close()
		host.Close()
		tm.Close()
		cfg.Close()
	})
	client := extensionsv1connect.NewExtensionServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	return cfg, host, srv, verbs.service, client
}

// signingIn returns a client for the SignInService that srv serves.
func signingIn(srv *server.Server) signinv1connect.SignInServiceClient {
	return signinv1connect.NewSignInServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
}

// demoClient returns the subject for the OAuth client in the extension that the sign-in tests install.
func demoClient() *signinv1.Subject {
	return extensionssignin.Subject("oauth-demo", "service").Message()
}

// stepWith reads stream up to its first step want accepts, and fails when the sign-in ends before it.
func stepWith(t *testing.T, stream signinv1connect.SignInServiceStartClientStream, want func(*signinv1.Step) bool) *signinv1.Step {
	t.Helper()
	for {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("the sign-in ended before the step the test waits for: %v", err)
		}
		if want(step) {
			return step
		}
	}
}

// linked accepts the step that shows a sign-in's link, and ended accepts its last step.
func linked(step *signinv1.Step) bool { return step.GetLink() != "" }

func ended(step *signinv1.Step) bool { return step.GetDone() }

func TestGuardsAndOffersAndCatalogFields(t *testing.T) {
	cfg, _, srv, svc, client := newExtensionHarness(t)

	// Check that Offers exposes all advertised extension capabilities.
	features := srv.Capabilities(t.Context()).Features
	for _, want := range []string{"widgets", "extension_events_ready"} {
		if !slices.Contains(features, want) {
			t.Errorf("Capabilities().Features = %v, missing %q", features, want)
		}
	}

	// Check that Guards covers every mutating procedure with server.CanLower.
	guards := svc.Guards()
	wantGuarded := []string{
		extensionsv1connect.ExtensionServiceInstallProcedure,
		extensionsv1connect.ExtensionServiceUpdateProcedure,
		extensionsv1connect.ExtensionServiceUpdateAllProcedure,
		extensionsv1connect.ExtensionServiceTurnProcedure,
		extensionsv1connect.ExtensionServiceRemoveProcedure,
		extensionsv1connect.ExtensionServiceRestartProcedure,
		extensionsv1connect.ExtensionServiceInstallPackProcedure,
		extensionsv1connect.ExtensionServiceExportPackProcedure,
		extensionsv1connect.ExtensionServiceRemovePackProcedure,
		extensionsv1connect.ExtensionServiceAllowProjectProcedure,
		extensionsv1connect.ExtensionServiceTurnProjectProcedure,
		extensionsv1connect.ExtensionServiceForgetProjectProcedure,
		extensionsv1connect.ExtensionServiceSetProjectSettingProcedure,
		extensionsv1connect.ExtensionServicePauseIdleTaskProcedure,
	}
	for _, proc := range wantGuarded {
		if got := guards[proc]; got != server.CanLower {
			t.Errorf("Guards()[%q] = %q, want %q", proc, got, server.CanLower)
		}
	}

	// Every action on the grant for an extension's OAuth client is kept to the user, except to start its sign-in and to answer it.
	signIns := signin.New(cfg)
	extensionssignin.Register(&signIns.Registry, nil)
	for _, action := range []signin.Action{signin.Cancelling, signin.Renewing, signin.SigningOut} {
		if !signIns.Holds(extensionssignin.Subject("oauth-demo", "service"), action) {
			t.Errorf("Holds(%s) = false, want it kept to the user", action)
		}
	}

	// Seeding a fresh cached catalog document verifies that Catalog populates Platforms, Onboarding, and Disclosure.
	catalogURL := cfg.GetString(extensionsconfig.CatalogURL)
	sum := sha256.Sum256([]byte(catalogURL))
	cachePath := filepath.Join(cfg.ProfileDir("default"), "cache", "extensions", "catalogs", hex.EncodeToString(sum[:8])+".json")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{
		"entries": []map[string]any{{
			"name":        "sample-cat",
			"title":       "Sample Catalog",
			"description": "Connects a sample tool. Disclosure: sends sample queries to example.com.",
			"category":    "tools",
			"tier":        "official",
			"version":     "1.0.0",
			"repo":        "https://example.com/sample-cat",
			"commit":      "0123456789abcdef0123456789abcdef01234567",
			"platforms":   []string{"linux", "darwin"},
			"onboarding":  true,
		}},
		"removed": []any{},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := client.Catalog(t.Context(), &extensionsv1.CatalogRequest{Profile: "default", Fresh: false})
	if err != nil {
		t.Fatalf("Catalog error: %v", err)
	}
	if len(resp.GetEntries()) != 1 {
		t.Fatalf("Catalog entries = %d, want 1", len(resp.GetEntries()))
	}
	entry := resp.GetEntries()[0]
	if !slices.Equal(entry.GetPlatforms(), []string{"linux", "darwin"}) {
		t.Errorf("Entry.Platforms = %v, want [linux darwin]", entry.GetPlatforms())
	}
	if !entry.GetOnboarding() {
		t.Error("Entry.Onboarding = false, want true")
	}
	if entry.GetDisclosure() != "sends sample queries to example.com." {
		t.Errorf("Entry.Disclosure = %q, want %q", entry.GetDisclosure(), "sends sample queries to example.com.")
	}
}

type broadcastProcess struct {
	reader *io.PipeReader
	writer *io.PipeWriter
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *broadcastProcess) Read(b []byte) (int, error)  { return p.reader.Read(b) }
func (p *broadcastProcess) Write(b []byte) (int, error) { return p.writer.Write(b) }
func (p *broadcastProcess) Done() <-chan struct{}       { return p.done }
func (p *broadcastProcess) Err() error                  { return nil }
func (p *broadcastProcess) Stop() error {
	p.cancel()
	p.writer.Close()
	p.reader.Close()
	<-p.done
	return nil
}

type broadcastRuntime struct {
	mu   sync.Mutex
	conn *wire.Conn
}

func (*broadcastRuntime) Name() string { return extensions.Program }

func (r *broadcastRuntime) Start(ctx context.Context, _ extensions.Spec) (extensions.Process, error) {
	hostIn, extOut := io.Pipe()
	extIn, hostOut := io.Pipe()
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	conn := wire.NewConn(extIn, extOut, func(_ context.Context, frame *protocolv1.Frame) (proto.Message, error) {
		switch frame.GetBody().(type) {
		case *protocolv1.Frame_Load:
			return &protocolv1.Registrations{Protocol: wire.Version}, nil
		case *protocolv1.Frame_Unload:
			return nil, nil
		}
		return nil, wire.Unknown("Unsupported call.")
	})
	r.mu.Lock()
	r.conn = conn
	r.mu.Unlock()
	go func() {
		defer close(done)
		defer extOut.Close()
		defer extIn.Close()
		conn.Run(runCtx)
	}()
	return &broadcastProcess{reader: hostIn, writer: hostOut, cancel: cancel, done: done}, nil
}

func (r *broadcastRuntime) emit(t *testing.T, event string, payload map[string]any) int32 {
	t.Helper()
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	st, err := structpb.NewStruct(payload)
	if err != nil {
		t.Fatal(err)
	}
	reqAny, err := anypb.New(&protocolv1.BroadcastEvent{Event: event, Payload: st})
	if err != nil {
		t.Fatal(err)
	}
	var count protocolv1.Count
	if err := conn.Call(t.Context(), &protocolv1.Frame{Body: &protocolv1.Frame_Ask{Ask: &protocolv1.Ask{Request: reqAny}}}, &count); err != nil {
		t.Fatalf("emit %q error: %v", event, err)
	}
	return count.GetCount()
}

func TestEventsReadySentinelSequenceFilteringAndOverflow(t *testing.T) {
	rt := &broadcastRuntime{}
	cfg, host, _, _, client := newExtensionHarness(t, extensions.Parts{Run: []extensions.Runtime{rt}})

	extDir := filepath.Join(extensions.Folder(cfg), "emitter")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile),
		[]byte("name: emitter\ntitle: Emitter\nruntime: program\nentry: [run.bin]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(extensionsconfig.Of("emitter", extensionsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	if _, ok := host.Guest(cfg, "emitter"); !ok {
		t.Fatal("failed to start emitter guest")
	}

	streamCtx, cancelStreams := context.WithCancel(t.Context())
	defer cancelStreams()

	allStream, err := client.Events(streamCtx, &extensionsv1.EventsRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Events(all) error: %v", err)
	}
	defer allStream.Close()

	filteredStream, err := client.Events(streamCtx, &extensionsv1.EventsRequest{Profile: "default", Names: []string{"emitter.ping"}})
	if err != nil {
		t.Fatalf("Events(filtered) error: %v", err)
	}
	defer filteredStream.Close()

	// Both streams must emit the sequence 0 ready sentinel immediately on open.
	readyAll, err := allStream.Receive()
	if err != nil {
		t.Fatalf("allStream ready error: %v", err)
	}
	if readyAll.GetSequence() != 0 || readyAll.GetName() != "" || readyAll.GetDropped() != 0 || readyAll.GetAt() == nil {
		t.Errorf("allStream ready sentinel = %+v, want sequence=0 empty name non-nil at", readyAll)
	}
	readyFiltered, err := filteredStream.Receive()
	if err != nil {
		t.Fatalf("filteredStream ready error: %v", err)
	}
	if readyFiltered.GetSequence() != 0 || readyFiltered.GetName() != "" {
		t.Errorf("filteredStream ready sentinel = %+v, want sequence=0 empty name", readyFiltered)
	}

	// Emit two events: the first matches the filter, and the second does not.
	rt.emit(t, "other", map[string]any{"n": 1})
	rt.emit(t, "ping", map[string]any{"n": 2})

	ev1, err := allStream.Receive()
	if err != nil {
		t.Fatalf("allStream ev1 error: %v", err)
	}
	ev2, err := allStream.Receive()
	if err != nil {
		t.Fatalf("allStream ev2 error: %v", err)
	}
	if ev1.GetName() != "emitter.other" || ev1.GetSequence() != 1 || ev1.GetDropped() != 0 {
		t.Errorf("ev1 = (%q, seq=%d, dropped=%d), want (emitter.other, 1, 0)", ev1.GetName(), ev1.GetSequence(), ev1.GetDropped())
	}
	if ev2.GetName() != "emitter.ping" || ev2.GetSequence() != 2 || ev2.GetDropped() != 0 {
		t.Errorf("ev2 = (%q, seq=%d, dropped=%d), want (emitter.ping, 2, 0)", ev2.GetName(), ev2.GetSequence(), ev2.GetDropped())
	}

	fev, err := filteredStream.Receive()
	if err != nil {
		t.Fatalf("filteredStream ev error: %v", err)
	}
	if fev.GetName() != "emitter.ping" || fev.GetSequence() != 1 || fev.GetDropped() != 0 {
		t.Errorf("filtered ev = (%q, seq=%d, dropped=%d), want (emitter.ping, 1, 0)", fev.GetName(), fev.GetSequence(), fev.GetDropped())
	}

	// Verify slow-consumer overflow tracking via Hear: fill the 64-item buffer, drop 6 events, then verify Dropped == 6.
	ch, stop := host.Hear("default", "emitter.")
	defer stop()
	for i := range 70 {
		rt.emit(t, fmt.Sprintf("burst-%d", i+1), map[string]any{"i": i + 1})
	}
	// Drain one slot so the next event is delivered with the accumulated dropped count.
	first := <-ch
	if first.Sequence != 1 || first.Dropped != 0 {
		t.Fatalf("first buffered event = (seq=%d, dropped=%d), want (1, 0)", first.Sequence, first.Dropped)
	}
	rt.emit(t, "burst-71", map[string]any{"i": 71})
	var last extensions.Broadcast
	for range 64 {
		last = <-ch
	}
	if last.Sequence != 71 || last.Dropped != 6 || last.Name != "emitter.burst-71" {
		t.Errorf("after overflow last event = (%q, seq=%d, dropped=%d), want (emitter.burst-71, 71, 6)",
			last.Name, last.Sequence, last.Dropped)
	}
}

func TestExtensionOAuthRemoteLocalAndCancelFlows(t *testing.T) {
	var mu sync.Mutex
	var expectedChallenge string
	var expectedRedirect string
	tokenCalls := 0

	oauthServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		tokenCalls++
		challenge := expectedChallenge
		redirect := expectedRedirect
		mu.Unlock()

		grantType := r.FormValue("grant_type")
		switch grantType {
		case "authorization_code":
			if r.FormValue("client_id") != "demo-client-id" {
				http.Error(w, `{"error":"invalid_client"}`, http.StatusBadRequest)
				return
			}
			if redirect != "" && r.FormValue("redirect_uri") != redirect {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			if challenge != "" {
				sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
				gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
				if gotChallenge != challenge {
					http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-1","expires_in":3600,"scope":"read"}`, tokenCalls)
		case "refresh_token":
			if r.FormValue("refresh_token") != "refresh-1" {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":"access-refreshed","refresh_token":"refresh-2","expires_in":3600,"scope":"read"}`)
		default:
			http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
		}
	}))
	t.Cleanup(oauthServer.Close)

	certPath := filepath.Join(t.TempDir(), "oauth-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: oauthServer.Certificate().Raw})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certPath)
	t.Setenv("OAUTH_DEMO_CLIENT_ID", "demo-client-id")

	cfg, _, srv, _, _ := newExtensionHarness(t)
	client := signingIn(srv)
	extDir := filepath.Join(extensions.Folder(cfg), "oauth-demo")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`name: oauth-demo
title: OAuth Demo
needs: [OAUTH_DEMO_CLIENT_ID]
oauth:
  - id: service
    authorize_url: %s/authorize
    token_url: %s/token
    scopes: [read]
    client_id_env: OAUTH_DEMO_CLIENT_ID
    hosts: [api.example.com]
`, oauthServer.URL, oauthServer.URL)
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()

	// 1. List initially reports signed_out with frontend-neutral Detail (no hardcoded slash command).
	initial, err := client.List(ctx, &signinv1.ListRequest{Profile: "default", Subject: demoClient()})
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(initial.GetSignIns()) != 1 {
		t.Fatalf("List len = %d, want 1", len(initial.GetSignIns()))
	}
	if st := initial.GetSignIns()[0]; st.GetState() != signinv1.State_STATE_SIGNED_OUT ||
		!strings.Contains(st.GetDetail(), "/extensions signin oauth-demo:service") || !strings.Contains(st.GetDetail(), "from your icebath client") {
		t.Errorf("initial SignIn = (%v, detail=%q), want signed_out with the command that signs in", st.GetState(), st.GetDetail())
	}

	// 2. The remote SignIn flow completes via Answer with PKCE verification.
	remoteStream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: demoClient(), Remote: true})
	if err != nil {
		t.Fatalf("Start(remote) error: %v", err)
	}
	defer remoteStream.Close()

	openStep := stepWith(t, remoteStream, linked)
	if openStep.GetId() == "" || openStep.GetRedirect() == "" || openStep.GetLink() == "" {
		t.Fatalf("Start(remote) open = %+v, want non-empty url, flow_id, and redirect_uri", openStep)
	}
	authURL, err := url.Parse(openStep.GetLink())
	if err != nil {
		t.Fatalf("parse authorize url: %v", err)
	}
	mu.Lock()
	expectedChallenge = authURL.Query().Get("code_challenge")
	expectedRedirect = openStep.GetRedirect()
	mu.Unlock()

	// Invalid pasted text returns InvalidArgument and leaves the flow active.
	if _, err := client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: openStep.GetId(), Pasted: "not-a-callback"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Answer(invalid) code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}

	// Unknown flow ID returns NotFound.
	if _, err := client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: "missing-flow", Pasted: openStep.GetRedirect() + "?code=abc&state=xyz"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Answer(unknown) code = %v, want CodeNotFound", connect.CodeOf(err))
	}

	// Valid pasted callback URL completes the sign-in flow and stores the grant.
	pasted := openStep.GetRedirect() + "?code=remote-code&state=" + url.QueryEscape(authURL.Query().Get("state"))
	if _, err := client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: openStep.GetId(), Pasted: pasted}); err != nil {
		t.Fatalf("Answer(valid) error: %v", err)
	}

	doneStep := stepWith(t, remoteStream, ended)
	if doneStep.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_IN {
		t.Fatalf("Start(remote) done = %+v, want state=signed_in", doneStep)
	}

	// After completion, the flow must be cleaned up from the registry.
	if _, err := client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: openStep.GetId(), Pasted: pasted}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Answer(after done) code = %v, want CodeNotFound", connect.CodeOf(err))
	}

	// 3. Renew and SignOut.
	refreshed, err := client.Renew(ctx, &signinv1.RenewRequest{Profile: "default", Subject: demoClient()})
	if err != nil || refreshed.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_IN {
		t.Fatalf("Renew = (%+v, %v), want signed_in", refreshed, err)
	}
	signedOut, err := client.SignOut(ctx, &signinv1.SignOutRequest{Profile: "default", Subject: demoClient()})
	if err != nil || signedOut.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_OUT ||
		!strings.Contains(signedOut.GetSignIn().GetDetail(), "/extensions signin oauth-demo:service") || !strings.Contains(signedOut.GetSignIn().GetDetail(), "from your icebath client") {
		t.Fatalf("SignOut = (%+v, %v), want signed_out with the command that signs in", signedOut, err)
	}

	// 4. Cancel cancels an in-flight flow cleanly.
	cancelStream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: demoClient(), Remote: true})
	if err != nil {
		t.Fatalf("Start(cancel test) error: %v", err)
	}
	defer cancelStream.Close()
	cancelOpen := stepWith(t, cancelStream, linked)
	flowToCancel := cancelOpen.GetId()
	if _, err := client.Cancel(ctx, &signinv1.CancelRequest{Profile: "default"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Cancel(empty) code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}
	if _, err := client.Cancel(ctx, &signinv1.CancelRequest{Profile: "default", Id: flowToCancel}); err != nil {
		t.Fatalf("Cancel error: %v", err)
	}
	if stopped := stepWith(t, cancelStream, ended); stopped.GetFailure() != signinv1.Failure_FAILURE_CANCELLED {
		t.Errorf("cancelled sign-in ended with %v, want FAILURE_CANCELLED", stopped)
	}
	// Idempotent second cancel returns nil.
	if _, err := client.Cancel(ctx, &signinv1.CancelRequest{Profile: "default", Id: flowToCancel}); err != nil {
		t.Errorf("Cancel(repeat) error = %v, want nil", err)
	}

	// 5. Local loopback SignIn completes via direct HTTP callback to RedirectUri.
	localStream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: demoClient(), Here: true})
	if err != nil {
		t.Fatalf("Start(local) error: %v", err)
	}
	defer localStream.Close()
	localOpen := stepWith(t, localStream, linked)
	localAuthURL, err := url.Parse(localOpen.GetLink())
	if err != nil {
		t.Fatalf("parse local authorize url: %v", err)
	}
	mu.Lock()
	expectedChallenge = localAuthURL.Query().Get("code_challenge")
	expectedRedirect = localOpen.GetRedirect()
	mu.Unlock()

	cbClient := &http.Client{Timeout: 5 * time.Second}
	cbResp, err := cbClient.Get(localOpen.GetRedirect() + "?code=local-code&state=" + url.QueryEscape(localAuthURL.Query().Get("state")))
	if err != nil {
		t.Fatalf("local loopback callback GET error: %v", err)
	}
	cbResp.Body.Close()
	localDone := stepWith(t, localStream, ended)
	if localDone.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_IN {
		t.Errorf("Start(local) done = %v, want signed in", localDone)
	}

	// 6. A pasted address with another sign-in's state, or none, is refused with InvalidArgument before its code is used: nothing is
	// exchanged or stored, the flow keeps waiting, and the address of this sign-in still completes it.
	if _, err := client.SignOut(ctx, &signinv1.SignOutRequest{Profile: "default", Subject: demoClient()}); err != nil {
		t.Fatalf("SignOut before mismatch test: %v", err)
	}
	badStateStream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: demoClient(), Remote: true})
	if err != nil {
		t.Fatalf("Start(bad state) error: %v", err)
	}
	defer badStateStream.Close()
	badOpen := stepWith(t, badStateStream, linked)
	badAuthURL, err := url.Parse(badOpen.GetLink())
	if err != nil {
		t.Fatalf("parse authorize url: %v", err)
	}
	mu.Lock()
	expectedChallenge = badAuthURL.Query().Get("code_challenge")
	expectedRedirect = badOpen.GetRedirect()
	callsBefore := tokenCalls
	mu.Unlock()
	const stray = "The pasted address carries the state of another sign-in, or none, so it was not used. Paste the address the " +
		"browser ended on for this sign-in."
	for _, query := range []string{"?code=spoofed&state=wrong-state", "?code=spoofed"} {
		_, err := client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: badOpen.GetId(), Pasted: badOpen.GetRedirect() + query})
		refused, ok := errors.AsType[*connect.Error](err)
		if !ok || refused.Code() != connect.CodeInvalidArgument || refused.Message() != stray {
			t.Fatalf("Answer(%s) error = %v, want InvalidArgument saying %q", query, err, stray)
		}
	}
	mu.Lock()
	exchanged := tokenCalls - callsBefore
	mu.Unlock()
	if exchanged != 0 {
		t.Fatalf("refused addresses caused %d token requests, want none", exchanged)
	}
	afterMismatch, err := client.List(ctx, &signinv1.ListRequest{Profile: "default", Subject: demoClient()})
	if err != nil {
		t.Fatalf("List after mismatch error: %v", err)
	}
	if afterMismatch.GetSignIns()[0].GetState() != signinv1.State_STATE_SIGNED_OUT {
		t.Errorf("state after state mismatch = %v, want signed_out", afterMismatch.GetSignIns()[0].GetState())
	}
	if _, err := client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: badOpen.GetId(),
		Pasted: badOpen.GetRedirect() + "?code=own-code&state=" + url.QueryEscape(badAuthURL.Query().Get("state"))}); err != nil {
		t.Fatalf("Answer(own state) after the refused addresses error: %v", err)
	}
	ownDone := stepWith(t, badStateStream, ended)
	if ownDone.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_IN {
		t.Fatalf("Start(bad state) done = %+v, want the flow completed by its own address with state=signed_in", ownDone)
	}
}

// TestCancelSignInDuringTheTokenExchangeEndsItCancelled verifies that a sign-in cancelled after the browser answered, while the code is
// being exchanged for a token, ends as cancelled and stores nothing, rather than reporting a failed token request.
func TestCancelSignInDuringTheTokenExchangeEndsItCancelled(t *testing.T) {
	exchanging, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	oauthServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		once.Do(func() { close(exchanging) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600,"scope":"read"}`)
	}))
	t.Cleanup(oauthServer.Close)
	t.Cleanup(func() { close(release) })
	certPath := filepath.Join(t.TempDir(), "oauth-ca.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: oauthServer.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certPath)
	t.Setenv("OAUTH_DEMO_CLIENT_ID", "demo-client-id")

	cfg, _, srv, _, _ := newExtensionHarness(t)
	client := signingIn(srv)
	extDir := filepath.Join(extensions.Folder(cfg), "oauth-demo")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("name: oauth-demo\ntitle: OAuth Demo\nneeds: [OAUTH_DEMO_CLIENT_ID]\noauth:\n  - id: service\n"+
		"    authorize_url: %s/authorize\n    token_url: %s/token\n    scopes: [read]\n    client_id_env: OAUTH_DEMO_CLIENT_ID\n"+
		"    hosts: [api.example.com]\n", oauthServer.URL, oauthServer.URL)
	if err := os.WriteFile(filepath.Join(extDir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	stream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: demoClient(), Remote: true})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	defer stream.Close()
	open := stepWith(t, stream, linked)
	address, err := url.Parse(open.GetLink())
	if err != nil {
		t.Fatal(err)
	}
	// A client reads its sign-in's steps when they come, and the sign-in continues only when its steps are taken.
	last := make(chan *signinv1.Step, 1)
	go func() {
		defer close(last)
		for {
			step, err := stream.Receive()
			if err != nil {
				return
			}
			if ended(step) {
				last <- step
				return
			}
		}
	}()
	pasted := open.GetRedirect() + "?code=pasted-code&state=" + url.QueryEscape(address.Query().Get("state"))
	if _, err := client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: open.GetId(), Pasted: pasted}); err != nil {
		t.Fatalf("Answer error: %v", err)
	}
	select {
	case <-exchanging:
	case stopped := <-last:
		t.Fatalf("the sign-in ended before it exchanged its code: %v", stopped)
	case <-time.After(5 * time.Second):
		t.Fatal("the sign-in never began to exchange its code")
	}
	if _, err := client.Cancel(ctx, &signinv1.CancelRequest{Profile: "default", Id: open.GetId()}); err != nil {
		t.Fatalf("Cancel error: %v", err)
	}
	select {
	case stopped := <-last:
		if stopped.GetFailure() != signinv1.Failure_FAILURE_CANCELLED {
			t.Errorf("a sign-in cancelled during the token exchange ended with %v, want FAILURE_CANCELLED", stopped)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled sign-in did not send a last step")
	}
	listed, err := client.List(ctx, &signinv1.ListRequest{Profile: "default", Subject: demoClient()})
	if err != nil {
		t.Fatal(err)
	}
	if state := listed.GetSignIns()[0].GetState(); state != signinv1.State_STATE_SIGNED_OUT {
		t.Errorf("state after a cancelled sign-in = %v, want signed_out", state)
	}
}

// TestSignInsOfExtensionsAreNamedByTheirClient verifies that each OAuth client an extension declares is listed with the state of its grant
// and what a sign-in lacks, that a name without a client or for an unknown extension or client is refused, that a sign-in with a method it
// does not have or without its client ID does not start, and that signing out lists only the grants that existed. One of those grants is
// for a client the manifest does not declare any more.
func TestSignInsOfExtensionsAreNamedByTheirClient(t *testing.T) {
	t.Setenv("OAUTH_DEMO_CLIENT_ID", "")
	cfg, host, srv, _, _ := newExtensionHarness(t)
	client, ctx := signingIn(srv), t.Context()
	folder := filepath.Join(extensions.Folder(cfg), "oauth-demo")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	const manifest = "name: oauth-demo\ntitle: OAuth Demo\nneeds: [OAUTH_DEMO_CLIENT_ID]\noauth:\n" +
		"  - id: service\n    authorize_url: https://page.example.com/authorize\n    token_url: https://token.example.com/token\n" +
		"    scopes: [read]\n    client_id_env: OAUTH_DEMO_CLIENT_ID\n    hosts: [api.example.com]\n" +
		"  - id: spare\n    authorize_url: https://page.example.com/authorize\n    token_url: https://token.example.com/token\n" +
		"    scopes: [read]\n    client_id_env: OAUTH_DEMO_CLIENT_ID\n    hosts: [api.example.com]\n"
	if err := os.WriteFile(filepath.Join(folder, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	installed, ok := host.Extension(cfg, "oauth-demo")
	if !ok || installed.Manifest == nil || len(installed.Manifest.OAuth) != 2 {
		t.Fatalf("the installed extension = %+v, want its two clients read", installed)
	}
	service, spare := installed.Manifest.OAuth[0].Fingerprint(), installed.Manifest.OAuth[1].Fingerprint()
	grants, err := json.Marshal(map[string]map[string]string{"service": {"access_token": "access-a", "refresh_token": "refresh-a",
		"expires": "2100-01-02T03:04:05Z", "fingerprint": service}, "spare": {"dead": "invalid_grant", "fingerprint": spare},
		"former": {"access_token": "access-b", "fingerprint": "of-a-client-it-declared-once"}})
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(cfg.ProfileDir("default"), "extension-state", "oauth-demo")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "oauth.json"), grants, 0o600); err != nil {
		t.Fatal(err)
	}
	named := func(name string) *signinv1.Subject { return &signinv1.Subject{Kind: signin.Extension, Name: name} }
	listed, err := client.List(ctx, &signinv1.ListRequest{Profile: "default", Subject: named("")})
	if err != nil || len(listed.GetSignIns()) != 2 {
		t.Fatalf("List = %v, %v, want the two clients", listed, err)
	}
	held, revoked := listed.GetSignIns()[0], listed.GetSignIns()[1]
	if held.GetSubject().GetName() != "oauth-demo:service" || held.GetTitle() != "oauth-demo:service" ||
		held.GetAbout() != "OAuth client for OAuth Demo" || held.GetState() != signinv1.State_STATE_SIGNED_IN || !held.GetRenews() ||
		!held.GetSignsOut() || held.GetExpires().AsTime().Year() != 2100 || held.GetPageHost() != "page.example.com" ||
		held.GetTokenHost() != "token.example.com" || !slices.Equal(held.GetHosts(), []string{"api.example.com"}) ||
		!slices.Equal(held.GetScopes(), []string{"read"}) || len(held.GetMethods()) != 1 || !held.GetMethods()[0].GetLoopback() {
		t.Errorf("the signed-in client = %v, want where it signs in to and that it renews and signs out", held)
	}
	if !strings.Contains(held.GetUnready(), "OAUTH_DEMO_CLIENT_ID") {
		t.Errorf("a client without its client ID is unready with %q, want the variable it lacks", held.GetUnready())
	}
	if revoked.GetState() != signinv1.State_STATE_REVOKED || revoked.GetRenews() || !revoked.GetSignsOut() ||
		!strings.Contains(revoked.GetDetail(), "invalid_grant") {
		t.Errorf("the client with an ended grant = %v, want it revoked with the reason", revoked)
	}
	for _, name := range []string{"oauth-demo", ":service", "oauth-demo:", "nothing:service", "oauth-demo:nothing"} {
		if _, err := client.List(ctx, &signinv1.ListRequest{Profile: "default", Subject: named(name)}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("List(%q) = %v, want NotFound", name, err)
		}
	}
	started := func(name, method string) error {
		stream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: named(name), Method: method, Remote: true})
		if err != nil {
			return err
		}
		defer stream.Close()
		_, err = stream.Receive()
		return err
	}
	if err := started("oauth-demo:service", "device"); connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "device") {
		t.Errorf("Start with a method the client does not have = %v, want NotFound naming it", err)
	}
	if err := started("oauth-demo:service", ""); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "OAUTH_DEMO_CLIENT_ID") {
		t.Errorf("Start without the client ID = %v, want FailedPrecondition naming what it lacks", err)
	}
	if _, err := client.Renew(ctx, &signinv1.RenewRequest{Profile: "default", Subject: named("oauth-demo:spare")}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition {
		t.Errorf("Renew for a revoked grant = %v, want FailedPrecondition", err)
	}
	signOut := func(name string, all bool, said string, cleared ...string) {
		t.Helper()
		out, err := client.SignOut(ctx, &signinv1.SignOutRequest{Profile: "default", Subject: named(name), All: all})
		if err != nil {
			t.Fatalf("SignOut(%q) = %v", name, err)
		}
		var names []string
		for _, subject := range out.GetCleared() {
			names = append(names, subject.GetName())
		}
		if !slices.Equal(names, cleared) || !strings.HasPrefix(out.GetSaid(), said) {
			t.Errorf("SignOut(%q) cleared %v and said %q, want %v cleared and %q", name, names, out.GetSaid(), cleared, said)
		}
	}
	signOut("oauth-demo:service", false, "Signed out of oauth-demo:service.", "oauth-demo:service")
	signOut("oauth-demo:service", false, "This profile was not signed in to oauth-demo:service.")
	signOut("oauth-demo:former", false, "Signed out of oauth-demo:former.", "oauth-demo:former")
	signOut("", true, "Signed out of every extension's OAuth clients.", "oauth-demo:spare")
	signOut("", true, "No extension has a saved sign-in.")
	if _, err := client.SignOut(ctx, &signinv1.SignOutRequest{Profile: "default", Subject: named("nothing:service")}); err == nil ||
		!strings.Contains(err.Error(), "not installed") {
		t.Errorf("SignOut for an extension that is not installed = %v, want it refused", err)
	}
}
