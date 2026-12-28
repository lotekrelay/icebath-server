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

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	bitwardenconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	secretsserver "github.com/lotekrelay/icebath-server/v2/internal/secrets/server"
	vaultconfig "github.com/lotekrelay/icebath-server/v2/internal/vault/config"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
)

func TestTokenIsNamedAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("BW_TEST_TOKEN_NAME", "BW_TEST_UNSET_TOKEN")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry, nil)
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
	text := "secrets:\n  bitwarden:\n    enabled: true\n    project_id: project-one\n    access_token_env: ${BW_TEST_TOKEN_NAME}\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	// Token lookup expands ${VAR}, while user-facing Needs/Fetch messages preserve the unexpanded reference.
	if got := store.TokenEnv(cfg); got != "BW_TEST_UNSET_TOKEN" {
		t.Fatalf("TokenEnv = %s, want BW_TEST_UNSET_TOKEN", got)
	}
	fetch := secrets.Fetch{Config: cfg.Plain(), Env: map[string]string{}}
	short, sentence := store.Needs(context.Background(), fetch)
	if short != "Needs an access token" || !strings.Contains(sentence, "${BW_TEST_TOKEN_NAME}") ||
		strings.Contains(sentence, "BW_TEST_UNSET_TOKEN") {
		t.Fatalf("Needs = %q: %q", short, sentence)
	}
	result := store.Fetch(context.Background(), fetch)
	if !strings.Contains(result.Error, "${BW_TEST_TOKEN_NAME}") || strings.Contains(result.Error, "BW_TEST_UNSET_TOKEN") {
		t.Fatalf("Fetch error = %q", result.Error)
	}
}

// TestBwsReadsTheServerOfTheKeysFile verifies that bws gets the server the store sets, keeps the BWS_SERVER_URL of the environment when
// the store sets none, and always gets the token in the variable bws reads.
func TestBwsReadsTheServerOfTheKeysFile(t *testing.T) {
	env := map[string]string{bitwardenconfig.ServerURLEnv: EUServer}
	if got := child(env, "0.token", "")[bitwardenconfig.ServerURLEnv]; got != EUServer {
		t.Fatalf("child(no server)[%s] = %q, want the environment's %s", bitwardenconfig.ServerURLEnv, got, EUServer)
	}
	if got := child(env, "0.token", "https://bw.example.com")[bitwardenconfig.ServerURLEnv]; got != "https://bw.example.com" {
		t.Fatalf("child(server)[%s] = %q, want the store's server", bitwardenconfig.ServerURLEnv, got)
	}
	if got := child(nil, "0.token", "")[accessTokenEnv]; got != "0.token" {
		t.Fatalf("child()[%s] = %q, want the token", accessTokenEnv, got)
	}
	if env[accessTokenEnv] != "" {
		t.Fatal("child() wrote the token into the environment it was given")
	}
}

// TestDescribeSaysTheServerAndSettingsAsWritten verifies that the facts /secrets status and SecretService.Sources give for Bitwarden say
// a setting written as a ${NAME} reference as written, and the server bws uses with where it comes from.
func TestDescribeSaysTheServerAndSettingsAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("BW_TEST_PROJECT", "project-one")
	t.Setenv("BW_TEST_OFFLINE", "true")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	pk := packages.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry, &pk.Registry)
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
	text := "secrets:\n  bitwarden:\n    project_id: ${BW_TEST_PROJECT}\n    encrypted_cache:\n      enabled: ${BW_TEST_OFFLINE}\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	for _, fact := range store.Describe(context.Background(), secrets.Fetch{Config: cfg.Plain(),
		Env: map[string]string{bitwardenconfig.ServerURLEnv: EUServer}}) {
		said[fact.Label] = fact.Value
	}
	for label, want := range map[string]string{"Project": "${BW_TEST_PROJECT}", "Server": EUServer + " from " + bitwardenconfig.ServerURLEnv,
		"Region": "EU cloud", "Offline copy": "${BW_TEST_OFFLINE}", "Override existing": "On"} {
		if said[label] != want {
			t.Fatalf("fact %s = %q, want %q (all: %v)", label, said[label], want, said)
		}
	}
	if said["Program"] == "" {
		t.Fatalf("Describe() says no program: %v", said)
	}
}

