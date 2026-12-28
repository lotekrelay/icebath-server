package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/models"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	codexappconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexsignin "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/codexappserver/signin"
	codexapptransport "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath-server/v2/internal/provider/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinserver "github.com/lotekrelay/icebath-server/v2/internal/signin/server"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/transport"
	codexappserverv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/codexappserver/v1"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

// TestMain plays the Codex program when a test of this package runs this test binary as one, which reports a version for
// `--version` and answers the app server's initialize and sign-in calls for `app-server`, and runs the tests otherwise.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version":
			fmt.Println("codex-cli 0.125.0")
			os.Exit(0)
		case "app-server":
			os.Exit(answerCodex(os.Stdin, os.Stdout))
		}
	}
	os.Exit(m.Run())
}

// Files in the CODEX_HOME for a test with a Codex that keeps an account. The first says that it does, and the second has the answer to
// account/read.
const (
	keepsAccount = "icebath-test-keeps-account"
	keptAccount  = "icebath-test-account.json"
)

// What account/read answers without an account, and once a sign-in finished.
const (
	noAccount     = `{"account":null,"requiresOpenaiAuth":true}`
	signedAccount = `{"account":{"type":"chatgpt","email":"me@example.com","planType":"plan-a"},"requiresOpenaiAuth":true}`
)

// answerCodex answers each JSON-RPC request read from in on out until in ends. It answers initialize with an agent name, a sign-in start
// with an address and device code that are unique to this process, and any other request with an empty result. In a CODEX_HOME that keeps
// an account it also reads that account, drops it for a sign-out, and finishes a sign-in at once.
func answerCodex(in io.Reader, out io.Writer) int {
	account := filepath.Join(os.Getenv("CODEX_HOME"), keptAccount)
	_, err := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), keepsAccount))
	keeps := os.Getenv("CODEX_HOME") != "" && err == nil
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for lines.Scan() {
		var call struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(lines.Bytes(), &call) != nil || len(call.ID) == 0 || call.Method == "" {
			continue
		}
		var result any = map[string]any{}
		var notice map[string]any
		switch call.Method {
		case "initialize":
			result = map[string]any{"userAgent": "codex-test"}
		case "account/login/start":
			pid := os.Getpid()
			result = map[string]any{"type": "chatgptDeviceCode", "loginId": fmt.Sprintf("login-%d", pid),
				"authUrl": fmt.Sprintf("https://auth.example.com/device?flow=%d", pid), "userCode": fmt.Sprintf("CODE-%d", pid)}
			if keeps {
				if os.WriteFile(account, []byte(signedAccount), 0o600) != nil {
					return 1
				}
				notice = map[string]any{"jsonrpc": "2.0", "method": "account/login/completed",
					"params": map[string]any{"loginId": fmt.Sprintf("login-%d", pid), "success": true}}
			}
		case "account/read":
			if keeps {
				held, err := os.ReadFile(account)
				if err != nil {
					return 1
				}
				result = json.RawMessage(held)
			}
		case "account/logout":
			if keeps && os.WriteFile(account, []byte(noAccount), 0o600) != nil {
				return 1
			}
		}
		answer, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
		if _, err := out.Write(append(answer, '\n')); err != nil {
			return 1
		}
		if notice != nil {
			told, _ := json.Marshal(notice)
			if _, err := out.Write(append(told, '\n')); err != nil {
				return 1
			}
		}
	}
	return 0
}

// specs offers one provider kind that speaks the OpenAI Responses API, which the Codex app can carry.
type specs struct{}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeCodexResponses}}
}

// codexed returns CodexAppService over a fresh settings folder whose default profile is active and runs this test binary as Codex.
func codexed(t *testing.T) (*service, *config.Config, *provider.Provider) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	codexappconfig.Register(cfg)
	providers := provider.New(cfg)
	providers.Register(specs{})
	tm := terminal.New(cfg, nil)
	pk := packages.New(cfg)
	wires := &transport.Registry{}
	providers.Describe(wires.Traits)
	codex := codexapptransport.Register(wires, cfg, &providers.Registry, &sessions.Registry{}, &tools.Registry{},
		&pk.Registry, &tm.Registry, &server.Registry{}, &models.New(cfg, &providers.Registry).Registry)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		codex.Close()
		tm.Close()
		cfg.Close()
	})
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(codexappconfig.Program, program); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, codex: codex, providers: &providers.Registry}, cfg, providers
}

