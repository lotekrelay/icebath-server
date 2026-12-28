package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	secretsserver "github.com/lotekrelay/icebath-server/v2/internal/secrets/server"
	vaultconfig "github.com/lotekrelay/icebath-server/v2/internal/vault/config"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
)

// TestScrubFollowsTheUpstreamScrub verifies Scrub removes ANSI sequences, stray ESC bytes, and Python-trimmed whitespace.
func TestScrubFollowsTheUpstreamScrub(t *testing.T) {
	for in, want := range map[string]string{
		"": "",
		"\x1b[31m[ERROR]\x1b[0m item not found\n": "[ERROR] item not found",
		"\x1b]0;title":                "0;title",
		"\x1b]0;title\x07denied":      "denied",
		"secret ends\x1b":             "secret ends",
		"a\x1b\x01b":                  "a\x01b",
		"\x1c\x1f not signed in \x1e": "not signed in",
		"\u009b31mred":                "red",
	} {
		if got := Scrub(in); got != want {
			t.Errorf("%q scrubs to %q, want %q", in, got, want)
		}
	}
}

// TestQuotedCutsTheErrorTextOfOp verifies Quoted scrubs error text before truncating to 200 characters.
func TestQuotedCutsTheErrorTextOfOp(t *testing.T) {
	long := strings.Repeat("é", 199) + "xy"
	for in, want := range map[string]string{
		"": "",
		"\x1b[31m[ERROR]\x1b[0m item not found\n": "[ERROR] item not found",
		long:                       strings.Repeat("é", 199) + "x",
		" \n\x1c" + long + " tail": strings.Repeat("é", 199) + "x",
		"\x1b[1m" + strings.Repeat("a", 200) + "\x1b[0m": strings.Repeat("a", 200),
		strings.Repeat("b", 199) + " \x1b[0mc":           strings.Repeat("b", 199) + " ",
	} {
		if got := Quoted(in); got != want {
			t.Errorf("%q is quoted as %q, want %q", in, got, want)
		}
	}
	if got := Quoted(strings.Repeat("z", 5000)); len([]rune(got)) != ErrorChars {
		t.Errorf("long error truncated to %d characters, want %d", len([]rune(got)), ErrorChars)
	}
}

