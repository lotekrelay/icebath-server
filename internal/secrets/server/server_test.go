package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	secretsconfig "github.com/lotekrelay/icebath-server/v2/internal/secrets/config"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
)

// keeper is a test mapped store using keeper:// references. It accepts every token but a-refused-token, and cannot find its program for
// an-unchecked-token.
type keeper struct{}

func (keeper) Spec() secrets.Spec {
	return secrets.Spec{Name: "keeper", Label: "Keeper", Short: "Keeper", Shape: secrets.Mapped, Scheme: "keeper",
		Example: "keeper://vault/key", TokenSetting: "token_env", TokenEnv: "KEEPER_TOKEN"}
}

func (keeper) Fetch(context.Context, secrets.Fetch) secrets.Result {
	return secrets.Result{Secrets: map[string]string{}}
}

func (keeper) Verify(_ context.Context, f secrets.Fetch, token string) secrets.Verdict {
	if token == "" {
		token = f.Env["KEEPER_TOKEN"]
	}
	switch token {
	case "":
		return secrets.Verdict{Skipped: "No token is set."}
	case "a-refused-token":
		return secrets.Verdict{Refusal: &secrets.Refusal{Text: "Keeper refused the token.", Kind: secrets.AuthFailed}}
	case "an-unchecked-token":
		return secrets.Verdict{Refusal: &secrets.Refusal{Text: "The keep program is missing.", Kind: secrets.BinaryMissing, Remedy: "Install keep."}}
	}
	return secrets.Verdict{Identity: "a keeper"}
}

func (keeper) Asks() []secrets.Ask {
	return []secrets.Ask{{Key: secrets.TokenField, Title: "Keeper token", Need: true}, {Key: secretsconfig.Of("keeper", "token_env")}}
}

func (keeper) Offer(_ context.Context, _ secrets.Fetch, values map[string]string) (map[string]secrets.Offer, error) {
	return map[string]secrets.Offer{secretsconfig.Of("keeper", "token_env"): {Note: "Listed with " + values[secrets.TokenField]}}, nil
}

func (k keeper) Settle(ctx context.Context, f secrets.Fetch, values map[string]string) (secrets.Settled, error) {
	verdict := k.Verify(ctx, f, values[secrets.TokenField])
	return secrets.Settled{Refusal: verdict.Refusal, Identity: verdict.Identity, Token: values[secrets.TokenField],
		Loaded: map[string]string{"SERVER_TEST_PREVIEW_VALUE": "a", "1BAD": "b"}, Warnings: []string{"a warning"}}, nil
}

// box is a test bulk store that needs only to be turned on.
type box struct{}

func (box) Spec() secrets.Spec {
	return secrets.Spec{Name: "box", Label: "Box", Short: "Box", Shape: secrets.Bulk}
}

func (box) Fetch(context.Context, secrets.Fetch) secrets.Result {
	return secrets.Result{Secrets: map[string]string{}}
}

func TestSourcesAreSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("KEEPER_VAULT", "prod")
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	cfg.Register(config.Sections{{Key: secretsconfig.Section("keeper"), Parent: secretsconfig.Key, Title: "Keeper",
		Settings: []config.Setting{
			{Key: secretsconfig.Of("keeper", secretsconfig.Enabled), Title: "Load", Default: false},
			{Key: secretsconfig.Of("keeper", "token_env"), Title: "Token", Default: "KEEPER_TOKEN"},
			{Key: secretsconfig.Of("keeper", secretsconfig.Env), Title: "Variables", Default: map[string]any{},
				Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Reference", Default: ""}}}},
		}}})
	host.Register(secrets.Sources{keeper{}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	text := "secrets:\n  keeper:\n    enabled: true\n    token_env: ${KEEPER_TOKEN_NAME}\n    env:\n" +
		"      API_KEY: keeper://${KEEPER_VAULT}/api\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	// Write config through cfg.Set so subsequent reads parse the updated file.
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	s := &service{verbs: &Verbs{config: cfg, secrets: host}}
	listed, err := s.Sources(context.Background(), &secretsv1.SourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetSources()) != 1 {
		t.Fatalf("got sources %v, want 1", listed.GetSources())
	}
	source := listed.GetSources()[0]
	// Preserve unexpanded ${NAME} syntax in TokenEnv and Bindings.
	if source.GetTokenEnv() != "${KEEPER_TOKEN_NAME}" {
		t.Fatalf("got TokenEnv %q, want ${KEEPER_TOKEN_NAME}", source.GetTokenEnv())
	}
	if bindings := source.GetBindings(); len(bindings) != 1 || bindings[0].GetVariable() != "API_KEY" ||
		bindings[0].GetReference() != "keeper://${KEEPER_VAULT}/api" {
		t.Fatalf("got Bindings %v", bindings)
	}
	if source.GetFills() != 1 {
		t.Fatalf("got Fills %d, want 1", source.GetFills())
	}
}

// keeping builds SecretService over its own settings folder with the stores keeper and box and the profile settings in text.
func keeping(t *testing.T, text string) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	cfg.Register(config.Sections{{Key: secretsconfig.Section("keeper"), Parent: secretsconfig.Key, Title: "Keeper",
		Settings: []config.Setting{
			{Key: secretsconfig.Of("keeper", secretsconfig.Enabled), Title: "Load", Default: false},
			{Key: secretsconfig.Of("keeper", "token_env"), Title: "Token", Default: "KEEPER_TOKEN"},
			{Key: secretsconfig.Of("keeper", secretsconfig.Env), Title: "Variables", Default: map[string]any{},
				Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Reference", Default: ""}}}},
		}}})
	host.Register(secrets.Sources{keeper{}, box{}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return &service{verbs: &Verbs{config: cfg, secrets: host}}, cfg
}

// TestVariablesAreAddedRenamedAndRemovedOverTheService verifies that Bind with add refuses a variable the store maps, that Rename keeps
// the reference as written, that Unbind of a variable the store does not map is CodeNotFound, and that a preview carries typed actions
// with their words.
func TestVariablesAreAddedRenamedAndRemovedOverTheService(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	s, cfg := keeping(t, "secrets:\n  keeper:\n    env:\n      API_KEY: keeper://${KEEPER_VAULT}/api\n")
	ctx := context.Background()
	if _, err := s.Bind(ctx, &secretsv1.BindRequest{Name: "keeper", Variable: "API_KEY", Reference: "keeper://vault/other", Add: true}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition {
		t.Fatalf("Bind(add, mapped) = %v, want a refusal", err)
	}
	added, err := s.Bind(ctx, &secretsv1.BindRequest{Name: "keeper", Variable: "NEW_KEY", Reference: "keeper://vault/new", Add: true})
	if err != nil || !strings.Contains(added.GetNote(), "once it is on") {
		t.Fatalf("Bind(add, new) = %v, %v; want a note that the store is off", added, err)
	}
	if _, err := s.Rename(ctx, &secretsv1.RenameRequest{Name: "keeper", Variable: "API_KEY", To: "NEW_KEY"}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition {
		t.Fatalf("Rename onto a mapped variable = %v, want a refusal", err)
	}
	renamed, err := s.Rename(ctx, &secretsv1.RenameRequest{Name: "keeper", Variable: "API_KEY", To: "OPENAI_API_KEY"})
	if err != nil || renamed.GetNote() != "Keeper fills OPENAI_API_KEY instead of API_KEY." {
		t.Fatalf("Rename = %v, %v", renamed, err)
	}
	listed, err := s.Sources(ctx, &secretsv1.SourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var references []string
	for _, binding := range listed.GetSources()[0].GetBindings() {
		references = append(references, binding.GetVariable()+"="+binding.GetReference())
	}
	if strings.Join(references, " ") != "NEW_KEY=keeper://vault/new OPENAI_API_KEY=keeper://${KEEPER_VAULT}/api" {
		t.Fatalf("bindings = %v", references)
	}
	if _, err := s.Unbind(ctx, &secretsv1.UnbindRequest{Name: "keeper", Variable: "API_KEY"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Unbind of a variable the store does not map = %v, want CodeNotFound", err)
	}
	previewed, err := s.Preview(ctx, &secretsv1.PreviewRequest{Name: "keeper"})
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range previewed.GetOutcomes() {
		if outcome.GetAction() != secretsv1.Action_ACTION_UNRESOLVED || outcome.GetSaid() != "Not found in the store" {
			t.Fatalf("outcome %v, want unresolved with its words", outcome)
		}
	}
	if len(previewed.GetOutcomes()) != 2 {
		t.Fatalf("outcomes = %v, want both mapped variables unresolved", previewed.GetOutcomes())
	}
	if _, err := s.Switch(ctx, &secretsv1.SwitchRequest{Name: "nothing", On: true}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "keeper") {
		t.Fatalf("Switch(unknown) = %v, want a refusal naming the stores", err)
	}
	switched, err := s.Switch(ctx, &secretsv1.SwitchRequest{Name: "keeper", On: true})
	if err != nil || !strings.HasPrefix(switched.GetNote(), "Keeper is on") {
		t.Fatalf("Switch(on) = %v, %v", switched, err)
	}
	if !cfg.GetBool(secretsconfig.Of("keeper", secretsconfig.Enabled)) {
		t.Fatal("Switch(on) left the store off")
	}
}

// TestSetupChecksSavesAndPreviews verifies that a refused setup saves nothing, that an accepted one saves the token, turns the store on and
// carries each variable's typed action with its words, and that a value without a field is an invalid argument.
func TestSetupChecksSavesAndPreviews(t *testing.T) {
	s, cfg := keeping(t, "")
	ctx := t.Context()
	enabled := secretsconfig.Of("keeper", secretsconfig.Enabled)
	refused, err := s.Setup(ctx, &secretsv1.SetupRequest{Name: "keeper", Values: map[string]string{"token": "a-refused-token"}})
	if err != nil || refused.GetDone() || refused.GetRefusal().GetKind() != "auth_failed" || refused.GetRefusal().GetRemedy() == "" {
		t.Fatalf("Setup(refused token) = %v, %v; want a refusal with a remedy", refused, err)
	}
	if cfg.GetBool(enabled) || cfg.Dotenv()["KEEPER_TOKEN"] != "" {
		t.Fatal("a refused setup saved something")
	}
	if _, err := s.Setup(ctx, &secretsv1.SetupRequest{Name: "keeper", Values: map[string]string{"nothing": "x"}}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Setup(unknown field) = %v, want an invalid argument", err)
	}
	set, err := s.Setup(ctx, &secretsv1.SetupRequest{Name: "keeper", Values: map[string]string{"token": "a-keeper-token"}})
	if err != nil || !set.GetDone() || !set.GetSavedToken() || set.GetIdentity() != "a keeper" || !strings.HasPrefix(set.GetNote(), "Keeper is on") {
		t.Fatalf("Setup = %v, %v", set, err)
	}
	if !cfg.GetBool(enabled) || cfg.Dotenv()["KEEPER_TOKEN"] != "a-keeper-token" {
		t.Fatal("Setup did not save the token and turn the store on")
	}
	if len(set.GetPreview().GetOutcomes()) != 2 || len(set.GetPreview().GetWarnings()) != 1 {
		t.Fatalf("preview = %v", set.GetPreview())
	}
	for _, outcome := range set.GetPreview().GetOutcomes() {
		want := map[string]secretsv1.Action{"SERVER_TEST_PREVIEW_VALUE": secretsv1.Action_ACTION_EXPORT,
			"1BAD": secretsv1.Action_ACTION_SKIP_INVALID}[outcome.GetName()]
		if outcome.GetAction() != want || outcome.GetSaid() == "" {
			t.Fatalf("outcome %s = %v, %q; want %v with words", outcome.GetName(), outcome.GetAction(), outcome.GetSaid(), want)
		}
	}
}

// TestTokensAreVerifiedBeforeTheyAreSaved verifies that a token is not saved when the store refuses it, and that the answer says what to
// do. It verifies that a token the store cannot verify can be saved without verifying, and that saving a token says how to turn the store
// on when it is off. It also verifies that Check skips a store that is off and answers when the store is on.
func TestTokensAreVerifiedBeforeTheyAreSaved(t *testing.T) {
	s, cfg := keeping(t, "")
	ctx := t.Context()
	save := func(token string, verify bool) *secretsv1.SaveTokenResponse {
		t.Helper()
		saved, err := s.SaveToken(ctx, &secretsv1.SaveTokenRequest{Name: "keeper", Token: token, Verify: verify})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	if got := save("a-refused-token", true); got.GetSaved() || got.GetRefusal() == nil || got.GetRemedy() == "" {
		t.Fatalf("SaveToken(refused) = %v", got)
	}
	if got := save("an-unchecked-token", true); got.GetSaved() || !strings.Contains(got.GetRemedy(), "without verifying") {
		t.Fatalf("SaveToken(no program) = %v, want it to offer saving without verifying", got)
	}
	if cfg.Dotenv()["KEEPER_TOKEN"] != "" {
		t.Fatal("a refused token was saved")
	}
	if got := save("a-keeper-token", true); !got.GetSaved() || !got.GetDisabled() || got.GetIdentity() != "a keeper" ||
		!strings.Contains(got.GetRemedy(), "/secrets on keeper") || got.GetEnvPath() != cfg.EnvPath() {
		t.Fatalf("SaveToken(accepted, store off) = %v", got)
	}
	if got, err := s.Check(ctx, &secretsv1.CheckRequest{Name: "keeper"}); err != nil || got.GetSkipped() != "Keeper is off." || got.GetPassed() {
		t.Fatalf("Check(store off) = %v, %v", got, err)
	}
	if err := cfg.Set(secretsconfig.Of("keeper", secretsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	if got := save("a-keeper-token", true); got.GetRemedy() != "" {
		t.Fatalf("SaveToken(accepted, store on).Remedy = %q, want empty", got.GetRemedy())
	}
	if got, err := s.Check(ctx, &secretsv1.CheckRequest{Name: "keeper"}); err != nil || !got.GetPassed() || got.GetIdentity() != "a keeper" {
		t.Fatalf("Check(store on) = %v, %v", got, err)
	}
	if got := save("a-refused-token", false); !got.GetSaved() {
		t.Fatalf("SaveToken(unverified) = %v, want it saved", got)
	}
	if got, err := s.Check(ctx, &secretsv1.CheckRequest{Name: "keeper"}); err != nil || got.GetPassed() || got.GetRefusal() == nil {
		t.Fatalf("Check(refused token) = %v, %v", got, err)
	}
}

// TestAStoreThatNeedsNoSetupSaysSo verifies that a store that needs only to be turned on has an empty form with a note, and refuses a
// check, a token and a setup.
func TestAStoreThatNeedsNoSetupSaysSo(t *testing.T) {
	s, _ := keeping(t, "")
	ctx := t.Context()
	form, err := s.SetupForm(ctx, &secretsv1.SetupFormRequest{Name: "box"})
	if err != nil || len(form.GetFields()) != 0 || form.GetNote() != "Box does not need setup. Turn it on with /secrets on box." {
		t.Fatalf("SetupForm(box) = %v, %v", form, err)
	}
	if _, err := s.Setup(ctx, &secretsv1.SetupRequest{Name: "box"}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "does not need setup") {
		t.Fatalf("Setup(box) = %v, want a refusal", err)
	}
	if _, err := s.Check(ctx, &secretsv1.CheckRequest{Name: "box"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Check(box) = %v, want a refusal", err)
	}
	if _, err := s.SaveToken(ctx, &secretsv1.SaveTokenRequest{Name: "box", Token: "x"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("SaveToken(box) = %v, want a refusal", err)
	}
}