// bitwardenOf writes text to the profile's config.yaml, and returns the Bitwarden store, the profile's config and the file path.
func bitwardenOf(t *testing.T, text string) (*Store, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(bitwardenconfig.DefaultTokenEnv, "")
	t.Setenv(bitwardenconfig.ServerURLEnv, "")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	pk := packages.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry, &pk.Registry)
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

// formOf returns the setup form's fields by key, with values in place of the saved values.
func formOf(t *testing.T, store *Store, cfg *config.Config, values map[string]string) map[string]*secretsv1.Field {
	t.Helper()
	form, err := secretsserver.New(cfg, store.Host()).SetupForm(t.Context(), cfg, bitwardenconfig.Name, values)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]*secretsv1.Field{}
	for _, field := range form.GetFields() {
		fields[field.GetKey()] = field
	}
	return fields
}

// currentOf returns the title of field's current choice.
func currentOf(field *secretsv1.Field) string {
	for _, choice := range field.GetChoices() {
		if choice.GetCurrent() {
			return choice.GetTitle()
		}
	}
	return ""
}

// A sample Bitwarden config with ${VAR} references and an inline YAML comment.
const referenced = "secrets:\n  bitwarden:\n    enabled: true\n    # the project\n    project_id: ${BW_TEST_PROJECT}\n" +
	"    server_url: ${BW_TEST_SERVER}\n    access_token_env: ${BW_TEST_TOKEN_NAME}\n"

func TestStateIsWritten(t *testing.T) {
	t.Setenv("BW_TEST_PROJECT", "project-one")
	t.Setenv("BW_TEST_SERVER", "https://vault.bitwarden.eu")
	t.Setenv("BW_TEST_TOKEN_NAME", "BW_TEST_TOKEN")
	t.Setenv("BW_TEST_TOKEN", "0.a-token-never-shown")
	store, cfg, _ := bitwardenOf(t, referenced)
	source, err := secretsserver.New(cfg, store.Host()).Source(t.Context(), cfg, bitwardenconfig.Name)
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	for _, fact := range source.GetFacts() {
		said[fact.GetLabel()] = fact.GetValue()
	}
	if said["Project"] != "${BW_TEST_PROJECT}" || said["Server"] != "${BW_TEST_SERVER}" || source.GetTokenEnv() != "${BW_TEST_TOKEN_NAME}" {
		t.Fatalf("Source() = %v", source)
	}
	// Token lookup expands ${VAR} references when checking whether the token is set.
	if !source.GetTokenSet() || !source.GetEnabled() {
		t.Fatalf("TokenSet=%v, Enabled=%v; want true, true", source.GetTokenSet(), source.GetEnabled())
	}
	if source.GetEnvPath() != cfg.EnvPath() || source.GetTokenHelp() != bitwardenconfig.TokenHelp || source.GetDocs() != bitwardenconfig.Docs {
		t.Fatalf("EnvPath=%q, TokenHelp=%q, Docs=%q", source.GetEnvPath(), source.GetTokenHelp(), source.GetDocs())
	}
}

func TestProjectInUseIsListedAsWritten(t *testing.T) {
	t.Setenv("BW_TEST_PROJECT", "project-one")
	_, cfg, _ := bitwardenOf(t, referenced)
	projects := []Project{{ID: "project-one", Name: "One"}, {ID: "project-two", Name: "Two"}}
	if got := listed(cfg, projects, "${BW_TEST_PROJECT}").Choices; len(got) != 2 || got[0].Value != "${BW_TEST_PROJECT}" ||
		got[0].Title != "One" || !got[0].Current || got[1].Value != "project-two" || got[1].Current {
		t.Fatalf("listed() = %v", got)
	}
	// Hidden project reports the unexpanded ${VAR} reference when inaccessible.
	if got := hidden(cfg, projects[1:]); got != "${BW_TEST_PROJECT}" {
		t.Fatalf("hidden(missing) = %q, want ${BW_TEST_PROJECT}", got)
	}
	if got := hidden(cfg, projects); got != "" {
		t.Fatalf("hidden(present) = %q, want empty", got)
	}
}