func TestValidateSaysReferencesAsWritten(t *testing.T) {
	valid, warnings := Validate(map[string]string{"API_KEY": "op://vault/item/field", "BROKEN": "vault/item"},
		map[string]string{"API_KEY": "op://${OP_TEST_VAULT}/item/field", "BROKEN": "${OP_TEST_BROKEN}"})
	if !reflect.DeepEqual(valid, map[string]string{"API_KEY": "op://vault/item/field"}) {
		t.Fatalf("valid references = %v", valid)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"${OP_TEST_BROKEN}"`) || strings.Contains(warnings[0], "vault/item") {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestReadFailuresSayReferencesAsWritten(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	op := filepath.Join(t.TempDir(), "op")
	if err := os.WriteFile(op, []byte("#!/bin/sh\necho 'no such item' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, warnings, err := (&Store{}).Pull(context.Background(), Pull{References: map[string]string{"API_KEY": "op://vault/item/field"},
		Written: map[string]string{"API_KEY": "op://${OP_TEST_VAULT}/item/field"}, Binary: op, Env: map[string]string{}})
	if err != nil || len(got) != 0 {
		t.Fatalf("pull returned %v, %v", got, err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "op://${OP_TEST_VAULT}/item/field") ||
		strings.Contains(warnings[0], "op://vault/") {
		t.Fatalf("expected written reference in warning, got %v", warnings)
	}
}

func TestSettingsAreReadAndShown(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("OP_TEST_VAULT", "Private")
	t.Setenv("OP_TEST_PROGRAM", filepath.Join(dir, "no-such-op"))
	cfg := config.New(dir)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	onepasswordconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry)
	host.Register(registry)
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
	text := "secrets:\n  onepassword:\n    enabled: true\n    binary_path: ${OP_TEST_PROGRAM}\n    env:\n" +
		"      API_KEY: op://${OP_TEST_VAULT}/OpenAI/credential\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	if got := References(cfg); !reflect.DeepEqual(got, map[string]string{"API_KEY": "op://Private/OpenAI/credential"}) {
		t.Fatalf("References = %v", got)
	}
	if got := WrittenReferences(cfg); !reflect.DeepEqual(got, map[string]string{"API_KEY": "op://${OP_TEST_VAULT}/OpenAI/credential"}) {
		t.Fatalf("WrittenReferences = %v", got)
	}
	// Resolve uses the expanded path, while states, facts and errors give the raw written value.
	if read, written := Pinned(cfg); read != filepath.Join(dir, "no-such-op") || written != "${OP_TEST_PROGRAM}" {
		t.Fatalf("Pinned = (%q, %q)", read, written)
	}
	fetch := secrets.Fetch{Config: cfg.Plain(), Env: map[string]string{}}
	if short, sentence := store.Needs(context.Background(), fetch); short != "Needs op CLI" ||
		!strings.Contains(sentence, "${OP_TEST_PROGRAM}") {
		t.Fatalf("Needs returned (%q, %q)", short, sentence)
	}
	if result := store.Fetch(context.Background(), fetch); !strings.Contains(result.Error, "${OP_TEST_PROGRAM}") {
		t.Fatalf("Fetch error = %q, want ${OP_TEST_PROGRAM}", result.Error)
	}
}

// onepasswordOf writes text to the profile's config.yaml, and returns the 1Password store, the profile's config and the file path.
func onepasswordOf(t *testing.T, text string) (*Store, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("PATH", filepath.Join(dir, "bin"))
	t.Setenv(onepasswordconfig.DefaultTokenEnv, "")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	onepasswordconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry)
	host.Register(registry)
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
	return store, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// formOf returns the setup form's fields by key.
func formOf(t *testing.T, store *Store, cfg *config.Config) map[string]*secretsv1.Field {
	t.Helper()
	form, err := secretsserver.New(cfg, store.Host()).SetupForm(t.Context(), cfg, onepasswordconfig.Name, nil)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]*secretsv1.Field{}
	for _, field := range form.GetFields() {
		fields[field.GetKey()] = field
	}
	return fields
}

// referenced is a sample config with variable references and a YAML comment.
const referenced = "secrets:\n  onepassword:\n    enabled: true\n    account: ${OP_TEST_ACCOUNT}\n" +
	"    service_account_token_env: ${OP_TEST_TOKEN_NAME}\n    # the program\n    binary_path: ${OP_TEST_PROGRAM}\n    env:\n" +
	"      API_KEY: op://${OP_TEST_VAULT}/OpenAI/credential\n"

func TestStateIsWritten(t *testing.T) {
	t.Setenv("OP_TEST_ACCOUNT", "my.1password.com")
	t.Setenv("OP_TEST_TOKEN_NAME", "OP_TEST_TOKEN")
	t.Setenv("OP_TEST_TOKEN", "ops_a-token-never-shown")
	program := filepath.Join(t.TempDir(), "no-such-op")
	t.Setenv("OP_TEST_PROGRAM", program)
	t.Setenv("OP_TEST_VAULT", "Private")
	store, cfg, _ := onepasswordOf(t, referenced)
	fields := formOf(t, store, cfg)
	if fields[onepasswordconfig.Account].GetValue() != "${OP_TEST_ACCOUNT}" || fields[onepasswordconfig.TokenEnv].GetValue() != "${OP_TEST_TOKEN_NAME}" ||
		fields[onepasswordconfig.Binary].GetValue() != "${OP_TEST_PROGRAM}" {
		t.Fatalf("unexpected fields: %v", fields)
	}
	if token := fields[secrets.TokenField]; !token.GetSecret() || !token.GetSet() || token.GetValue() != "" {
		t.Fatalf("token field = %v, want it set and never shown", token)
	}
	source, err := secretsserver.New(cfg, store.Host()).Source(t.Context(), cfg, onepasswordconfig.Name)
	if err != nil {
		t.Fatal(err)
	}
	if refs := source.GetBindings(); len(refs) != 1 || refs[0].GetVariable() != "API_KEY" ||
		refs[0].GetReference() != "op://${OP_TEST_VAULT}/OpenAI/credential" {
		t.Fatalf("unexpected references: %v", refs)
	}
	// Look up the token in the expanded environment variable name.
	if !source.GetTokenSet() || source.GetTokenEnv() != "${OP_TEST_TOKEN_NAME}" {
		t.Fatalf("TokenSet = %t, TokenEnv = %q; want the token found and its variable as written", source.GetTokenSet(), source.GetTokenEnv())
	}
	// Execution settings resolve all variable references.
	if read, _ := Pinned(cfg); read != program || cfg.GetString(onepasswordconfig.Account) != "my.1password.com" {
		t.Fatalf("pinned = %q, account = %q", read, cfg.GetString(onepasswordconfig.Account))
	}
}

func TestSetupKeepsWhatIsWritten(t *testing.T) {
	t.Setenv("OP_TEST_TOKEN_NAME", "OP_TEST_TOKEN")
	_, cfg, path := onepasswordOf(t, referenced)
	before := file(t, path)
	// Passing back raw reference strings preserves the existing config file.
	if err := secrets.Save(cfg, chosen("${OP_TEST_ACCOUNT}", map[string]string{onepasswordconfig.TokenEnv: "${OP_TEST_TOKEN_NAME}",
		onepasswordconfig.Binary: "${OP_TEST_PROGRAM}"})...); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("config file changed:\n%s", got)
	}
	// Signing in with a token clears only the account setting.
	if err := secrets.Save(cfg, chosen("", nil)...); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "    account: ${OP_TEST_ACCOUNT}\n", "", 1); got != want {
		t.Fatalf("got config:\n%s\nwant:\n%s", got, want)
	}
	// Invalid token variable names are rejected without modifying settings.
	if err := secrets.Save(cfg, chosen("", map[string]string{onepasswordconfig.TokenEnv: "not a name"})...); err == nil {
		t.Fatal("expected error for invalid token variable name")
	}
}

// TestOnePasswordSaysWhatToDo verifies what the store says to do: how to install op, and what to do when op does not know any account, when
// op rejected a token and when op is not signed in to an account. It also verifies that the setup form says how to make a token, and that
// the store links to the op guide.
func TestOnePasswordSaysWhatToDo(t *testing.T) {
	if got := listed(nil, "", "").Note; got != noAccounts || !strings.Contains(got, "op account add") {
		t.Fatalf("listed(none).Note = %q", got)
	}
	if got := listed([]Account{{Address: "my.1password.com", Email: "me@example.com"}}, "", ""); got.Note != "" || len(got.Choices) != 1 {
		t.Fatalf("listed(one) = %v, want the account and no note", got)
	}
	if !strings.Contains(InstallHint, onepasswordconfig.Docs) || !strings.Contains(InstallHint, onepasswordconfig.Binary) {
		t.Fatalf("InstallHint = %q, want the guide and the program setting", InstallHint)
	}
	for _, c := range []struct {
		refusal *secrets.Refusal
		says    string
	}{
		{uninstalled(""), onepasswordconfig.Docs},
		{unsigned(true), "rejected the service account token"},
		{unsigned(false), "Integrate with 1Password CLI"},
		{unsigned(false), "op signin"},
	} {
		if got := c.refusal.Said(); !strings.Contains(got, c.says) {
			t.Fatalf("%v says %q, want it to say %q", c.refusal, got, c.says)
		}
	}
	store, cfg, _ := onepasswordOf(t, "")
	fields := formOf(t, store, cfg)
	if about := fields[secrets.TokenField].GetAbout(); store.Spec().Docs != onepasswordconfig.Docs || !strings.Contains(about, "Service accounts") {
		t.Fatalf("docs = %q, token help = %q", store.Spec().Docs, about)
	}
	if refusal := fields[onepasswordconfig.Account].GetRefusal(); refusal.GetKind() != string(secrets.BinaryMissing) ||
		refusal.GetRemedy() != InstallHint {
		t.Fatalf("accounts without op = %v, want how to install op", refusal)
	}
}

// TestSetupSavesOnlyAfterOpSignedIn verifies that a setup op refuses saves nothing, and that one op accepts saves the token, clears the
// account, turns the store on and says who op signed in as.
func TestSetupSavesOnlyAfterOpSignedIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	op := filepath.Join(t.TempDir(), "op")
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo 2.0.0; exit 0; fi
if [ "$OP_SERVICE_ACCOUNT_TOKEN" = ops_good ]; then echo robot@example.com; exit 0; fi
exit 1
`
	if err := os.WriteFile(op, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	store, cfg, path := onepasswordOf(t, "secrets:\n  onepassword:\n    account: my.1password.com\n")
	verbs := secretsserver.New(cfg, store.Host())
	before := file(t, path)
	setup := func(token string) *secretsv1.SetupResponse {
		t.Helper()
		set, err := verbs.Setup(t.Context(), cfg, onepasswordconfig.Name, map[string]string{secrets.TokenField: token, onepasswordconfig.Binary: op})
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	refused := setup("ops_bad")
	if refused.GetDone() || refused.GetRefusal().GetKind() != string(secrets.AuthFailed) || refused.GetRefusal().GetRemedy() == "" {
		t.Fatalf("Setup(rejected token) = %v, want a refusal", refused)
	}
	if got := file(t, path); got != before || cfg.Dotenv()[onepasswordconfig.DefaultTokenEnv] != "" {
		t.Fatalf("a refused setup saved something:\n%s", got)
	}
	set := setup("ops_good")
	if !set.GetDone() || !set.GetSavedToken() || set.GetIdentity() != "robot@example.com" {
		t.Fatalf("Setup(accepted token) = %v", set)
	}
	if !cfg.GetBool(onepasswordconfig.Enabled) || cfg.GetString(onepasswordconfig.Account) != "" ||
		cfg.Dotenv()[onepasswordconfig.DefaultTokenEnv] != "ops_good" {
		t.Fatalf("after setup: config\n%s", file(t, path))
	}
	checked, err := verbs.Check(t.Context(), cfg, onepasswordconfig.Name)
	if err != nil || !checked.GetPassed() || checked.GetIdentity() != "robot@example.com" {
		t.Fatalf("Check after setup = %v, %v", checked, err)
	}
}

// opIn writes a stand-in op into a new folder and returns that folder. It is signed in to my.1password.com and takes the token ops_good.
// OP_CONFIG_DIR chooses whether it lists two accounts or an empty list, fails, or answers something unreadable.
func opIn(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	bin := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = account ]; then
	case "$OP_CONFIG_DIR" in
	none) echo '[]' ;;
	unreadable) echo 'no JSON' ;;
	failing) echo 'the network is down' >&2; exit 1 ;;
	*) echo '[{"url":"my.1password.com","email":"me@example.com"},{"url":" "},{"url":"team.1password.com","email":"team@example.com"}]' ;;
	esac
	exit 0
