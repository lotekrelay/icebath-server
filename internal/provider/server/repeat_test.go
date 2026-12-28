package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath-server/v2/internal/provider/config"
	providerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/provider/v1"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
)

// renewing is a credential source that resolves nothing, renews every account it is asked to and counts the renewals.
type renewing struct {
	renewals *atomic.Int32
}

func (renewing) Credential(credentials.Account) (credentials.Credential, bool) {
	return credentials.Credential{}, false
}

func (renewing) Due(credentials.Account) bool { return false }

func (r renewing) Renew(context.Context, credentials.Account) (bool, error) {
	r.renewals.Add(1)
	return true, nil
}

// TestProvidersAddedRemovedAndRenamedAgainWithTheirRequestIDChangeOnce verifies that Add, Remove and Rename sent again with the request
// ID of an earlier request answer as that one did and change nothing more, where Add would add a second provider and Remove and Rename
// would find the provider gone, and that another request ID, or none, acts again.
func TestProvidersAddedRemovedAndRenamedAgainWithTheirRequestIDChangeOnce(t *testing.T) {
	s, cfg, _ := serving(t)
	ctx := t.Context()
	count := func() int { return len(s.providers.Every(cfg.In("default"))) }
	add := func(id string) *providerv1.AddResponse {
		t.Helper()
		added, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", RequestId: id})
		if err != nil {
			t.Fatalf("Add with request ID %q: %v", id, err)
		}
		return added
	}
	first := add("add-a")
	if again := add("add-a"); !proto.Equal(again, first) || count() != 1 {
		t.Fatalf("Add sent again with its request ID = %v with %d providers, want the first answer and one provider", again, count())
	}
	second, third := add("add-b").GetProvider().GetName(), add("").GetProvider().GetName()
	if count() != 3 || second == first.GetProvider().GetName() || third == second {
		t.Fatalf("Add with another request ID and with none left %d providers, %s and %s, want three", count(), second, third)
	}

	remove := func(id string) (*providerv1.RemoveResponse, error) {
		return s.Remove(ctx, &providerv1.RemoveRequest{Profile: "default", Provider: third, RequestId: id})
	}
	removed, err := remove("remove-a")
	if err != nil || count() != 2 {
		t.Fatalf("Remove = %v, %v with %d providers, want one removed", removed, err, count())
	}
	if again, err := remove("remove-a"); err != nil || !proto.Equal(again, removed) {
		t.Fatalf("Remove sent again with its request ID = %v, %v, want the first answer %v", again, err, removed)
	}
	for _, id := range []string{"remove-b", ""} {
		if _, err := remove(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("Remove of the removed provider with request ID %q = %v, want NotFound", id, err)
		}
	}

	rename := func(id string) (*providerv1.RenameResponse, error) {
		return s.Rename(ctx, &providerv1.RenameRequest{Profile: "default", Provider: second, Title: "Team", RequestId: id})
	}
	renamed, err := rename("rename-a")
	if err != nil || renamed.GetProvider().GetDisplayName() != "Team" || renamed.GetProvider().GetName() == second {
		t.Fatalf("Rename = %v, %v, want the provider titled Team under a key of its own", renamed, err)
	}
	if again, err := rename("rename-a"); err != nil || !proto.Equal(again, renamed) {
		t.Fatalf("Rename sent again with its request ID = %v, %v, want the first answer %v", again, err, renamed)
	}
	for _, id := range []string{"rename-b", ""} {
		if _, err := rename(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("Rename of the renamed provider by its old name with request ID %q = %v, want NotFound", id, err)
		}
	}
}

// claiming is a provider kind that owns every loopback address, so a key from the environment is sent to a test's listing server.
type claiming struct{}