func TestSetupKeepsWhatIsWritten(t *testing.T) {
	_, cfg, path := bitwardenOf(t, referenced)
	before := file(t, path)
	// Round-tripping unchanged ${VAR} references preserves config.yaml formatting and comments.
	if err := secrets.Save(cfg, chosen("${BW_TEST_PROJECT}", "${BW_TEST_SERVER}")...); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("round-trip modified config.yaml:\n%s", got)
	}
	// Selecting a literal project updates project_id, and empty server clears server_url.
	if err := secrets.Save(cfg, chosen("project-two", "")...); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "project_id: ${BW_TEST_PROJECT}", "project_id: project-two", 1)
	want = strings.Replace(want, "    server_url: ${BW_TEST_SERVER}\n", "", 1)
	if got := file(t, path); got != want {
		t.Fatalf("updated config.yaml =\n%s\nwant:\n%s", got, want)
	}
}

// TestSetupRefusesAServerWithoutScheme verifies that a server URL is taken with https:// or http:// or as a ${NAME} reference, trimmed of
// spaces and trailing slashes, that an empty one is the US cloud, and that Setup and SetupForm refuse any other with
// CodeInvalidArgument before they run bws or save anything.
func TestSetupRefusesAServerWithoutScheme(t *testing.T) {
	for typed, ok := range map[string]bool{
		"https://vault.example.com":    true,
		"http://localhost:8080":        true,
		"${BW_SERVER}":                 true,
		"https://${BW_HOST}/bitwarden": true,
		"":                             true,
		"vault.example.com":            false,
		"ftp://vault.example.com":      false,
	} {
		if _, err := address(typed); (err == nil) != ok {
			t.Fatalf("address(%q) = %v, want accepted=%t", typed, err, ok)
		}
	}
	if got, err := address(" https://vault.example.com/ "); err != nil || got != "https://vault.example.com" {
		t.Fatalf("address(trailing slash) = %q, %v; want https://vault.example.com", got, err)
	}
	store, cfg, path := bitwardenOf(t, referenced)
	before := file(t, path)
	verbs := secretsserver.New(cfg, store.Host())
	values := map[string]string{secrets.TokenField: "0.a-token", bitwardenconfig.ProjectID: "project-one",
		bitwardenconfig.ServerURL: "vault.example.com"}
	_, err := verbs.Setup(t.Context(), cfg, bitwardenconfig.Name, values)
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("Setup(vault.example.com) = %v, want an invalid argument naming https://", err)
	}
	if _, err := verbs.SetupForm(t.Context(), cfg, bitwardenconfig.Name, values); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetupForm(vault.example.com) = %v, want an invalid argument", err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("a refused setup changed config.yaml:\n%s", got)
	}
}

