package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/browser"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	meetconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/googlemeet/meet"
	meetsignin "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/googlemeet/signin"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinserver "github.com/lotekrelay/icebath-server/v2/internal/signin/server"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	googlemeetv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/googlemeet/v1"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

// launcher is a Chromium launcher that launches nothing, so the meeting bot counts as able to join here without a browser.
type launcher struct{}

func (launcher) Providers() []browser.Provider { return nil }

func (launcher) Pages() []browser.Page { return nil }

func (launcher) Launch(context.Context, *config.Config, browser.Launch) (*browser.Launched, error) {
	return nil, errors.New("No browser is launched in a test.")
}

func (launcher) Halt(*config.Config, string) {}

// windowed is a Chromium launcher whose browser is a DevTools server of the test. Every connection to it sees the cookies set last, and it
// records the addresses opened in it and the launches and halts.
type windowed struct {
	launcher
	endpoint string

	mu               sync.Mutex
	cookies          []map[string]string
	opened           []string
	launched, halted int
}

// newWindowed starts the DevTools server of a windowed launcher.
func newWindowed(t *testing.T) *windowed {
	t.Helper()
	w := &windowed{}
	devtools := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(rw, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var command struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
				Params struct {
					URL string `json:"url"`
				} `json:"params"`
			}
			if conn.ReadJSON(&command) != nil {
				return
			}
			result := map[string]any{}
			w.mu.Lock()
			switch command.Method {
			case "Target.createTarget":
				w.opened = append(w.opened, command.Params.URL)
				result["targetId"] = "target-a"
			case "Storage.getCookies":
				result["cookies"] = slices.Clone(w.cookies)
			}
			w.mu.Unlock()
			if conn.WriteJSON(map[string]any{"id": command.ID, "result": result}) != nil {
				return
			}
		}
	}))
	t.Cleanup(devtools.Close)
	w.endpoint = "ws" + strings.TrimPrefix(devtools.URL, "http") + "/devtools/browser/a"
	return w
}

func (w *windowed) Launch(_ context.Context, _ *config.Config, asked browser.Launch) (*browser.Launched, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.launched++
	return &browser.Launched{Endpoint: w.endpoint}, os.MkdirAll(asked.Folder, 0o700)
}

func (w *windowed) Halt(*config.Config, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.halted++
}

// holds gives the browser Google's sign-in cookie when signed is true, and clears its cookies otherwise.
func (w *windowed) holds(signed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cookies = nil
	if signed {
		w.cookies = []map[string]string{{"name": "SID", "domain": ".google.com"}}
	}
}

// seen returns the addresses opened so far and how often the browser was launched and halted.
func (w *windowed) seen() (opened []string, launched, halted int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.opened), w.launched, w.halted
}

// met returns a Google Meet service over a settings folder of its own whose meeting bot can join here and has no peers. Its browser is the
// one of with, or launches nothing.
func met(t *testing.T, with ...browser.Registrant) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, nil, nil, nil)
	meetconfig.Register(cfg)
	web := browser.New(cfg, nil)
	for _, each := range append(with, launcher{}) {
		web.Register(each)
	}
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
	return &service{config: cfg, calls: meet.New(cfg, web, nil, nil, nil, meet.Helpers{})}, cfg
}