func (claiming) Specs() []provider.Spec {
	return []provider.Spec{{Name: "homed", DisplayName: "Homed", BaseURL: "https://homed.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey, Claims: func(address string) bool { return strings.Contains(address, "//127.0.0.1:") }}}
}

// TestAccountsChangedAgainWithTheirRequestIDChangeOnce verifies that Connect, SetAddress, RenameAccount, KeepKey, Renew, RemoveAccount
// and SignOut sent again with the request ID of an earlier request answer as that one did and change nothing more, where Connect and
// SetAddress would save a second account, Renew would renew again, SignOut would sign out of the next account, and the others would find
// the account gone or changed, and that another request ID, or none, acts again.
func TestAccountsChangedAgainWithTheirRequestIDChangeOnce(t *testing.T) {
	s, cfg, _ := serving(t)
	var renewals atomic.Int32
	s.credentials.Register(renewing{renewals: &renewals})
	t.Setenv("ICEBATH_TEST_ACME_KEY", "sk-from-variable")
	ctx := t.Context()
	address := listing(t)
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", BaseUrl: address}); err != nil {
		t.Fatal(err)
	}
	accounts := func() []string {
		instance, _ := s.providers.Instance(cfg.In("default"), "acme")
		return instance.Accounts
	}

	connectKey := func(id string) *providerv1.ConnectResponse {
		t.Helper()
		connected, err := s.Connect(ctx, &providerv1.ConnectRequest{Profile: "default", Provider: "acme",
			Fields: map[string]string{providerconfig.APIKeyField: "sk-typed"}, RequestId: id})
		if err != nil {
			t.Fatalf("Connect with request ID %q: %v", id, err)
		}
		return connected
	}
	connected := connectKey("connect-a")
	if again := connectKey("connect-a"); !proto.Equal(again, connected) || len(accounts()) != 1 {
		t.Fatalf("Connect sent again with its request ID = %v with accounts %v, want the first answer and one account", again, accounts())
	}
	connectKey("connect-b")
	connectKey("")
	if len(accounts()) != 3 {
		t.Fatalf("Connect with another request ID and with none left accounts %v, want three", accounts())
	}

	if _, err := s.UseAccount(ctx, &providerv1.UseAccountRequest{Profile: "default", Provider: "acme"}); err != nil {
		t.Fatal(err)
	}
	readdress := func(id string) *providerv1.SetAddressResponse {
		t.Helper()
		key := "sk-moved"
		set, err := s.SetAddress(ctx, &providerv1.SetAddressRequest{Profile: "default", Provider: "acme", Address: address, Key: &key,
			RequestId: id})
		if err != nil {
			t.Fatalf("SetAddress with request ID %q: %v", id, err)
		}
		return set
	}
	set := readdress("address-a")
	// SetAddress saves the key to the account in use, so sending it twice leaves the same accounts. A key connected between the requests
	// shows in the provider every later answer carries, which tells an answer kept from the first request from one made again.
	connectKey("")
	if again := readdress("address-a"); !proto.Equal(again, set) {
		t.Fatalf("SetAddress sent again with its request ID = %v, want the first answer %v", again, set)
	}
	for _, id := range []string{"address-b", ""} {
		if other := readdress(id); proto.Equal(other, set) {
			t.Fatalf("SetAddress with request ID %q answered as the first request did, want it run again and list the account connected since",
				id)
		}
	}

	named := connected.GetAccount().GetName()
	retitle := func(id string) (*providerv1.RenameAccountResponse, error) {
		return s.RenameAccount(ctx, &providerv1.RenameAccountRequest{Profile: "default", Provider: "acme", Account: named, Name: "Office",
			RequestId: id})
	}
	retitled, err := retitle("retitle-a")
	if err != nil || retitled.GetAccount().GetTitle() != "Office" || retitled.GetAccount().GetName() == named {
		t.Fatalf("RenameAccount = %v, %v, want the account titled Office under a key of its own", retitled, err)
	}
	office := retitled.GetAccount().GetName()
	if again, err := retitle("retitle-a"); err != nil || !proto.Equal(again, retitled) {
		t.Fatalf("RenameAccount sent again with its request ID = %v, %v, want the first answer %v", again, err, retitled)
	}
	for _, id := range []string{"retitle-b", ""} {
		if _, err := retitle(id); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("RenameAccount of the renamed account by its old name with request ID %q = %v, want InvalidArgument", id, err)
		}
	}

	// A key from a variable is sent only to an address its provider owns, so the account that keeps one belongs to a provider that
	// claims the listing server's address.
	s.providers.Register(claiming{})
	s.credentials.Register(credentials.Keyed{Provider: "homed", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "homed", BaseUrl: address}); err != nil {
		t.Fatal(err)
	}
	variable, err := s.Connect(ctx, &providerv1.ConnectRequest{Profile: "default", Provider: "homed",
		Fields: map[string]string{providerconfig.KeyEnv: "ICEBATH_TEST_ACME_KEY"}})
	if err != nil {
		t.Fatal(err)
	}
	keep := func(id string) (*providerv1.KeepKeyResponse, error) {
		return s.KeepKey(ctx, &providerv1.KeepKeyRequest{Profile: "default", Provider: "homed", Account: variable.GetAccount().GetName(),
			RequestId: id})
	}
	kept, err := keep("keep-a")
	if err != nil {
		t.Fatalf("KeepKey: %v", err)
	}
	if again, err := keep("keep-a"); err != nil || !proto.Equal(again, kept) {
		t.Fatalf("KeepKey sent again with its request ID = %v, %v, want the first answer %v", again, err, kept)
	}
	for _, id := range []string{"keep-b", ""} {
		if _, err := keep(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("KeepKey of a key already kept with request ID %q = %v, want FailedPrecondition", id, err)
		}
	}

	renew := func(id string) *providerv1.RenewResponse {
		t.Helper()
		renewed, err := s.Renew(ctx, &providerv1.RenewRequest{Profile: "default", Provider: "acme", Account: office, RequestId: id})
		if err != nil {
			t.Fatalf("Renew with request ID %q: %v", id, err)
		}
		return renewed
	}
	renewed := renew("renew-a")
	if again := renew("renew-a"); !proto.Equal(again, renewed) || renewals.Load() != 1 {
		t.Fatalf("Renew sent again with its request ID = %v after %d renewals, want the first answer after one", again, renewals.Load())
	}
	renew("renew-b")
	renew("")
	if renewals.Load() != 3 {
		t.Fatalf("Renew with another request ID and with none renewed %d times in all, want three", renewals.Load())
	}

	unaccount := func(id string) (*providerv1.RemoveAccountResponse, error) {
		return s.RemoveAccount(ctx, &providerv1.RemoveAccountRequest{Profile: "default", Provider: "acme", Account: office, RequestId: id})
	}
	unaccounted, err := unaccount("unaccount-a")
	if err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}
	if again, err := unaccount("unaccount-a"); err != nil || !proto.Equal(again, unaccounted) {
		t.Fatalf("RemoveAccount sent again with its request ID = %v, %v, want the first answer %v", again, err, unaccounted)
	}
	for _, id := range []string{"unaccount-b", ""} {
		if _, err := unaccount(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("RemoveAccount of the removed account with request ID %q = %v, want NotFound", id, err)
		}
	}

	left := accounts()
	if _, err := s.UseAccount(ctx, &providerv1.UseAccountRequest{Profile: "default", Provider: "acme", Account: left[0]}); err != nil {
		t.Fatal(err)
	}
	signOut := func(id string) *providerv1.SignOutResponse {
		t.Helper()
		out, err := s.SignOut(ctx, &providerv1.SignOutRequest{Profile: "default", Provider: "acme", RequestId: id})
		if err != nil {
			t.Fatalf("SignOut with request ID %q: %v", id, err)
		}
		return out
	}
	out := signOut("out-a")
	if again := signOut("out-a"); !proto.Equal(again, out) || len(accounts()) != len(left)-1 {
		t.Fatalf("SignOut sent again with its request ID = %v with accounts %v, want the first answer and one account signed out of", again,
			accounts())
	}
	// A sign-out leaves the provider on its next account, so one that runs again signs out of that one.
	for n, id := range []string{"out-b", ""} {
		if other := signOut(id); other.GetSaid() == out.GetSaid() || len(accounts()) != len(left)-2-n {
			t.Fatalf("SignOut with request ID %q = %v with accounts %v, want it to sign out of the account the provider used next", id,
				other, accounts())
		}
	}
}