// TestSetupFormListsRegions verifies that the setup form offers the US cloud, the EU cloud and a self-hosted server, marks the region of
// the server in settings, gives that server as written, and says how to make an access token.
func TestSetupFormListsRegions(t *testing.T) {
	t.Setenv("BW_TEST_SERVER", EUServer)
	store, cfg, _ := bitwardenOf(t, referenced)
	fields := formOf(t, store, cfg, nil)
	server := fields[bitwardenconfig.ServerURL]
	var titles []string
	for _, region := range server.GetChoices() {
		titles = append(titles, region.GetTitle())
		if region.GetTitle() == "" || region.GetAbout() == "" {
			t.Fatalf("region %v has no title or detail", region)
		}
		if want := map[string]string{"EU cloud": EUServer}[region.GetTitle()]; region.GetValue() != want {
			t.Fatalf("region %s server = %q, want %q", region.GetTitle(), region.GetValue(), want)
		}
		if region.GetTyped() != (region.GetTitle() == "Self-hosted") {
			t.Fatalf("region %s typed = %t, want only the self-hosted server typed", region.GetTitle(), region.GetTyped())
		}
	}
	if !slices.Equal(titles, []string{"US cloud", "EU cloud", "Self-hosted"}) {
		t.Fatalf("regions = %v, want US cloud, EU cloud, Self-hosted", titles)
	}
	if currentOf(server) != "EU cloud" || server.GetValue() != "${BW_TEST_SERVER}" || server.GetNote() != "" {
		t.Fatalf("region = %q, server = %q, note = %q; want the EU cloud from the written reference", currentOf(server), server.GetValue(),
			server.GetNote())
	}
	token := fields[secrets.TokenField]
	if !token.GetSecret() || !token.GetRequired() || token.GetSet() || !strings.Contains(token.GetAbout(), "Access tokens") ||
		!strings.Contains(token.GetAbout(), "starts with 0.") {
		t.Fatalf("token field = %v", token)
	}
	for server, want := range map[string]string{"": "us", "https://vault.bitwarden.com/": "us", EUServer: "eu", "https://bw.example.com": "own"} {
		if got := RegionOf(server); got != want {
			t.Fatalf("RegionOf(%q) = %q, want %q", server, got, want)
		}
	}
}

// TestSetupFormSaysTheServerOfTheKeysFile verifies that a BWS_SERVER_URL in the profile's keys file, which bws uses when settings do not
// have a server, reaches the setup form with its region. It also verifies that the US cloud is then chosen by its URL, and that a server
// written in settings wins over the keys file.
func TestSetupFormSaysTheServerOfTheKeysFile(t *testing.T) {
	store, cfg, _ := bitwardenOf(t, "secrets:\n  bitwarden:\n    enabled: true\n    project_id: project-one\n")
	if err := cfg.SaveEnv(bitwardenconfig.ServerURLEnv, EUServer); err != nil {
		t.Fatal(err)
	}
	server := formOf(t, store, cfg, nil)[bitwardenconfig.ServerURL]
	if server.GetValue() != "" || !strings.Contains(server.GetNote(), EUServer) || currentOf(server) != "EU cloud" {
		t.Fatalf("server = %q, note = %q, region = %q; want the keys file's EU server", server.GetValue(), server.GetNote(), currentOf(server))
	}
	if us := server.GetChoices()[0]; us.GetTitle() != "US cloud" || us.GetValue() != USServer {
		t.Fatalf("US cloud = %v, want it chosen by its URL while the keys file has another server", us)
	}
	if err := secrets.Save(cfg, chosen("project-one", "https://bw.example.com")...); err != nil {
		t.Fatal(err)
	}
	server = formOf(t, store, cfg, nil)[bitwardenconfig.ServerURL]
	if server.GetValue() != "https://bw.example.com" || server.GetNote() != "" || currentOf(server) != "Self-hosted" {
		t.Fatalf("server = %q, note = %q, region = %q; want the written self-hosted server", server.GetValue(), server.GetNote(),
			currentOf(server))
	}
}

// TestBitwardenSaysWhatToDo verifies the remedies for a token from another region, for a wrong token, and for a token that cannot see any
// project or cannot see the project in settings. It also verifies the manual download when bws cannot be installed.
func TestBitwardenSaysWhatToDo(t *testing.T) {
	for cause, want := range map[string]string{"region": regionRemedy, "token": tokenRemedy, "": ""} {
		if got := failure(&Refusal{Text: "refused", Cause: cause}).Remedy; got != want {
			t.Fatalf("failure(%q).Remedy = %q, want %q", cause, got, want)
		}
	}
	t.Setenv("BW_TEST_PROJECT", "project-one")
	_, cfg, _ := bitwardenOf(t, referenced)
	if got := listed(cfg, nil, "").Note; got != noProject {
		t.Fatalf("listed(no project).Note = %q, want %q", got, noProject)
	}
	if got := listed(cfg, []Project{{ID: "p", Name: "P"}}, "").Note; got != "" {
		t.Fatalf("listed(one project).Note = %q, want empty", got)
	}
	if got := reach(cfg, nil); got != noProject {
		t.Fatalf("reach(no project) = %q, want %q", got, noProject)
	}
	if got := reach(cfg, []Project{{ID: "project-two"}}); !strings.Contains(got, "${BW_TEST_PROJECT}") {
		t.Fatalf("reach(another project) = %q, want it to name ${BW_TEST_PROJECT}", got)
	}
	if got := reach(cfg, []Project{{ID: "project-one"}, {ID: "project-two"}}); got != "" {
		t.Fatalf("reach(the project) = %q, want empty", got)
	}
	if got := uninstalled(errors.New("the download failed")); !strings.Contains(got.Said(), ManualDownload) ||
		got.Kind != secrets.BinaryMissing {
		t.Fatalf("uninstalled() = %v, want the manual download", got)
	}
	if len(doubts("ops_token")) != 1 || len(doubts("0.a-token")) != 0 {
		t.Fatal("doubts() does not tell a token without 0. from an access token")
	}
}