// signInClient returns a client of the SignInService that signs in the bot of svc.
func signInClient(t *testing.T, svc *service, cfg *config.Config) signinv1connect.SignInServiceClient {
	t.Helper()
	signIns := signin.New(cfg)
	t.Cleanup(func() { signIns.Close() })
	meetsignin.Register(&signIns.Registry, svc.calls)
	registry := &server.Registry{}
	signinserver.Register(registry, cfg, signIns)
	services := connect.NewServer()
	registry.Mount(services)
	return signinv1connect.NewSignInServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// queued returns how many texts wait to be spoken in call id of cfg's profile.
func queued(t *testing.T, cfg *config.Config, id string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(meet.TranscriptPath(cfg, id)), "say.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(data, []byte("\n"))
}

// TestJoinWithARequestIDJoinsOnce verifies that Join sent again with the same request ID answers the call the first one asked for without
// asking for another, and that another request ID or none asks for a call again.
func TestJoinWithARequestIDJoinsOnce(t *testing.T) {
	svc, _ := met(t)
	join := func(id string) *googlemeetv1.CallResponse {
		t.Helper()
		joined, err := svc.Join(t.Context(), &googlemeetv1.JoinRequest{Url: "https://meet.google.com/abc-defg-hij", Mode: meetconfig.Transcribe,
			RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return joined
	}
	first := join("join-a")
	if again := join("join-a"); !proto.Equal(again, first) {
		t.Errorf("Join sent again with its request ID = %v, want the first answer %v", again, first)
	}
	for _, id := range []string{"join-b", ""} {
		if other := join(id); proto.Equal(other.GetCall().GetAsked(), first.GetCall().GetAsked()) {
			t.Errorf("Join with request ID %q answered the call asked for at %v, want a call asked for again", id, first.GetCall().GetAsked())
		}
	}
}

// TestSayWithARequestIDQueuesOnce verifies that Say sent again with the same request ID answers as the first one did and queues the text
// once, and that another request ID or none queues it again.
func TestSayWithARequestIDQueuesOnce(t *testing.T) {
	for _, c := range []struct {
		what string
		say  func(svc *service, id string) (string, error)
	}{
		{"Say", func(svc *service, id string) (string, error) {
			said, err := svc.Say(t.Context(), &googlemeetv1.SayRequest{Text: "Hello there.", RequestId: id})
			return said.GetSaid(), err
		}},
	} {
		svc, cfg := met(t)
		call, _, err := svc.calls.Join(cfg, meet.Invite{URL: "https://meet.google.com/abc-defg-hij", Mode: meetconfig.Speak})
		if err != nil {
			t.Fatal(err)
		}
		first, err := c.say(svc, c.what+"-a")
		if err != nil || queued(t, cfg, call.ID) != 1 {
			t.Fatalf("%s = %q, %v with %d texts queued, want one", c.what, first, err, queued(t, cfg, call.ID))
		}
		if again, err := c.say(svc, c.what+"-a"); err != nil || again != first || queued(t, cfg, call.ID) != 1 {
			t.Errorf("%s sent again with its request ID = %q, %v with %d texts queued, want the first answer %q with one", c.what, again, err,
				queued(t, cfg, call.ID), first)
		}
		for want, id := range []string{c.what + "-b", ""} {
			if _, err := c.say(svc, id); err != nil || queued(t, cfg, call.ID) != want+2 {
				t.Errorf("%s with request ID %q = %v with %d texts queued, want %d", c.what, id, err, queued(t, cfg, call.ID), want+2)
			}
		}
	}
}

// TestSignOutWithARequestIDClearsOnce verifies that a repeated SignInService.SignOut for the bot's Google account with the same request ID
// returns the first answer without clearing the bot's browser profile again, and that another request ID or none clears it again.
func TestSignOutWithARequestIDClearsOnce(t *testing.T) {
	svc, cfg := met(t)
	browsed := func() {
		t.Helper()
		if err := os.MkdirAll(meet.BrowserFolder(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	client := signInClient(t, svc, cfg)
	signOut := func(id string) *signinv1.SignOutResponse {
		t.Helper()
		out, err := client.SignOut(t.Context(), &signinv1.SignOutRequest{Subject: meetsignin.Subject.Message(), RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	browsed()
	first := signOut("signout-a")
	if fsx.IsDir(meet.BrowserFolder(cfg)) {
		t.Fatal("SignOut left the bot's browser profile in place")
	}
	browsed()
	if again := signOut("signout-a"); !proto.Equal(again, first) || !fsx.IsDir(meet.BrowserFolder(cfg)) {
		t.Errorf("SignOut sent again with its request ID = %v, want the first answer %v without clearing the browser profile again", again,
			first)
	}
	for _, id := range []string{"signout-b", ""} {
		browsed()
		signOut(id)
		if fsx.IsDir(meet.BrowserFolder(cfg)) {
			t.Errorf("SignOut with request ID %q left the browser profile in place, want it cleared again", id)
		}
	}
}

// TestLeaveWithARequestIDLeavesOnce verifies that Leave sent again with the same request ID answers the call the first one left, where
// leaving again would find no call, and that another request ID or none leaves again and is refused.
func TestLeaveWithARequestIDLeavesOnce(t *testing.T) {
	svc, _ := met(t)
	if _, err := svc.Join(t.Context(), &googlemeetv1.JoinRequest{Url: "https://meet.google.com/abc-defg-hij",
		Mode: meetconfig.Transcribe}); err != nil {
		t.Fatal(err)
	}
	leave := func(id string) (*googlemeetv1.CallResponse, error) {
		return svc.Leave(t.Context(), &googlemeetv1.LeaveRequest{RequestId: id})
	}
	left, err := leave("leave-a")
	if err != nil {
		t.Fatalf("leaving the call: %v", err)
	}
	if again, err := leave("leave-a"); err != nil || !proto.Equal(again, left) {
		t.Errorf("Leave sent again with its request ID = %v, %v, want the first answer %v", again, err, left)
	}
	for _, id := range []string{"leave-b", ""} {
		if _, err := leave(id); err == nil {
			t.Errorf("Leave with request ID %q after the call was left succeeded, want it done again and refused", id)
		}
	}
}

// TestTheBotSignsInInAWindow verifies that signing the bot in opens Google's page in a window, waits until the user says they are done, and
// counts only once the browser holds Google's sign-in. A cancelled sign-in closes its window and keeps the earlier sign-in. Renew checks
// the browser again. SignOut clears the sign-in and returns the account only when there was one.
func TestTheBotSignsInInAWindow(t *testing.T) {
	window := newWindowed(t)
	svc, cfg := met(t, window)
	client, ctx := signInClient(t, svc, cfg), t.Context()
	list := func() *signinv1.SignIn {
		t.Helper()
		listed, err := client.List(ctx, &signinv1.ListRequest{Subject: meetsignin.Subject.Message()})
		if err != nil || len(listed.GetSignIns()) != 1 {
			t.Fatalf("List = %v, %v, want the sign-in of the bot", listed, err)
		}
		return listed.GetSignIns()[0]
	}
	if guest := list(); guest.GetState() != signinv1.State_STATE_SIGNED_OUT || guest.GetSignsOut() || !guest.GetRenews() ||
		len(guest.GetMethods()) != 1 || !guest.GetMethods()[0].GetAttended() || !guest.GetMethods()[0].GetReadsComputer() {
		t.Errorf("the sign-in of a new bot = %v, want it signed out with a window the user attends", guest)
	}
	renew := func() (string, error) {
		renewed, err := client.Renew(ctx, &signinv1.RenewRequest{Subject: meetsignin.Subject.Message()})
		return renewed.GetSaid(), err
	}
	if said, err := renew(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "/meet signin") {
		t.Errorf("Renew before a sign-in = %q, %v, want it told to sign in first", said, err)
	}

	// signs starts a sign-in, answers its question with answer once the window is open, and returns its last step.
	signs := func(answer func(step *signinv1.Step) error) *signinv1.Step {
		t.Helper()
		stream, err := client.Start(ctx, &signinv1.StartRequest{Subject: meetsignin.Subject.Message()})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for {
			step, err := stream.Receive()
			if err != nil {
				t.Fatalf("the sign-in ended without its last step: %v", err)
			}
			if step.GetDone() {
				return step
			}
			if step.GetAsk() == "" {
				continue
			}
			if opened, launched, halted := window.seen(); !step.GetConfirm() || launched != halted+1 || len(opened) == 0 ||
				opened[len(opened)-1] != "https://accounts.google.com/" {
				t.Errorf("the question %v came with %v opened after %d launches and %d halts, want one open window at Google's page", step, opened,
					launched, halted)
			}
			if err := answer(step); err != nil {
				t.Fatal(err)
			}
		}
	}
	done := func(step *signinv1.Step) error {
		_, err := client.Answer(ctx, &signinv1.AnswerRequest{Id: step.GetId(), Question: step.GetQuestion()})
		return err
	}
	if step := signs(done); step.GetFailure() != signinv1.Failure_FAILURE_EMPTY || step.GetSignIn() != nil {
		t.Errorf("a sign-in without Google's cookies ended with %v, want it empty", step)
	}
	window.holds(true)
	first := signs(done)
	if first.GetFailure() != signinv1.Failure_FAILURE_UNSPECIFIED || first.GetSignIn().GetState() != signinv1.State_STATE_SIGNED_IN ||
		first.GetAgain() || !strings.HasPrefix(first.GetSignIn().GetDetail(), "Checked ") {
		t.Errorf("the first sign-in ended with %v, want the bot signed in", first)
	}
	if got := cfg.GetString(meetconfig.Identity); got != meetconfig.SignedIn {
		t.Errorf("the bot joins calls as %q, want with its account", got)
	}
	cancelled := signs(func(step *signinv1.Step) error {
		_, err := client.Cancel(ctx, &signinv1.CancelRequest{Id: step.GetId()})
		return err
	})
	if cancelled.GetFailure() != signinv1.Failure_FAILURE_CANCELLED {
		t.Errorf("a cancelled sign-in ended with %v, want it cancelled", cancelled)
	}
	if _, launched, halted := window.seen(); launched != 3 || halted != 3 {
		t.Errorf("after three sign-ins the browser was launched %d times and halted %d times, want no window left open", launched, halted)
	}
	if kept := list(); kept.GetState() != signinv1.State_STATE_SIGNED_IN || !kept.GetSignsOut() {
		t.Errorf("after a cancelled sign-in the bot = %v, want it signed in as before", kept)
	}

	window.holds(false)
	if said, err := renew(); err != nil || said != meet.SignedSaid(false) {
		t.Errorf("Renew after Google ended the sign-in = %q, %v, want it said", said, err)
	}
	if over := list(); over.GetState() != signinv1.State_STATE_SIGNED_OUT || cfg.GetString(meetconfig.Identity) != meetconfig.Guest {
		t.Errorf("after it the bot = %v and joins as %q, want a guest", over, cfg.GetString(meetconfig.Identity))
	}
	window.holds(true)
	if said, err := renew(); err != nil || said != meet.SignedSaid(true) {
		t.Errorf("Renew of a sign-in that works = %q, %v, want it said", said, err)
	}
	for _, cleared := range []int{1, 0} {
		out, err := client.SignOut(ctx, &signinv1.SignOutRequest{Subject: meetsignin.Subject.Message()})
		if err != nil || len(out.GetCleared()) != cleared || out.GetSaid() != meet.SignedOutSaid || fsx.IsDir(meet.BrowserFolder(cfg)) {
			t.Errorf("SignOut = %v, %v, want %d cleared and no browser profile", out, err, cleared)
		}
	}

	stranger := &signinv1.Subject{Kind: signin.Tool, Name: "another-tool"}
	if _, err := client.List(ctx, &signinv1.ListRequest{Subject: stranger}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("List of another tool = %v, want NotFound", err)
	}
	stream, err := client.Start(ctx, &signinv1.StartRequest{Subject: meetsignin.Subject.Message(), Method: "code"})
	if err == nil {
		_, err = stream.Receive()
		stream.Close()
	}
	if connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "Sign in with window") {
		t.Errorf("Start with a method the bot does not have = %v, want NotFound naming the one it has", err)
	}
}