fi
if [ -n "$OP_SERVICE_ACCOUNT_TOKEN" ]; then
	if [ "$OP_SERVICE_ACCOUNT_TOKEN" = ops_good ]; then echo robot@example.com; exit 0; fi
	exit 1
fi
if [ "$2 $3" = "--account my.1password.com" ]; then echo me@example.com; exit 0; fi
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "op"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// asking returns what the store reads for cfg in a check or a setup, with env as the profile's environment.
func asking(cfg *config.Config, env map[string]string) secrets.Fetch {
	return secrets.Fetch{Config: cfg.Plain(), Env: env, Fresh: true}
}

// TestVerifySignsOpIn verifies that a check signs op in with the entered token first, the saved token second and the account in settings
// last, and gives the identity that signed in. It also verifies that a refusal says what was refused, and that without op a check with the
// saved sign-in is skipped and an entered token is refused.
func TestVerifySignsOpIn(t *testing.T) {
	bin := opIn(t)
	store, cfg, _ := onepasswordOf(t, "secrets:\n  onepassword:\n    account: my.1password.com\n")
	with := func(token string) map[string]string {
		return map[string]string{"PATH": bin, onepasswordconfig.DefaultTokenEnv: token}
	}
	for _, c := range []struct {
		saved, entered, want string
	}{{"", "", "me@example.com"}, {"ops_good", "", "robot@example.com"}, {"ops_bad", "ops_good", "robot@example.com"}} {
		if got := store.Verify(t.Context(), asking(cfg, with(c.saved)), c.entered); !reflect.DeepEqual(got, secrets.Verdict{Identity: c.want}) {
			t.Errorf("Verify with %q saved and %q entered = %+v, want it signed in as %s", c.saved, c.entered, got, c.want)
		}
	}
	for _, c := range []struct{ saved, entered string }{{"ops_bad", ""}, {"", "ops_bad"}} {
		if got := store.Verify(t.Context(), asking(cfg, with(c.saved)), c.entered); !reflect.DeepEqual(got.Refusal, unsigned(true)) {
			t.Errorf("Verify with a token op does not take = %+v, want the token refusal", got)
		}
	}
	if err := cfg.Set(onepasswordconfig.Account, "team.1password.com"); err != nil {
		t.Fatal(err)
	}
	if got := store.Verify(t.Context(), asking(cfg, with("")), ""); !reflect.DeepEqual(got.Refusal, unsigned(false)) {
		t.Errorf("Verify with a signed-out account = %+v, want the account refusal", got)
	}
	nowhere := map[string]string{"PATH": filepath.Join(bin, "nowhere")}
	if got := store.Verify(t.Context(), asking(cfg, nowhere), ""); got.Skipped != Missing("") || got.Remedy != InstallHint || got.Refusal != nil {
		t.Errorf("Verify without op = %+v, want it skipped with how to install op", got)
	}
	if got := store.Verify(t.Context(), asking(cfg, nowhere), "ops_good"); got.Skipped != "" || !reflect.DeepEqual(got.Refusal, uninstalled("")) {
		t.Errorf("Verify with an entered token and without op = %+v, want a refusal with how to install op", got)
	}
}