// withBws makes a stand-in bws the only program on PATH. It accepts any token that ends in good, and lists two projects and the secrets in
// project-one. One of those secrets has a name that no variable can have. It refuses every other token with the errors bws gives: for a
// token from another region, for a token while the network is down, and for a wrong token.
func withBws(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	bin := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo "bws 1.0.0"; exit 0; fi
case "$BWS_ACCESS_TOKEN" in
*good) ;;
0.region) echo 'Error: 400 Bad Request: invalid_client' >&2; exit 1 ;;
0.down) echo 'Error: the network is down' >&2; exit 1 ;;
*) echo 'Error: Invalid token' >&2; exit 1 ;;
esac
if [ "$1" = project ]; then
	echo '[{"id":"project-one","name":"One"},{"id":"project-two","name":"Two"}]'
	exit 0
fi
if [ "$3" = project-one ]; then
	printf '[{"key":"BW_TEST_LOADED","value":"%s"},{"key":"not a name","value":"x"}]' "$BWS_SERVER_URL"
	exit 0
fi
echo 'Error: 404 no such project' >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "bws"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

// asking returns what the store reads for cfg in a check or a setup, with token as the saved access token.
func asking(cfg *config.Config, token string) secrets.Fetch {
	return secrets.Fetch{Config: cfg.Plain(), Env: map[string]string{bitwardenconfig.DefaultTokenEnv: token}, Fresh: true}
}

// TestVerifySaysWhatTheTokenReaches verifies that checking an entered or the saved token says how many projects it sees, what to do when
// the project in settings is not one of them, and a doubt about a token with another shape. It also verifies that a refusal has its kind
// and its remedy.
func TestVerifySaysWhatTheTokenReaches(t *testing.T) {
	withBws(t)
	store, cfg, _ := bitwardenOf(t, "secrets:\n  bitwarden:\n    project_id: project-one\n")
	for _, c := range []struct{ saved, entered string }{{"0.good", ""}, {"0.wrong", "0.good"}} {
		got := store.Verify(t.Context(), asking(cfg, c.saved), c.entered)
		if want := (secrets.Verdict{Note: "The token sees 2 projects."}); !reflect.DeepEqual(got, want) {
			t.Errorf("Verify with %q saved and %q entered = %+v, want %+v", c.saved, c.entered, got, want)
		}
	}
	if got := store.Verify(t.Context(), asking(cfg, ""), "odd-good"); got.Refusal != nil || !slices.Equal(got.Warnings, []string{oddToken}) {
		t.Errorf("Verify with a token in another shape = %+v, want it accepted with a doubt", got)
	}
	for token, want := range map[string]secrets.Refusal{"0.region": {Kind: secrets.AuthFailed, Remedy: regionRemedy},
		"0.wrong": {Kind: secrets.AuthFailed, Remedy: tokenRemedy}, "0.down": {Kind: secrets.Network}} {
		got := store.Verify(t.Context(), asking(cfg, token), "")
		if got.Refusal == nil || got.Refusal.Kind != want.Kind || got.Refusal.Remedy != want.Remedy || got.Refusal.Text == "" || got.Note != "" {
			t.Errorf("Verify(%s) = %+v with %+v, want a refusal of kind %s with the remedy %q", token, got, got.Refusal, want.Kind, want.Remedy)
		}
	}
	if err := cfg.Set(bitwardenconfig.ProjectID, "project-gone"); err != nil {
		t.Fatal(err)
	}
	if got := store.Verify(t.Context(), asking(cfg, "0.good"), ""); got.Refusal != nil || !strings.Contains(got.Remedy, "cannot see project project-gone") {
		t.Errorf("Verify without the project in settings = %+v, want what to do about it", got)
	}
}