// TestAMoveOfARetiredModelSentAgainWithItsRequestIDAnswersAsTheFirst verifies that MoveRetired sent again with the request ID of the
// request that moved a setting to another model answers as that one did instead of finding the setting no longer holds the model, and
// that another request ID, or none, finds it moved.
func TestAMoveOfARetiredModelSentAgainWithItsRequestIDAnswersAsTheFirst(t *testing.T) {
	both := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"a1","object":"model"},{"id":"a2","object":"model"}]}`)
	}))
	t.Cleanup(both.Close)
	s, cfg, _ := serving(t)
	ctx := t.Context()
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", BaseUrl: both.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetDefaultModel(ctx, &providerv1.SetDefaultModelRequest{Profile: "default", Provider: "acme", Model: "a1"}); err != nil {
		t.Fatal(err)
	}
	key := "providers.acme." + providerconfig.DefaultModel
	move := func(id string) (*providerv1.MoveRetiredResponse, error) {
		return s.MoveRetired(ctx, &providerv1.MoveRetiredRequest{Profile: "default", Key: key, Model: "a1", To: "a2", RequestId: id})
	}
	moved, err := move("move-a")
	if err != nil || cfg.In("default").GetString(key) != "a2" {
		t.Fatalf("MoveRetired = %v, %v with %s = %q, want a2", moved, err, key, cfg.In("default").GetString(key))
	}
	if again, err := move("move-a"); err != nil || !proto.Equal(again, moved) {
		t.Fatalf("MoveRetired sent again with its request ID = %v, %v, want the first answer %v", again, err, moved)
	}
	for _, id := range []string{"move-b", ""} {
		if _, err := move(id); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("MoveRetired of a model the setting no longer holds with request ID %q = %v, want InvalidArgument", id, err)
		}
	}
}

// TestASignInSentAgainWithItsRequestIDGetsTheFirstFlowsLastStep verifies that Start sent again with an ended sign-in's request
// ID streams that sign-in's flow ID and then its last step, and does not save a second account. Start with another request ID, or without
// an ID, runs a new sign-in, which saves its account in the profile's existing provider for that server.
func TestASignInSentAgainWithItsRequestIDGetsTheFirstFlowsLastStep(t *testing.T) {
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Account", Type: credentials.OAuth,
			Run: func(*credentials.Prompter) (credentials.Signed, error) {
				return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: "sk-signed"}}, nil
			}}}
	}
	client, s, cfg := signInClient(t, ways)
	ctx := t.Context()
	address := listing(t)
	// count returns how many providers the profile has, and how many accounts they hold together.
	count := func() (providers, accounts int) {
		every := s.providers.Every(cfg.In("default"))
		for _, instance := range every {
			accounts += len(instance.Accounts)
		}
		return len(every), accounts
	}
	kept := func(accounts int) bool {
		providers, saved := count()
		return providers == 1 && saved == accounts
	}
	said := func() string {
		providers, accounts := count()
		return fmt.Sprintf("%d providers holding %d accounts", providers, accounts)
	}
	signIn := func(id string) []*signinv1.Step {
		t.Helper()
		stream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: kindOf("acme"), Method: credentials.OAuth,
			Settings: map[string]string{providerconfig.BaseURL: address}, RequestId: id})
		if err != nil {
			t.Fatalf("Start with request ID %q: %v", id, err)
		}
		defer stream.Close()
		var steps []*signinv1.Step
		for {
			step, err := stream.Receive()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Start with request ID %q ended with %v after %v", id, err, steps)
			}
			steps = append(steps, step)
		}
		if len(steps) < 2 || steps[0].GetId() == "" || !steps[len(steps)-1].GetDone() || steps[len(steps)-1].GetSignIn().GetSubject().GetAccount() == "" {
			t.Fatalf("Start with request ID %q streamed %v, want the flow ID first and a saved account last", id, steps)
		}
		return steps
	}
	first := signIn("sign-a")
	if !kept(1) {
		t.Fatalf("the first sign-in left %s, want one provider with one account", said())
	}
	again := signIn("sign-a")
	if len(again) != 2 || !proto.Equal(again[0], first[0]) || !proto.Equal(again[1], first[len(first)-1]) || !kept(1) {
		t.Fatalf("Start sent again with its request ID streamed %v with %s, want the first flow ID and last step and one account", again,
			said())
	}
	// The profile already has a provider for this server, so each further sign-in adds an account to that provider.
	other := signIn("sign-b")
	if other[0].GetId() == first[0].GetId() || !kept(2) ||
		other[len(other)-1].GetSignIn().GetSubject().GetAccount() == first[len(first)-1].GetSignIn().GetSubject().GetAccount() {
		t.Fatalf("Start with another request ID streamed %v with %s, want a new sign-in that saved a second account", other, said())
	}
	if bare := signIn(""); bare[0].GetId() == first[0].GetId() || bare[0].GetId() == other[0].GetId() || !kept(3) {
		t.Fatalf("Start with no request ID streamed %v with %s, want a new sign-in that saved a third account", bare, said())
	}
}

// TestAnAnswerSentAgainWithItsRequestIDAnswersOneQuestion verifies that Answer sent again with a taken answer's request ID
// gives the first answer again and does not answer the question that the flow asks next. A request with another ID answers that question.
// After the flow ended, the first request ID still gets its answer, while another ID finds the flow gone.
func TestAnAnswerSentAgainWithItsRequestIDAnswersOneQuestion(t *testing.T) {
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Account", Type: credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				one, ok := p.Ask("First", false)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				two, ok := p.Ask("Second", false)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: "sk-" + one + "-" + two}}, nil
			}}}
	}
	client, s, cfg := signInClient(t, ways)
	ctx := t.Context()
	stream, err := client.Start(ctx, &signinv1.StartRequest{Profile: "default", Subject: kindOf("acme"), Method: credentials.OAuth,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var flow string
	var first *signinv1.AnswerResponse
	answer := func(id, text string) (*signinv1.AnswerResponse, error) {
		return client.Answer(ctx, &signinv1.AnswerRequest{Profile: "default", Id: flow, Text: text, RequestId: id})
	}
	var last *signinv1.Step
	for {
		step, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Start ended with %v", err)
		}
		if step.GetId() != "" {
			flow = step.GetId()
		}
		switch step.GetQuestion() {
		case 1:
			if first, err = answer("answer-a", "one"); err != nil {
				t.Fatalf("Answer to the first question: %v", err)
			}
		case 2:
			if again, err := answer("answer-a", "one"); err != nil || !proto.Equal(again, first) {
				t.Fatalf("Answer sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
			}
			if _, err := answer("answer-b", "two"); err != nil {
				t.Fatalf("Answer to the second question: %v", err)
			}
		}
		if step.GetDone() {
			last = step
		}
	}
	if last == nil || last.GetError() != "" {
		t.Fatalf("last step = %v, want the account saved", last)
	}
	if got := savedKey(t, s, cfg, last); got != "sk-one-two" {
		t.Fatalf("saved key = %q, want the first answer to the first question alone and the second answer to the second", got)
	}
	if again, err := answer("answer-a", "one"); err != nil || !proto.Equal(again, first) {
		t.Fatalf("Answer sent again with its request ID after the flow ended = %v, %v, want the first answer", again, err)
	}
	if _, err := answer("answer-c", "three"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Answer with another request ID after the flow ended = %v, want NotFound", err)
	}
}

// shelving is a provider kind with a server that keeps models in memory. It counts the requests to load and to unload.
type shelving struct {
	loads, unloads atomic.Int32
}

func (*shelving) Specs() []provider.Spec {
	return []provider.Spec{{Name: "shelf", DisplayName: "Shelf", BaseURL: "http://127.0.0.1:9/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey, Local: true}}
}

func (*shelving) Loads(instance provider.Instance) bool { return instance.Spec.Name == "shelf" }

func (s *shelving) Load(_ context.Context, _ *config.Config, _ provider.Route, model string) (*runnerv1.Job, error) {
	return &runnerv1.Job{Id: fmt.Sprintf("job-%d", s.loads.Add(1)), Owner: "shelves", Kind: "load", Title: model}, nil
}

func (s *shelving) Unload(_ context.Context, _ *config.Config, _ provider.Route, model string) (string, error) {
	s.unloads.Add(1)
	return "Unloaded " + model + ".", nil
}

// TestLoadsAndUnloadsSentAgainWithTheirRequestIDActOnce verifies that List says which providers load models when asked, that Load sent
// again with an earlier request ID answers with the first job and does not start a second job, that Unload sent again does not unload
// again, that a request with another ID or without an ID acts again, and that a provider that does not load models, and a request without a
// model, are refused.
func TestLoadsAndUnloadsSentAgainWithTheirRequestIDActOnce(t *testing.T) {
	s, cfg, _ := serving(t)
	shelf := &shelving{}
	s.providers.Register(shelf)
	s.credentials.Register(credentials.Keyed{Provider: "shelf", Variables: []string{"ICEBATH_TEST_SHELF_KEY"}})
	t.Setenv("ICEBATH_TEST_SHELF_KEY", "key-a")
	ctx := t.Context()
	for _, kind := range []string{"shelf", "acme"} {
		if _, err := s.providers.Add(cfg.In("default"), kind, kind, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range listed.GetProviders() {
		if each.GetLoads() != (each.GetName() == "shelf") {
			t.Errorf("%s loads = %v, want only the shelf to load models", each.GetName(), each.GetLoads())
		}
	}
	load := func(id string) *providerv1.LoadResponse {
		t.Helper()
		loaded, err := s.Load(ctx, &providerv1.LoadRequest{Profile: "default", Provider: "shelf", Model: "model-a", RequestId: id})
		if err != nil || loaded.GetJob().GetId() == "" {
			t.Fatalf("Load with request ID %q = %v, %v, want a job", id, loaded, err)
		}
		return loaded
	}
	first := load("load-a")
	if again := load("load-a"); !proto.Equal(again, first) || shelf.loads.Load() != 1 {
		t.Fatalf("Load sent again with its request ID = %v after %d loads, want the first answer %v after one", again, shelf.loads.Load(), first)
	}
	load("load-b")
	load("")
	if shelf.loads.Load() != 3 {
		t.Fatalf("Load with another request ID and without an ID loaded %d times in all, want three", shelf.loads.Load())
	}
	unload := func(id string) *providerv1.UnloadResponse {
		t.Helper()
		unloaded, err := s.Unload(ctx, &providerv1.UnloadRequest{Profile: "default", Provider: "shelf", Model: "model-a", RequestId: id})
		if err != nil || unloaded.GetSaid() != "Unloaded model-a." {
			t.Fatalf("Unload with request ID %q = %v, %v, want the model unloaded", id, unloaded, err)
		}
		return unloaded
	}
	gone := unload("unload-a")
	if again := unload("unload-a"); !proto.Equal(again, gone) || shelf.unloads.Load() != 1 {
		t.Fatalf("Unload sent again with its request ID = %v after %d unloads, want the first answer after one", again, shelf.unloads.Load())
	}
	unload("unload-b")
	unload("")
	if shelf.unloads.Load() != 3 {
		t.Fatalf("Unload with another request ID and without an ID unloaded %d times in all, want three", shelf.unloads.Load())
	}
	for _, bad := range []struct {
		provider, model string
		want            connect.Code
	}{{"acme", "model-a", connect.CodeFailedPrecondition}, {"shelf", " ", connect.CodeInvalidArgument}, {"nobody", "model-a", connect.CodeNotFound}} {
		if _, err := s.Load(ctx, &providerv1.LoadRequest{Profile: "default", Provider: bad.provider, Model: bad.model}); connect.CodeOf(err) !=
			bad.want {
			t.Errorf("Load(%q) on %s = %v, want %v", bad.model, bad.provider, err, bad.want)
		}
	}
}