// TestOfferListsTheAccountsOfOp verifies that a setup offers the accounts op knows, that the account in use keeps its written value, that
// the setup says what to do when op does not know any accounts or cannot list them, and that it uses the entered program instead of the
// program on PATH.
func TestOfferListsTheAccountsOfOp(t *testing.T) {
	bin := opIn(t)
	t.Setenv("OP_TEST_ACCOUNT", "team.1password.com")
	store, cfg, _ := onepasswordOf(t, "secrets:\n  onepassword:\n    account: ${OP_TEST_ACCOUNT}\n")
	accounts := func(env map[string]string, values map[string]string) secrets.Offer {
		t.Helper()
		offers, err := store.Offer(t.Context(), asking(cfg, env), values)
		if err != nil {
			t.Fatal(err)
		}
		return offers[onepasswordconfig.Account]
	}
	mine := secrets.Choice{Value: "my.1password.com", Title: "my.1password.com", About: "me@example.com"}
	team := secrets.Choice{Value: "${OP_TEST_ACCOUNT}", Title: "team.1password.com", About: "team@example.com", Current: true}
	if got := accounts(map[string]string{"PATH": bin}, nil); got.Refusal != nil || got.Note != "" || !slices.Equal(got.Choices, []secrets.Choice{mine, team}) {
		t.Errorf("accounts = %+v, want both, and the written value for the account in use", got)
	}
	mine.Current, team.Current, team.Value = true, false, "team.1password.com"
	entered := map[string]string{onepasswordconfig.Account: "my.1password.com", onepasswordconfig.Binary: filepath.Join(bin, "op")}
	if got := accounts(nil, entered); got.Refusal != nil || !slices.Equal(got.Choices, []secrets.Choice{mine, team}) {
		t.Errorf("accounts with an entered account and program = %+v, want the entered account in use", got)
	}
	if got := accounts(map[string]string{"PATH": bin, "OP_CONFIG_DIR": "none"}, nil); got.Note != noAccounts || len(got.Choices) != 0 {
		t.Errorf("accounts from an op without accounts = %+v, want what to do", got)
	}
	if got := accounts(map[string]string{"PATH": bin, "OP_CONFIG_DIR": "failing"}, nil); got.Refusal == nil || got.Refusal.Kind != secrets.Network {
		t.Errorf("accounts from an op that fails = %+v, want its failure", got)
	}
	if got := accounts(map[string]string{"PATH": bin, "OP_CONFIG_DIR": "unreadable"}, nil); got.Refusal == nil ||
		!strings.Contains(got.Refusal.Text, "unreadable account JSON") {
		t.Errorf("accounts op answers unreadably = %+v, want it said", got)
	}
}