// TestVerifyWithoutATokenOrBws verifies that a check without a token or without bws is skipped, says what to do and installs nothing, and
// that an entered token is refused when bws is missing and cannot be installed.
func TestVerifyWithoutATokenOrBws(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	store, cfg, _ := bitwardenOf(t, "")
	if got := store.Verify(t.Context(), asking(cfg, " "), ""); got.Skipped != "No access token is set." || got.Remedy == "" || got.Refusal != nil {
		t.Errorf("Verify without a token = %+v, want it skipped", got)
	}
	if got := store.Verify(t.Context(), asking(cfg, "0.good"), ""); got.Skipped != "The bws program is not installed." ||
		got.Remedy != installHint || got.Refusal != nil {
		t.Errorf("Verify with the saved token and without bws = %+v, want it skipped with how to install bws", got)
	}
	// The store in these tests cannot install any program, so installing bws fails before anything is downloaded.
	if got := store.Verify(t.Context(), asking(cfg, ""), "0.good"); got.Skipped != "" || got.Refusal == nil ||
		got.Refusal.Kind != secrets.BinaryMissing || got.Refusal.Remedy != installHint {
		t.Errorf("Verify with an entered token and without bws = %+v, want a refusal with how to install bws", got)
	}
}

// TestOfferListsWhatTheTokenSees verifies that the setup offers the projects for the entered token or else the saved one, that the project
// in use keeps its written value, that the setup gives the reason when there are no projects because the token is missing or refused, and
// that it refuses the saved server when bws cannot reach it and still offers the regions.
func TestOfferListsWhatTheTokenSees(t *testing.T) {
	withBws(t)
	t.Setenv("BW_TEST_PROJECT", "project-two")
	store, cfg, _ := bitwardenOf(t, "secrets:\n  bitwarden:\n    project_id: ${BW_TEST_PROJECT}\n")
	offered := func(saved string, values map[string]string) map[string]secrets.Offer {
		t.Helper()
		offers, err := store.Offer(t.Context(), asking(cfg, saved), values)
		if err != nil {
			t.Fatal(err)
		}
		return offers
	}
	want := []secrets.Choice{{Value: "project-one", Title: "One", About: "project-one"},
		{Value: "${BW_TEST_PROJECT}", Title: "Two", About: "project-two", Current: true}}
	for _, c := range []struct {
		saved  string
		values map[string]string
	}{{"0.good", nil}, {"0.wrong", map[string]string{secrets.TokenField: " 0.good "}}} {
		if got := offered(c.saved, c.values)[bitwardenconfig.ProjectID]; got.Refusal != nil || !slices.Equal(got.Choices, want) {
			t.Errorf("projects with %q saved and %v entered = %+v, want %+v", c.saved, c.values, got, want)
		}
	}
	if got := offered("", nil)[bitwardenconfig.ProjectID]; got.Note != noToken || got.Refusal != nil || len(got.Choices) != 0 {
		t.Errorf("projects without a token = %+v, want what is needed to list them", got)
	}
	if got := offered("0.wrong", nil)[bitwardenconfig.ProjectID]; got.Refusal == nil || got.Refusal.Remedy != tokenRemedy || len(got.Choices) != 0 {
		t.Errorf("projects for a wrong token = %+v, want the refusal", got)
	}
	if err := cfg.Set(bitwardenconfig.ServerURL, "vault.example.com"); err != nil {
		t.Fatal(err)
	}
	unreachable := offered("0.good", nil)
	server := unreachable[bitwardenconfig.ServerURL]
	if server.Refusal == nil || server.Refusal.Kind != secrets.NotConfigured || server.Refusal.Remedy == "" || len(server.Choices) != 3 ||
		len(unreachable) != 1 {
		t.Errorf("Offer with a saved server without a scheme = %+v, want it refused beside the regions and no project asked for", unreachable)
	}
}

