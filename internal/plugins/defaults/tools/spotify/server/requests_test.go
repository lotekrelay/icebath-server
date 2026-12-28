package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/config"
	spotifysignin "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/signin"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinserver "github.com/lotekrelay/icebath-server/v2/internal/signin/server"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
	spotifyv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/spotify/v1"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

// spotified returns a Spotify service over a settings folder of its own whose Web API and accounts service are api, signed in with an
// access token that lasts past the test.
func spotified(t *testing.T, api *httptest.Server) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(spotifyconfig.APIBaseEnv, api.URL)
	t.Setenv(spotifyconfig.AccountsBaseEnv, api.URL)
	t.Setenv(spotifyconfig.ClientIDEnv, "client-a")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	spotifyconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	saved, err := json.Marshal(account.Signin{Type: "Bearer", Access: "token-a", Refresh: "refresh-a", Expires: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(account.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(account.Path(cfg), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	accounts := account.New(cfg)
	signIns := signin.New(cfg)
	spotifysignin.Register(&signIns.Registry, accounts)
	t.Cleanup(func() {
		signIns.Stop(cfg.Profile())
		signIns.Close()
		cfg.Close()
	})
	return &service{config: cfg, accounts: accounts, verbs: &Verbs{config: cfg, accounts: accounts, signIns: signIns}}, cfg
}

// signInClient returns a client of the SignInService that signs in to Spotify through srv.
func signInClient(srv *service, cfg *config.Config) signinv1connect.SignInServiceClient {
	registry := &server.Registry{}
	signinserver.Register(registry, cfg, srv.verbs.signIns)
	services := connect.NewServer()
	registry.Mount(services)
	return signinv1connect.NewSignInServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// kept replaces the saved Spotify sign-in of cfg's profile with saved.
func kept(t *testing.T, cfg *config.Config, saved account.Signin) {
	t.Helper()
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(account.Path(cfg), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestControlWithARequestIDActsOnce verifies that Control sent again with the same request ID answers as the first one did without asking
// Spotify again, and that another request ID or none asks again.
func TestControlWithARequestIDActsOnce(t *testing.T) {
	var paused atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/me/player/pause" {
			paused.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	srv, _ := spotified(t, api)
	control := func(id string) *spotifyv1.ControlResponse {
		t.Helper()
		said, err := srv.Control(t.Context(), &spotifyv1.ControlRequest{Verb: "pause", RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return said
	}
	first := control("control-a")
	if again := control("control-a"); !proto.Equal(again, first) || paused.Load() != 1 {
		t.Fatalf("Control sent again with its request ID = %v after %d pauses, want the first answer %v after one", again, paused.Load(),
			first)
	}
	for want, id := range []string{"control-b", ""} {
		control(id)
		if paused.Load() != int32(want+2) {
			t.Errorf("Control with request ID %q left %d pauses, want %d", id, paused.Load(), want+2)
		}
	}
}

// TestPasteWithARequestIDDeliversOnce verifies that an address pasted into a Spotify sign-in through SignInService.Answer sent again with the same request ID answers as the first one did without
// handing the address to the sign-in again, and that another request ID or none hands it again and is refused, the sign-in being
// answered or over.
func TestPasteWithARequestIDDeliversOnce(t *testing.T) {
	// The accounts service refuses every code, so the sign-in ends once the pasted address is handed over.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer api.Close()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	redirect := "http://127.0.0.1:" + strconv.Itoa(free.Addr().(*net.TCPAddr).Port) + "/callback"
	free.Close()
	t.Setenv(spotifyconfig.RedirectEnv, redirect)
	srv, cfg := spotified(t, api)
	begun, err := srv.verbs.signIns.Begin(t.Context(), cfg, signin.Request{Subject: spotifysignin.Subject}, nil)
	if err != nil {
		t.Fatal(err)
	}
	address, _ := begun.Link()
	link, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	pasted := redirect + "?code=code-a&state=" + url.QueryEscape(link.Query().Get("state"))
	flow, ok := srv.verbs.signIns.Under(cfg.Profile(), spotifysignin.Subject)
	if !ok {
		t.Fatal("the sign-in that shows its link is not running")
	}
	client := signInClient(srv, cfg)
	paste := func(id string) error {
		_, err := client.Answer(t.Context(), &signinv1.AnswerRequest{Id: flow.ID(), Pasted: pasted, RequestId: id})
		return err
	}
	for range 2 {
		if err := paste("paste-a"); err != nil {
			t.Fatalf("Paste with request ID paste-a = %v, want the first answer each time", err)
		}
	}
	for _, id := range []string{"paste-b", ""} {
		if err := paste(id); err == nil {
			t.Errorf("Paste with request ID %q was taken again, want it handed over again and refused", id)
		}
	}
}

// TestSigningOutTwiceSaysItWasDone verifies that /spotify signout removes the saved sign-in and confirms it, and that signing out again
// says the profile was not signed in.
func TestSigningOutTwiceSaysItWasDone(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	srv, cfg := spotified(t, api)
	from := From{Profile: cfg.Profile()}
	if said, err := srv.verbs.Run(t.Context(), from, "signout"); err != nil || !strings.HasPrefix(said, "Signed out of Spotify.") {
		t.Fatalf("/spotify signout = %q, %v, want it signed out", said, err)
	}
	if said, err := srv.verbs.Run(t.Context(), from, "signout"); err != nil || !strings.Contains(said, "was not signed in") {
		t.Errorf("/spotify signout again = %q, %v, want it to say the profile was not signed in", said, err)
	}
}

// TestSpotifySaysHowItsSignInStands verifies that the Spotify sign-in is listed with who signed in, the permissions it lacks and the app it
// goes through, that a refused one is revoked, that one which ran out and cannot renew is signed out although it can be removed, and that
// without the user's own app it says what to set up and does not start.
func TestSpotifySaysHowItsSignInStands(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	srv, cfg := spotified(t, api)
	client := signInClient(srv, cfg)
	list := func() *signinv1.SignIn {
		t.Helper()
		listed, err := client.List(t.Context(), &signinv1.ListRequest{Subject: spotifysignin.Subject.Message()})
		if err != nil || len(listed.GetSignIns()) != 1 {
			t.Fatalf("List = %v, %v, want the Spotify sign-in", listed, err)
		}
		return listed.GetSignIns()[0]
	}
	held := account.Signin{Access: "token-a", Refresh: "refresh-a", Expires: time.Now().Add(time.Hour), User: "user-a", Name: "Ada",
		Granted: spotifyconfig.DefaultScopes[0]}
	kept(t, cfg, held)
	signed := list()
	details := map[string]string{}
	for _, detail := range signed.GetDetails() {
		details[detail.GetName()] = detail.GetValue()
	}
	if signed.GetState() != signinv1.State_STATE_SIGNED_IN || signed.GetIdentity() != "Ada" || !signed.GetRenews() || !signed.GetSignsOut() ||
		signed.GetUnready() != "" || signed.GetExpires() == nil || !slices.Equal(signed.GetScopes(), spotifyconfig.DefaultScopes[:1]) ||
		!slices.Equal(signed.GetMissingScopes(), spotifyconfig.DefaultScopes[1:]) {
		t.Errorf("the sign-in = %v, want Ada signed in with one permission and without the others", signed)
	}
	if details["Client ID"] != "client-a" || details["User ID"] != "user-a" || details["Redirect address"] != spotifyconfig.DefaultRedirect {
		t.Errorf("the details = %v, want the app and the user", details)
	}
	refused := held
	refused.Refused = "Spotify ended the sign-in."
	kept(t, cfg, refused)
	if revoked := list(); revoked.GetState() != signinv1.State_STATE_REVOKED || revoked.GetDetail() != refused.Refused || revoked.GetRenews() ||
		!revoked.GetSignsOut() {
		t.Errorf("a refused sign-in = %v, want it revoked with why", revoked)
	}
	kept(t, cfg, account.Signin{Access: "token-a", Expires: time.Now().Add(-time.Hour)})
	if over := list(); over.GetState() != signinv1.State_STATE_SIGNED_OUT || over.GetRenews() || !over.GetSignsOut() {
		t.Errorf("a sign-in that ran out = %v, want it signed out and removable", over)
	}
	if err := os.Remove(account.Path(cfg)); err != nil {
		t.Fatal(err)
	}
	if none := list(); none.GetState() != signinv1.State_STATE_SIGNED_OUT || none.GetSignsOut() || none.GetIdentity() != "" {
		t.Errorf("no sign-in = %v, want it signed out with nothing to remove", none)
	}
	stranger := &signinv1.Subject{Kind: signin.Tool, Name: "another-tool"}
	if _, err := client.List(t.Context(), &signinv1.ListRequest{Subject: stranger}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("List of another tool = %v, want NotFound", err)
	}
	if _, err := client.SignOut(t.Context(), &signinv1.SignOutRequest{Subject: stranger}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("SignOut of another tool = %v, want NotFound", err)
	}
	start := func(method string) error {
		stream, err := client.Start(t.Context(), &signinv1.StartRequest{Subject: spotifysignin.Subject.Message(), Method: method})
		if err != nil {
			return err
		}
		defer stream.Close()
		_, err = stream.Receive()
		return err
	}
	if err := start("pigeon"); connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "Sign in with oauth") {
		t.Errorf("Start with a method Spotify does not have = %v, want NotFound naming the one it has", err)
	}
	t.Setenv(spotifyconfig.ClientIDEnv, "")
	if lacking := list(); !strings.Contains(lacking.GetUnready(), spotifyconfig.ClientID) {
		t.Errorf("without an app the sign-in is unready with %q, want what to set", lacking.GetUnready())
	}
	if err := start(""); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), spotifyconfig.ClientID) {
		t.Errorf("Start without an app = %v, want FailedPrecondition with what to set", err)
	}
}

// TestRenewingSpotifyAsksForANewToken verifies that Renew asks Spotify for a new access token although the saved one still lasts, keeps it,
// and says which account it renewed. When Spotify refuses, Renew returns the refusal and leaves the sign-in revoked.
func TestRenewingSpotifyAsksForANewToken(t *testing.T) {
	var ended atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/token" || r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "refresh-a" || ended.Load() {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Write([]byte(`{"access_token":"token-b","token_type":"Bearer","expires_in":3600}`))
	}))
	defer api.Close()
	srv, cfg := spotified(t, api)
	kept(t, cfg, account.Signin{Access: "token-a", Refresh: "refresh-a", Expires: time.Now().Add(time.Hour), Name: "Ada"})
	client := signInClient(srv, cfg)
	renew := func() (*signinv1.RenewResponse, error) {
		return client.Renew(t.Context(), &signinv1.RenewRequest{Subject: spotifysignin.Subject.Message()})
	}
	renewed, err := renew()
	if err != nil || renewed.GetSaid() != "Renewed the Spotify sign-in for Ada." || renewed.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_IN {
		t.Fatalf("Renew = %v, %v, want the sign-in of Ada renewed", renewed, err)
	}
	if saved, found, err := srv.accounts.Kept(cfg); err != nil || !found || saved.Access != "token-b" || saved.Refresh != "refresh-a" {
		t.Errorf("the saved sign-in = %+v, %v, %v, want the new token with the refresh token kept", saved, found, err)
	}
	ended.Store(true)
	if _, err := renew(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("Renew of a sign-in Spotify ended = %v, want its refusal", err)
	}
	listed, err := client.List(t.Context(), &signinv1.ListRequest{Subject: spotifysignin.Subject.Message()})
	if err != nil || listed.GetSignIns()[0].GetState() != signinv1.State_STATE_REVOKED {
		t.Errorf("after the refusal the sign-in = %v, %v, want it revoked", listed, err)
	}
	if _, err := client.Renew(t.Context(), &signinv1.RenewRequest{Subject: &signinv1.Subject{Kind: signin.Tool,
		Name: "another-tool"}}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Renew of another tool = %v, want NotFound", err)
	}
}

// TestDeletingAProfileEndsItsSignIns verifies that deleting a profile cancels its running sign-in and waits until the sign-in frees its
// address, and that deleting another profile leaves it alone.
func TestDeletingAProfileEndsItsSignIns(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	free.Close()
	t.Setenv(spotifyconfig.RedirectEnv, "http://"+address+"/callback")
	srv, cfg := spotified(t, api)
	signIns, last := srv.verbs.signIns, make(chan *signinv1.Step, 1)
	if _, err := signIns.Begin(t.Context(), cfg, signin.Request{Subject: spotifysignin.Subject}, func(step *signinv1.Step) { last <- step }); err != nil {
		t.Fatal(err)
	}
	if err := signIns.Delete("another-profile"); err != nil {
		t.Fatal(err)
	}
	if _, ok := signIns.Under(cfg.Profile(), spotifysignin.Subject); !ok {
		t.Fatal("deleting another profile ended the sign-in")
	}
	if err := signIns.Delete(cfg.Profile()); err != nil {
		t.Fatal(err)
	}
	if _, ok := signIns.Under(cfg.Profile(), spotifysignin.Subject); ok {
		t.Error("a deleted profile's sign-in is still running")
	}
	again, err := net.Listen("tcp", address)
	if err != nil {
		t.Errorf("the address of the ended sign-in is still taken: %v", err)
	} else {
		again.Close()
	}
	select {
	case step := <-last:
		if step.GetFailure() != signinv1.Failure_FAILURE_CANCELLED {
			t.Errorf("the sign-in of a deleted profile ended with %v, want it cancelled", step)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the sign-in of a deleted profile sent no last step")
	}
}