// TestUseSentAgainSwitchesOnce verifies that CodexAppService.Use sent again with the request ID of an earlier request answers as that
// request did without switching the provider again, and switches it again under another request ID or none.
func TestUseSentAgainSwitchesOnce(t *testing.T) {
	svc, cfg, providers := codexed(t)
	if _, err := providers.Add(cfg, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	mode := providerconfig.Key + ".acme." + providerconfig.APIMode
	codex := func() {
		if err := cfg.Set(mode, string(provider.ModeCodexAppServer)); err != nil {
			t.Fatal(err)
		}
	}
	native := func() bool {
		instance, _ := providers.Instance(cfg, "acme")
		return instance.Spec.Mode != provider.ModeCodexAppServer
	}
	use := func(id string) (*codexappserverv1.UseResponse, error) {
		return svc.Use(context.Background(), &codexappserverv1.UseRequest{Provider: "acme", RequestId: id})
	}
	codex()
	first, err := use("request-a")
	if err != nil || first.GetAlready() || !native() {
		t.Fatalf("the first switch off the Codex app = %v, %v, want the provider switched back", first, err)
	}
	codex()
	again, err := use("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the switch sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	if native() {
		t.Fatal("the switch sent again with its request ID switched the provider again")
	}
	for _, id := range []string{"request-b", ""} {
		if switched, err := use(id); err != nil || switched.GetAlready() || !native() {
			t.Fatalf("the switch with request ID %q = %v, %v, want the provider switched back again", id, switched, err)
		}
		codex()
	}
}

// TestSignInSentAgainStartsOneFlow verifies that a sign-in to Codex shows Codex's address and device code. A request with the request ID
// from a sign-in that ended gets that sign-in's last step without starting a login in Codex. Another request ID, or none, starts a new
// login. A newer sign-in replaces an older sign-in that is still running.
func TestSignInSentAgainStartsOneFlow(t *testing.T) {
	svc, cfg, _ := codexed(t)
	signIns := signin.New(cfg)
	codexsignin.Register(&signIns.Registry, svc.codex)
	t.Cleanup(func() { signIns.Close() })
	registry := &server.Registry{}
	signinserver.Register(registry, cfg, signIns)
	services := connect.NewServer()
	registry.Mount(services)
	client := signinv1connect.NewSignInServiceClient(connect.NewClient(connectinprocess.New(services)))
	start := func(id string) signinv1connect.SignInServiceStartClientStream {
		t.Helper()
		stream, err := client.Start(t.Context(), &signinv1.StartRequest{Subject: codexsignin.Subject.Message(), Method: codexsignin.Device,
			RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.Close() })
		return stream
	}
	next := func(stream signinv1connect.SignInServiceStartClientStream, want func(*signinv1.Step) bool) *signinv1.Step {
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
	coded := func(step *signinv1.Step) bool { return step.GetLink() != "" && step.GetCode() != "" }
	done := func(step *signinv1.Step) bool { return step.GetDone() }

	first := start("request-a")
	shown := next(first, coded)
	if _, err := client.Cancel(t.Context(), &signinv1.CancelRequest{Id: shown.GetId()}); err != nil {
		t.Fatal(err)
	}
	ended := next(first, done)
	if ended.GetFailure() != signinv1.Failure_FAILURE_CANCELLED {
		t.Fatalf("the cancelled sign-in ended with %v, want it cancelled", ended)
	}
	// The stream closes once the request is answered, so the same request finds its answer.
	if _, err := first.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("after its last step the sign-in's stream gave %v, want its end", err)
	}
	if again := next(start("request-a"), func(step *signinv1.Step) bool { return coded(step) || done(step) }); !proto.Equal(again, ended) {
		t.Errorf("the sign-in sent again with its request ID = %v, want the first one's last step %v", again, ended)
	}
	seen := map[string]bool{shown.GetLink(): true}
	var before signinv1connect.SignInServiceStartClientStream
	for i, id := range []string{"request-b", ""} {
		stream := start(id)
		other := next(stream, coded)
		if seen[other.GetLink()] {
			t.Fatalf("the sign-in with request ID %q = %v, want its own login", id, other)
		}
		seen[other.GetLink()] = true
		if i > 0 {
			if replaced := next(before, done); replaced.GetFailure() != signinv1.Failure_FAILURE_REPLACED {
				t.Errorf("the sign-in a newer one took over ended with %v, want it replaced", replaced)
			}
		}
		before = stream
	}
}

// TestCodexIsAskedWhoIsSignedIn verifies that Codex's own sign-in is listed without starting Codex until a client asks to look. A look
// distinguishes a signed-in Codex, a signed-out Codex and a Codex that does not need an account. A sign-in with a code ends with the
// signed-in account. Signing out returns the account only when there was one. A list of every sign-in still succeeds when Codex cannot
// start.
func TestCodexIsAskedWhoIsSignedIn(t *testing.T) {
	svc, cfg, _ := codexed(t)
	home := t.TempDir()
	answers := func(account string) {
		t.Helper()
		for name, text := range map[string]string{keepsAccount: "", keptAccount: account} {
			if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	answers(noAccount)
	if err := cfg.Set(codexappconfig.Folder, home); err != nil {
		t.Fatal(err)
	}
	signIns := signin.New(cfg)
	codexsignin.Register(&signIns.Registry, svc.codex)
	t.Cleanup(func() { signIns.Close() })
	registry := &server.Registry{}
	signinserver.Register(registry, cfg, signIns)
	services := connect.NewServer()
	registry.Mount(services)
	client := signinv1connect.NewSignInServiceClient(connect.NewClient(connectinprocess.New(services)))
	list := func(look bool) *signinv1.SignIn {
		t.Helper()
		listed, err := client.List(t.Context(), &signinv1.ListRequest{Subject: codexsignin.Subject.Message(), Look: look})
		if err != nil || len(listed.GetSignIns()) != 1 {
			t.Fatalf("List(look=%v) = %v, %v, want the sign-in of Codex", look, listed, err)
		}
		return listed.GetSignIns()[0]
	}
	if unasked := list(false); unasked.GetState() != signinv1.State_STATE_UNSPECIFIED || !unasked.GetSignsOut() ||
		len(unasked.GetMethods()) != 2 || !strings.Contains(unasked.GetDetail(), codexappconfig.SignIn) {
		t.Errorf("the sign-in without a look = %v, want no state, both methods and the setting that has Codex use it", unasked)
	}
	if err := cfg.Set(codexappconfig.SignIn, codexappconfig.ByCodex); err != nil {
		t.Fatal(err)
	}
	if out := list(true); out.GetState() != signinv1.State_STATE_SIGNED_OUT || out.GetSignsOut() || out.GetDetail() != "" {
		t.Errorf("the sign-in of a Codex without an account = %v, want it signed out", out)
	}
	answers(`{"account":null,"requiresOpenaiAuth":false}`)
	if unneeded := list(true); unneeded.GetState() != signinv1.State_STATE_UNNEEDED || unneeded.GetSignsOut() {
		t.Errorf("the sign-in of a Codex that needs no account = %v, want it unneeded", unneeded)
	}
	answers(noAccount)

	last := func(method string) (*signinv1.Step, error) {
		stream, err := client.Start(t.Context(), &signinv1.StartRequest{Subject: codexsignin.Subject.Message(), Method: method})
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		for {
			if step, err := stream.Receive(); err != nil || step.GetDone() {
				return step, err
			}
		}
	}
	if _, err := last("pigeon"); connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "browser or device") {
		t.Errorf("Start with a method Codex does not have = %v, want NotFound naming the ones it has", err)
	}
	signed, err := last("Device")
	if err != nil || signed.GetIdentity() != "me@example.com" || signed.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_IN {
		t.Fatalf("the sign-in ended with %v, %v, want me@example.com signed in", signed, err)
	}
	held := list(true)
	details := map[string]string{}
	for _, detail := range held.GetDetails() {
		details[detail.GetName()] = detail.GetValue()
	}
	if held.GetState() != signinv1.State_STATE_SIGNED_IN || held.GetIdentity() != "me@example.com" || !held.GetSignsOut() ||
		details["Signed in with"] != "chatgpt" || details["Plan"] != "plan-a" {
		t.Errorf("the sign-in after it = %v, want who signed in, with what and on which plan", held)
	}
	for _, want := range []struct {
		cleared int
		said    string
	}{{1, "Codex is signed out."}, {0, "Codex was not signed in"}} {
		out, err := client.SignOut(t.Context(), &signinv1.SignOutRequest{Subject: codexsignin.Subject.Message()})
		if err != nil || len(out.GetCleared()) != want.cleared || !strings.HasPrefix(out.GetSaid(), want.said) {
			t.Errorf("SignOut = %v, %v, want %d cleared and %q", out, err, want.cleared, want.said)
		}
	}

	stranger := &signinv1.Subject{Kind: signin.Program, Name: "another-program"}
	if _, err := client.List(t.Context(), &signinv1.ListRequest{Subject: stranger}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("List of another program = %v, want NotFound", err)
	}
	if _, err := client.SignOut(t.Context(), &signinv1.SignOutRequest{Subject: stranger}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("SignOut of another program = %v, want NotFound", err)
	}
	if _, err := client.Renew(t.Context(), &signinv1.RenewRequest{Subject: codexsignin.Subject.Message()}); connect.CodeOf(err) !=
		connect.CodeUnimplemented {
		t.Errorf("Renew of Codex's own sign-in = %v, want Unimplemented", err)
	}
	if err := cfg.Set(codexappconfig.Program, filepath.Join(home, "no-codex-here")); err != nil {
		t.Fatal(err)
	}
	every, err := client.List(t.Context(), &signinv1.ListRequest{Look: true})
	if err != nil || len(every.GetSignIns()) != 1 || every.GetSignIns()[0].GetDetail() == "" {
		t.Errorf("List of every sign-in without Codex = %v, %v, want the sign-in with why it cannot be read", every, err)
	}
	if _, err := client.List(t.Context(), &signinv1.ListRequest{Subject: codexsignin.Subject.Message(), Look: true}); err == nil {
		t.Error("List for only Codex succeeded without Codex, want the reason it cannot be read")
	}
}