// TestSettleLoadsTheProjectBeforeAnythingIsSaved verifies that a setup needs a token and a project, that it loads the project from the
// chosen server with the entered or the saved token and returns the values to save in their written form, and that a load bws refuses saves
// nothing.
func TestSettleLoadsTheProjectBeforeAnythingIsSaved(t *testing.T) {
	withBws(t)
	t.Setenv("BW_TEST_PROJECT", "project-one")
	store, cfg, path := bitwardenOf(t, "")
	before := file(t, path)
	var keys []string
	for _, ask := range store.Asks() {
		keys = append(keys, ask.Key)
	}
	if !slices.Equal(keys, []string{secrets.TokenField, bitwardenconfig.ServerURL, bitwardenconfig.ProjectID}) {
		t.Errorf("Asks = %v, want the token, the server and the project", keys)
	}
	for what, c := range map[string]struct{ token, project, want string }{
		"no token":   {"", "project-one", needsToken},
		"no project": {"0.good", "", "Select the Bitwarden project to load secrets from."},
	} {
		_, err := store.Settle(t.Context(), asking(cfg, c.token), map[string]string{bitwardenconfig.ProjectID: c.project})
		if unusable, ok := errors.AsType[*secrets.Unusable](err); !ok || unusable.Text != c.want {
			t.Errorf("Settle with %s = %v, want %q", what, err, c.want)
		}
	}
	entered, err := store.Settle(t.Context(), asking(cfg, ""), map[string]string{secrets.TokenField: " odd-good ",
		bitwardenconfig.ProjectID: "${BW_TEST_PROJECT}", bitwardenconfig.ServerURL: EUServer + "/"})
	if err != nil || entered.Refusal != nil || entered.Token != "odd-good" || entered.EnvToken {
		t.Fatalf("Settle with an entered token = %+v, %v, want the token to save", entered, err)
	}
	if want := []secrets.Saved{{Key: bitwardenconfig.ProjectID, Value: "${BW_TEST_PROJECT}"}, {Key: bitwardenconfig.ServerURL, Value: EUServer}}; !slices.Equal(
		entered.Settings, want) {
		t.Errorf("settings to save = %+v, want %+v", entered.Settings, want)
	}
	if !reflect.DeepEqual(entered.Loaded, map[string]string{"BW_TEST_LOADED": EUServer}) {
		t.Errorf("loaded = %v, want the project's secret from the chosen server", entered.Loaded)
	}
	if len(entered.Warnings) != 2 || !strings.Contains(entered.Warnings[0], `"not a name"`) || entered.Warnings[1] != oddToken {
		t.Errorf("warnings = %q, want the skipped secret and the doubt about the token", entered.Warnings)
	}
	saved, err := store.Settle(t.Context(), asking(cfg, "0.good"), map[string]string{bitwardenconfig.ProjectID: "project-one"})
	if err != nil || saved.Refusal != nil || saved.Token != "" || !saved.EnvToken || saved.Settings[1].Value != nil || len(saved.Warnings) != 1 {
		t.Errorf("Settle with the saved token = %+v, %v, want neither a token nor a server to save", saved, err)
	}
	refused, err := store.Settle(t.Context(), asking(cfg, "0.wrong"), map[string]string{bitwardenconfig.ProjectID: "project-one"})
	if err != nil || refused.Refusal == nil || refused.Refusal.Kind != secrets.AuthFailed || refused.Settings != nil {
		t.Errorf("Settle with a wrong token = %+v, %v, want a refusal and nothing to save", refused, err)
	}
	if got := file(t, path); got != before {
		t.Errorf("Settle changed config.yaml:\n%s", got)
	}
}