// TestSettleSignsOpInBeforeAnythingIsSaved verifies that a setup signs op in with the entered token first, the saved token from the entered
// variable second and the account last. It also verifies that the setup says to save the account only when no token signs in, and that
// nothing is to be saved when op is missing or every sign-in fails.
func TestSettleSignsOpInBeforeAnythingIsSaved(t *testing.T) {
	bin := opIn(t)
	t.Setenv("OP_TEST_TOKEN_NAME", "OP_TEST_TOKEN")
	store, cfg, _ := onepasswordOf(t, "")
	account := map[string]string{onepasswordconfig.Account: " my.1password.com "}
	for _, c := range []struct {
		what   string
		env    map[string]string
		values map[string]string
		want   secrets.Settled
	}{
		{"an account", map[string]string{"PATH": bin}, account, secrets.Settled{TokenEnv: onepasswordconfig.DefaultTokenEnv,
			Identity: "me@example.com", Settings: []secrets.Saved{{Key: onepasswordconfig.Account, Value: "my.1password.com"}}}},
		{"an entered token", map[string]string{"PATH": bin}, map[string]string{secrets.TokenField: " ops_good ",
			onepasswordconfig.Account: "my.1password.com"}, secrets.Settled{Token: "ops_good", TokenEnv: onepasswordconfig.DefaultTokenEnv,
			Identity: "robot@example.com", Settings: []secrets.Saved{{Key: onepasswordconfig.Account}}}},
		{"a token saved elsewhere", map[string]string{"PATH": bin, "OP_TEST_TOKEN": "ops_good"},
			map[string]string{onepasswordconfig.TokenEnv: "${OP_TEST_TOKEN_NAME}"}, secrets.Settled{TokenEnv: "${OP_TEST_TOKEN_NAME}",
				EnvToken: true, Identity: "robot@example.com", Settings: []secrets.Saved{{Key: onepasswordconfig.Account},
					{Key: onepasswordconfig.TokenEnv, Value: "${OP_TEST_TOKEN_NAME}"}}}},
		{"a wrong token", map[string]string{"PATH": bin}, map[string]string{secrets.TokenField: "ops_bad"}, secrets.Settled{Refusal: unsigned(true)}},
		{"nothing", map[string]string{"PATH": bin}, nil, secrets.Settled{Refusal: unsigned(false)}},
		{"no op", map[string]string{"PATH": filepath.Join(bin, "nowhere")}, account, secrets.Settled{Refusal: uninstalled("")}},
	} {
		if got, err := store.Settle(t.Context(), asking(cfg, c.env), c.values); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("Settle with %s = %+v (%v), %v, want %+v", c.what, got, got.Refusal, err, c.want)
		}
	}
	var keys []string
	for _, ask := range store.Asks() {
		keys = append(keys, ask.Key)
	}
	if want := []string{secrets.TokenField, onepasswordconfig.Account, onepasswordconfig.TokenEnv, onepasswordconfig.Binary}; !slices.Equal(keys, want) {
		t.Errorf("Asks = %v, want %v", keys, want)
	}
}

// awayFrom is why a profile runs elsewhere in these tests.
type awayFrom struct{ error }

func (awayFrom) Keys() string { return "The keys are elsewhere." }

// TestTheAccountPickerSaysWhyItIsEmpty verifies that the picker lists each account op knows on this computer under one heading. It also
// verifies that the note gives the reason when op is missing or the profile runs elsewhere, so people can type the account.
func TestTheAccountPickerSaysWhyItIsEmpty(t *testing.T) {
	bin := opIn(t)
	store, cfg, _ := onepasswordOf(t, "")
	t.Setenv("OP_CONFIG_DIR", "")
	pickers := store.Pickers()
	if len(pickers) != 1 || pickers[0].Kind != onepasswordconfig.Accounts || !pickers[0].Custom || !pickers[0].Local {
		t.Fatalf("Pickers = %+v, want only the account picker, which takes a typed account too", pickers)
	}
	picked := func() config.PickerResult {
		t.Helper()
		result, err := pickers[0].Choices(t.Context(), cfg, config.PickerQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := picked(); len(got.Options) != 0 || got.Note != uninstalled("").Said() {
		t.Errorf("accounts without op = %+v, want how to install it", got)
	}
	t.Setenv("PATH", bin)
	if got := picked(); got.Note != "" || len(got.Options) != 2 || got.Options[0].Value != "my.1password.com" ||
		got.Options[0].About != "me@example.com" || got.Options[1].Value != "team.1password.com" || got.Options[1].Group != got.Options[0].Group {
		t.Errorf("accounts = %+v, want the two op knows", got)
	}
	cfg.UseAway(func(string) config.Away { return awayFrom{errors.New("The profile runs in a container.")} })
	if got := picked(); len(got.Options) != 0 || got.Note != "The profile runs in a container." {
		t.Errorf("accounts for a profile that runs elsewhere = %+v, want why", got)
	}
}
