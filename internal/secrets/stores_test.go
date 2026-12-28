package secrets

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	secretsconfig "github.com/lotekrelay/icebath-server/v2/internal/secrets/config"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
)

// keeper is a test mapped store using keeper:// references.
type keeper struct{}

func (keeper) Spec() Spec {
	return Spec{Name: "keeper", Label: "Keeper", Short: "Keeper", Shape: Mapped, Scheme: "keeper", Example: "keeper://vault/key",
		TokenSetting: "token_env", TokenEnv: "KEEPER_TOKEN", Hints: map[Failure]string{AuthFailed: "Put a new token in {token_env}."}}
}

func (keeper) Fetch(context.Context, Fetch) Result { return Result{Secrets: map[string]string{}} }

// keeperSection defines config settings for the test keeper store.
var keeperSection = config.Section{Key: secretsconfig.Section("keeper"), Parent: secretsconfig.Key, Title: "Keeper",
	Settings: []config.Setting{
		{Key: secretsconfig.Of("keeper", secretsconfig.Enabled), Title: "Load", Default: false},
		{Key: secretsconfig.Of("keeper", "token_env"), Title: "Token", Default: "KEEPER_TOKEN"},
		{Key: secretsconfig.Of("keeper", secretsconfig.Env), Title: "Variables", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Reference", Default: ""}}}},
	}}

// stores creates a test Secrets host with keeper and the stores in more, and config populated with text.
func stores(t *testing.T, text string, more ...Source) (*Secrets, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	h := New(cfg)
	cfg.Register(config.Sections{keeperSection})
	h.Register(Sources{keeper{}})
	if len(more) > 0 {
		cfg.Register(config.Sections{chestSection})
		h.Register(Sources(more))
	}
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
	return h, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// keeping contains sample keeper store YAML with references and comments.
const keeping = "secrets:\n  sources:\n    # asked first\n    - keeper\n  keeper:\n    enabled: true\n" +
	"    token_env: ${KEEPER_TOKEN_NAME}\n    env:\n      # the first\n      API_KEY: keeper://${KEEPER_VAULT}/api\n" +
	"      OTHER: keeper://plain/other\n"

func TestStoresAreShownAsWritten(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	t.Setenv("REAL_TOKEN", "a-token-never-shown")
	h, cfg, _ := stores(t, keeping)
	spec := keeper{}.Spec()
	// Fetch helpers expand ${NAME} variables, while display helpers preserve written syntax.
	if got := h.Bindings(cfg, "keeper"); !reflect.DeepEqual(got, map[string]string{"API_KEY": "keeper://prod/api",
		"OTHER": "keeper://plain/other"}) {
		t.Fatalf("got bindings %v", got)
	}
	if got := h.WrittenBindings(cfg, "keeper"); !reflect.DeepEqual(got, map[string]string{"API_KEY": "keeper://${KEEPER_VAULT}/api",
		"OTHER": "keeper://plain/other"}) {
		t.Fatalf("got written bindings %v", got)
	}
	if got := h.TokenEnv(cfg, spec); got != "REAL_TOKEN" {
		t.Fatalf("got token env %s", got)
	}
	if got := h.WrittenTokenEnv(cfg, spec); got != "${KEEPER_TOKEN_NAME}" {
		t.Fatalf("got written token env %s", got)
	}
	// State exposes the unexpanded token env name while checking whether the expanded env var is set.
	state := h.State(context.Background(), cfg, keeper{})
	if state.TokenEnv != "${KEEPER_TOKEN_NAME}" || !state.TokenSet || !state.On || state.Fills != 2 {
		t.Fatalf("got state %+v", state)
	}
	// Remedy hints preserve the unexpanded token env syntax.
	if got := h.Remedy(cfg, spec, AuthFailed); got != "Put a new token in ${KEEPER_TOKEN_NAME}." {
		t.Fatalf("got remedy %q", got)
	}
}

func TestUnknownStoresAreLoggedAsWritten(t *testing.T) {
	t.Setenv("KEEPER_GONE", "gone")
	h, cfg, _ := stores(t, "secrets:\n  sources:\n    - keeper\n    - ${KEEPER_GONE}\n")
	var logged bytes.Buffer
	before := log.Logger
	log.Logger = zerolog.New(&logged).Level(zerolog.InfoLevel)
	defer func() { log.Logger = before }()
	if got := h.Ordered(cfg); len(got) != 1 || got[0].Spec().Name != "keeper" {
		t.Fatalf("got ordered stores %v", got)
	}
	if !strings.Contains(logged.String(), "${KEEPER_GONE}") || strings.Contains(logged.String(), "unknown source: gone") {
		t.Fatalf("got unknown store log %s", logged.String())
	}
}

func TestBindKeepsWhatIsWritten(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// Re-binding the exact written reference leaves the file untouched.
	if err := h.Bind(cfg, "keeper", "API_KEY", "keeper://${KEEPER_VAULT}/api"); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("unexpected file change:\n%s", got)
	}
	// Updating one reference modifies only that entry while keeping written syntax.
	if err := h.Bind(cfg, "keeper", "OTHER", "keeper://${KEEPER_VAULT}/other"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "OTHER: keeper://plain/other", "OTHER: keeper://${KEEPER_VAULT}/other", 1)
	if got := file(t, path); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	// Bind validates the expanded reference while reporting errors with the written text.
	t.Setenv("KEEPER_WHOLE", "keeper://vault/whole")
	if err := h.Bind(cfg, "keeper", "WHOLE", "${KEEPER_WHOLE}"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("secrets.keeper.env.WHOLE"); got != "${KEEPER_WHOLE}" {
		t.Fatalf("got stored reference %v", got)
	}
	err := h.Bind(cfg, "keeper", "UNSET", "${KEEPER_UNSET_REFERENCE}")
	if err == nil || !strings.Contains(err.Error(), `"${KEEPER_UNSET_REFERENCE}"`) {
		t.Fatalf("expected error quoting written reference, got %v", err)
	}
}

func TestRenameKeepsTheVariable(t *testing.T) {
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// Renaming a variable invalidates cached store values for the next read.
	h.Export(cfg, "keeper", map[string]string{"API_KEY": "a-value"})
	if err := cfg.Rename("secrets.keeper.env.API_KEY", "NEW_KEY"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      API_KEY:", "      NEW_KEY:", 1); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	h.mu.Lock()
	kept := h.scopes[cfg.Profile()]
	h.mu.Unlock()
	if kept == nil || !kept.stale.Load() {
		t.Fatal("cached store values were not marked stale after rename")
	}
	// Reject invalid names, collisions, and non-variable keys.
	for _, rename := range [][2]string{{"secrets.keeper.env.NEW_KEY", "1BAD"}, {"secrets.keeper.env.NEW_KEY", "OTHER"},
		{"secrets.keeper.token_env", "other_env"}, {"secrets.keeper", "elsewhere"}, {"secrets.sources", "order"}} {
		if err := cfg.Rename(rename[0], rename[1]); err == nil {
			t.Fatalf("expected error renaming %s to %s", rename[0], rename[1])
		}
	}
	if got, want := file(t, path), strings.Replace(before, "      API_KEY:", "      NEW_KEY:", 1); got != want {
		t.Fatalf("rejected rename modified file:\n%s", got)
	}
}

func TestRenameAndFixInOneSave(t *testing.T) {
	_, cfg, path := stores(t, keeping+"      BROKEN: ${KEEPER_NOT_SET}\n")
	before := file(t, path)
	// Allow renaming a variable with an unresolved reference and fixing its reference in a subsequent write.
	if err := cfg.Rename("secrets.keeper.env.BROKEN", "FIXED"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change("secrets.keeper.env.FIXED", "keeper://vault/fixed"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "      BROKEN: ${KEEPER_NOT_SET}\n", "      FIXED: keeper://vault/fixed\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
}

func TestRenameThroughTheSettings(t *testing.T) {
	_, cfg, path := stores(t, keeping+"      BROKEN: ${KEEPER_NOT_SET}\n")
	before := file(t, path)
	_, setting, ok := cfg.Setting(secretsconfig.Of("keeper", secretsconfig.Env))
	if !ok {
		t.Fatal("store env setting not registered")
	}
	// Sending the binding table with one key renamed edits that entry in place even if its reference is unset.
	listed, _ := cfg.Listed(setting).(map[string]any)
	listed["RENAMED"] = listed["BROKEN"]
	delete(listed, "BROKEN")
	if err := cfg.Plan(setting, "", setting.Key, listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      BROKEN:", "      RENAMED:", 1); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	// New references are validated as expanded, both in tables and as individual keys.
	listed["NEW"] = "${KEEPER_OTHER_NOT_SET}"
	if err := cfg.Refused(setting.Key, listed); err == nil {
		t.Fatal("expected rejection of invalid new reference")
	}
}

func TestChecksJudgeReferencesAsTheyRead(t *testing.T) {
	_, cfg, _ := stores(t, keeping)
	t.Setenv("KEEPER_REFERENCE", "keeper://vault/key")
	t.Setenv("KEEPER_NAME", "GOOD_NAME")
	t.Setenv("KEEPER_BAD_NAME", "not a name")
	for _, write := range []struct {
		key   string
		value any
		ok    bool
	}{
		{"secrets.keeper.env.FROM_VARIABLE", "${KEEPER_REFERENCE}", true},
		{"secrets.keeper.env.UNSET", "${KEEPER_NOT_SET}", false},
		{"secrets.keeper.env.ELSEWHERE", "op://vault/key", false},
		{"secrets.keeper.token_env", "${KEEPER_NAME}", true},
		{"secrets.keeper.token_env", "${KEEPER_BAD_NAME}", false},
		// Validate nested store tables recursively.
		{"secrets.keeper", map[string]any{"env": map[string]any{"PLAIN": "plain"}}, false},
		{"secrets", map[string]any{"keeper": map[string]any{"token_env": "${KEEPER_BAD_NAME}"}}, false},
		{"secrets", map[string]any{"keeper": map[string]any{"env": map[string]any{"GOOD": "keeper://a/b"}}}, true},
	} {
		if err := cfg.Refused(write.key, write.value); (err == nil) != write.ok {
			t.Fatalf("%s=%v returned unexpected error %v", write.key, write.value, err)
		}
	}
}

func TestSaveWritesWhatChanged(t *testing.T) {
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// Unchanged written values and nil removals for absent keys leave the file untouched.
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: true},
		Saved{Key: "secrets.keeper.token_env", Value: "${KEEPER_TOKEN_NAME}"}, Saved{Key: "secrets.preserve_existing", Value: nil}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("unexpected file change:\n%s", got)
	}
	// Valid changes update only the changed key, and invalid saves abort atomically.
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: true},
		Saved{Key: "secrets.keeper.token_env", Value: "OTHER_TOKEN"}); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "token_env: ${KEEPER_TOKEN_NAME}", "token_env: OTHER_TOKEN", 1)
	if got := file(t, path); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: false},
		Saved{Key: "secrets.keeper.token_env", Value: "not a name"}); err == nil {
		t.Fatal("expected error for invalid token_env")
	}
	if got := file(t, path); got != want {
		t.Fatalf("rejected save modified file:\n%s", got)
	}
	// Reordering with the existing order is a no-op.
	if err := h.Reorder(cfg, []string{"keeper"}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != want {
		t.Fatalf("unexpected file change after no-op reorder:\n%s", got)
	}
}

// Verify that CredentialEnv returns the expanded credential variable name for each store.
func TestCredentialEnvExcludesStoreCredentials(t *testing.T) {
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	h, cfg, _ := stores(t, keeping)
	if got := h.CredentialEnv(cfg); !reflect.DeepEqual(got, []string{"REAL_TOKEN"}) {
		t.Fatalf("got credentials %q, want [REAL_TOKEN]", got)
	}
	h, cfg, _ = stores(t, "")
	if got := h.CredentialEnv(cfg); !reflect.DeepEqual(got, []string{"KEEPER_TOKEN"}) {
		t.Fatalf("got credentials %q, want [KEEPER_TOKEN]", got)
	}
}

// TestActionOfSaysEveryAction verifies that each of the nine actions a load judges or applies has its typed value and its words, and that
// anything else is unspecified.
func TestActionOfSaysEveryAction(t *testing.T) {
	for judged, want := range map[string]secretsv1.Action{
		"export":         secretsv1.Action_ACTION_EXPORT,
		"override":       secretsv1.Action_ACTION_OVERRIDE,
		"exported":       secretsv1.Action_ACTION_EXPORTED,
		"overrode":       secretsv1.Action_ACTION_OVERRODE,
		"skip_set":       secretsv1.Action_ACTION_SKIP_SET,
		"skip_token":     secretsv1.Action_ACTION_SKIP_TOKEN,
		"skip_protected": secretsv1.Action_ACTION_SKIP_PROTECTED,
		"skip_invalid":   secretsv1.Action_ACTION_SKIP_INVALID,
		"unresolved":     secretsv1.Action_ACTION_UNRESOLVED,
	} {
		got, said := ActionOf(judged)
		if got != want || said == "" || said == "Unchanged" {
			t.Fatalf("ActionOf(%q) = %v, %q; want %v with its words", judged, got, said, want)
		}
	}
	if got, said := ActionOf("something else"); got != secretsv1.Action_ACTION_UNSPECIFIED || said != "Unchanged" {
		t.Fatalf("ActionOf(unknown) = %v, %q", got, said)
	}
	h, cfg, _ := stores(t, keeping)
	judge := h.Judge(cfg.Plain(), keeper{}.Spec(), map[string]string{"KEEPER_SET": "set before"})
	for name, want := range map[string]secretsv1.Action{"KEEPER_NEW": secretsv1.Action_ACTION_EXPORT,
		"KEEPER_SET": secretsv1.Action_ACTION_SKIP_SET, "1BAD": secretsv1.Action_ACTION_SKIP_INVALID} {
		if got, _ := ActionOf(judge(name)); got != want {
			t.Fatalf("ActionOf(Judge(%s)) = %v, want %v", name, got, want)
		}
	}
}

// TestRenameKeepsTheReferenceAsWritten verifies that renaming a mapped variable keeps its reference as written, leaves the other
// mappings alone, and refuses an invalid name, a name the store maps, a variable it does not map and a bulk store.
func TestRenameKeepsTheReferenceAsWritten(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	h, cfg, _ := stores(t, keeping)
	for to, ok := range map[string]bool{"OTHER": false, "1BAD": false, "two words": false} {
		if err := h.Rename(cfg, "keeper", "API_KEY", to); (err == nil) != ok {
			t.Fatalf("Rename(API_KEY, %q) = %v, want accepted=%t", to, err, ok)
		}
	}
	if err := h.Rename(cfg, "keeper", "API_KEY", "API_KEY"); err != nil {
		t.Fatalf("Rename to its own name = %v, want nothing to do", err)
	}
	if err := h.Rename(cfg, "keeper", "MISSING", "OPENAI_API_KEY"); err == nil {
		t.Fatal("Rename of a variable the store does not map was not refused")
	}
	if err := h.Rename(cfg, "keeper", "API_KEY", "OPENAI_API_KEY"); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"OPENAI_API_KEY": "keeper://${KEEPER_VAULT}/api", "OTHER": "keeper://plain/other"}
	if got := h.WrittenBindings(cfg, "keeper"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got bindings %v, want %v", got, want)
	}
}

// TestAddRefusesAVariableTheStoreMaps verifies that adding a variable never replaces a mapping, while Bind changes one.
func TestAddRefusesAVariableTheStoreMaps(t *testing.T) {
	h, cfg, _ := stores(t, keeping)
	if err := h.Add(cfg, "keeper", "OTHER", "keeper://plain/replaced"); err == nil || !strings.Contains(err.Error(), "already maps OTHER") {
		t.Fatalf("Add(OTHER) = %v, want a refusal", err)
	}
	if err := h.Add(cfg, "keeper", "NEW_KEY", "keeper://plain/new"); err != nil {
		t.Fatal(err)
	}
	if err := h.Bind(cfg, "keeper", "OTHER", "keeper://plain/replaced"); err != nil {
		t.Fatal(err)
	}
	if got := h.WrittenBindings(cfg, "keeper"); got["OTHER"] != "keeper://plain/replaced" || got["NEW_KEY"] != "keeper://plain/new" {
		t.Fatalf("got bindings %v", got)
	}
}

// TestAsWrittenSaysReferencesAsWritten verifies that a fact gives a setting written as a ${NAME} reference as written, and any other
// setting as the store says it.
func TestAsWrittenSaysReferencesAsWritten(t *testing.T) {
	t.Setenv("KEEPER_ON", "true")
	_, cfg, _ := stores(t, "secrets:\n  keeper:\n    enabled: ${KEEPER_ON}\n    token_env: KEEPER_TOKEN\n")
	if got := AsWritten(cfg, "secrets.keeper.enabled", "On"); got != "${KEEPER_ON}" {
		t.Fatalf("AsWritten(enabled) = %q, want ${KEEPER_ON}", got)
	}
	if got := AsWritten(cfg, "secrets.keeper.token_env", "KEEPER_TOKEN"); got != "KEEPER_TOKEN" {
		t.Fatalf("AsWritten(token_env) = %q, want the value as shown", got)
	}
	if got := AsWritten(cfg, "secrets.keeper.missing", "Off"); got != "Off" {
		t.Fatalf("AsWritten(missing) = %q, want the value as shown", got)
	}
}

// chest is a test bulk store set up with a token, the variable it is read from, a folder and a pin. It answers settled when it checks a
// setup, and records the values it checked and the folders it was told to clear.
type chest struct {
	settled Settled
	given   map[string]string
	cleared []string
}

func (*chest) Spec() Spec {
	return Spec{Name: "chest", Label: "Chest", Short: "Chest", Shape: Bulk, TokenSetting: "token_env", TokenEnv: "CHEST_TOKEN",
		TokenHelp: "The token is written inside the lid."}
}

func (*chest) Fetch(context.Context, Fetch) Result {
	return Result{Secrets: map[string]string{"CHEST_LOADED_VALUE": "a"}, Warnings: []string{"A load warning."}}
}

func (*chest) Asks() []Ask {
	return []Ask{{Key: TokenField, Title: "Chest token", Need: true}, {Key: chestTokenEnv},
		{Key: chestFolder, Title: "Lid", About: "Where the lid opens."}, {Key: chestPin}}
}

func (*chest) Offer(_ context.Context, f Fetch, values map[string]string) (map[string]Offer, error) {
	if Chosen(f.Config, values, chestFolder) == "nowhere" {
		return nil, &Unusable{Text: "There is no such folder."}
	}
	return map[string]Offer{chestFolder: {Choices: []Choice{{Value: "/srv/chest", Title: "The chest"}}, Note: "Listed."}}, nil
}

func (c *chest) Settle(_ context.Context, _ Fetch, values map[string]string) (Settled, error) {
	c.given = values
	return c.settled, nil
}

func (*chest) Pickers() []config.Picker { return []config.Picker{{Kind: "chest-folder"}} }

func (c *chest) Clear(dir string) { c.cleared = append(c.cleared, dir) }

// Keys for the settings in chest's setup.
var (
	chestTokenEnv = secretsconfig.Of("chest", "token_env")
	chestFolder   = secretsconfig.Of("chest", "folder")
	chestPin      = secretsconfig.Of("chest", "pin")
)

// chestSection defines config settings for the test chest store.
var chestSection = config.Section{Key: secretsconfig.Section("chest"), Parent: secretsconfig.Key, Title: "Chest",
	Settings: []config.Setting{
		{Key: secretsconfig.Of("chest", secretsconfig.Enabled), Title: "Load", Default: false},
		{Key: chestTokenEnv, Title: "Token variable", About: "Variable the token is read from.", Default: "CHEST_TOKEN", Advanced: true},
		{Key: chestFolder, Title: "Folder", About: "Folder for the chest.", Default: ""},
		{Key: chestPin, Title: "Pin", Default: "", Secret: true},
	}}

// TestFormSaysWhatAStoreIsSetUpWith verifies that a form has every field in the store's order. Each field comes with its own words or
// otherwise its setting's words, with the given value or otherwise the saved value as written, with a mark that says it has a value, and
// with the store's offer for it. A token and a secret setting never show their value.
func TestFormSaysWhatAStoreIsSetUpWith(t *testing.T) {
	t.Setenv("CHEST_TOKEN", "")
	t.Setenv("CHEST_ELSEWHERE", "a-token-never-shown")
	t.Setenv("CHEST_FOLDER", "/srv/old")
	h, cfg, path := stores(t, "secrets:\n  chest:\n    folder: ${CHEST_FOLDER}\n    pin: a-pin-never-shown\n", &chest{})
	before := file(t, path)
	form := func(values map[string]string) []Field {
		t.Helper()
		fields, err := h.Form(t.Context(), cfg, "chest", values)
		if err != nil || len(fields) != 4 {
			t.Fatalf("Form(%v) = %+v, %v, want the store's four fields", values, fields, err)
		}
		return fields
	}
	saved := form(nil)
	if token := saved[0]; token.Key != TokenField || token.Title != "Chest token" || token.About != "The token is written inside the lid." ||
		!token.Need || !token.Secret || token.Set || token.Value != "" {
		t.Errorf("token field = %+v, want a needed secret without a value, with the store's words", token)
	}
	if variable := saved[1]; variable.Key != chestTokenEnv || variable.Title != "Token variable" ||
		variable.About != "Variable the token is read from." || !variable.Advanced || variable.Need {
		t.Errorf("variable field = %+v, want its setting's words", variable)
	}
	if folder := saved[2]; folder.Title != "Lid" || folder.About != "Where the lid opens." || folder.Value != "${CHEST_FOLDER}" ||
		!folder.Set || folder.Note != "Listed." || len(folder.Choices) != 1 || folder.Choices[0].Value != "/srv/chest" {
		t.Errorf("folder field = %+v, want the saved value as written and what the store offers", folder)
	}
	if pin := saved[3]; !pin.Secret || !pin.Set || pin.Value != "" {
		t.Errorf("pin field = %+v, want it set and never shown", pin)
	}
	given := form(map[string]string{TokenField: "a-new-token", chestFolder: " /srv/new ", chestPin: ""})
	if !given[0].Set || given[0].Value != "" || given[2].Value != "/srv/new" || given[3].Set {
		t.Errorf("Form with values = %+v, want the new token set but not shown, the folder given and the pin cleared", given)
	}
	if elsewhere := form(map[string]string{chestTokenEnv: "CHEST_ELSEWHERE"}); !elsewhere[0].Set {
		t.Error("the token is not found in the variable the form names")
	}
	if got := file(t, path); got != before {
		t.Errorf("the form changed config.yaml:\n%s", got)
	}
}

// TestFormRefusesAValueAStoreCannotUse verifies that Form returns *Unusable for a value that no field takes, for a value that its setting
// refuses and for a value that the store refuses, and that it accepts a saved value that is sent back unchanged. A store that only needs
// turning on has no fields and refuses every value. An unknown store is refused with the names of the known stores.
func TestFormRefusesAValueAStoreCannotUse(t *testing.T) {
	h, cfg, _ := stores(t, "secrets:\n  chest:\n    token_env: ${CHEST_UNSET_NAME}\n", &chest{})
	for _, c := range []struct {
		store, key, value, want string
	}{
		{"chest", "colour", "red", "Chest is not set up with colour. It takes " + TokenField + ", " + chestTokenEnv + ","},
		{"chest", chestTokenEnv, "not a name", "is not a valid variable name"},
		{"chest", chestFolder, "nowhere", "There is no such folder."},
		{"keeper", "colour", "red", "Keeper is not set up with colour. It takes nothing."},
	} {
		fields, err := h.Form(t.Context(), cfg, c.store, map[string]string{c.key: c.value})
		if unusable, ok := errors.AsType[*Unusable](err); !ok || !strings.Contains(unusable.Text, c.want) || fields != nil {
			t.Errorf("Form(%s) with %s=%s = %+v, %v, want it refused with %q", c.store, c.key, c.value, fields, err, c.want)
		}
	}
	if _, err := h.Form(t.Context(), cfg, "chest", map[string]string{chestTokenEnv: "${CHEST_UNSET_NAME}"}); err != nil {
		t.Errorf("Form with a value sent back as it is written = %v, want it taken", err)
	}
	if fields, err := h.Form(t.Context(), cfg, "keeper", nil); err != nil || len(fields) != 0 {
		t.Errorf("Form(keeper) = %+v, %v, want an empty form", fields, err)
	}
	if source, err := h.Known(cfg, "chest"); err != nil || source.Spec().Name != "chest" {
		t.Errorf("Known(chest) = %v, %v", source, err)
	}
	for _, ask := range []func() error{
		func() error { _, err := h.Known(cfg, "drawer"); return err },
		func() error { _, err := h.Form(t.Context(), cfg, "drawer", nil); return err },
		func() error { _, err := h.SetUp(t.Context(), cfg, "drawer", nil); return err },
	} {
		if err := ask(); err == nil || !strings.Contains(err.Error(), "named drawer") || !strings.Contains(err.Error(), "keeper") ||
			!strings.Contains(err.Error(), "chest") {
			t.Errorf("an unknown store = %v, want it refused with the names of the stores", err)
		}
	}
}

// TestSetUpSavesNothingItHasToRefuse verifies that a setup saves neither the token nor a setting and leaves the store off when the store
// refuses it, or when a setting does not take the value the store settled on. A store that does not need setup says how to turn it on.
func TestSetUpSavesNothingItHasToRefuse(t *testing.T) {
	c := &chest{}
	h, cfg, path := stores(t, "", c)
	before := file(t, path)
	untouched := func(when string) {
		t.Helper()
		if got := file(t, path); got != before || cfg.Dotenv()["CHEST_TOKEN"] != "" || h.Enabled(cfg, "chest") || len(c.cleared) != 0 {
			t.Errorf("%s saved something:\n%s\n%v", when, got, cfg.Dotenv())
		}
	}
	values := map[string]string{TokenField: "a-chest-token"}
	c.settled = Settled{Refusal: &Refusal{Text: "The lid is stuck.", Kind: AuthFailed}, Token: "a-chest-token"}
	if done, err := h.SetUp(t.Context(), cfg, "chest", values); err != nil || done.Refusal != c.settled.Refusal || done.SavedToken {
		t.Errorf("SetUp with a store that refuses = %+v, %v, want the refusal", done, err)
	}
	if c.given[TokenField] != "a-chest-token" {
		t.Errorf("the store checked %v, want the values given", c.given)
	}
	untouched("a setup the store refused")
	c.settled = Settled{Token: "a-chest-token", Settings: []Saved{{Key: chestFolder, Value: "/srv/chest"}, {Key: chestTokenEnv, Value: "not a name"}}}
	if done, err := h.SetUp(t.Context(), cfg, "chest", values); err == nil || done.SavedToken {
		t.Errorf("SetUp with a setting that refuses its value = %+v, %v, want it refused", done, err)
	}
	untouched("a setup with a refused setting")
	c.given = nil
	if _, err := h.SetUp(t.Context(), cfg, "chest", map[string]string{"colour": "red"}); err == nil || c.given != nil {
		t.Errorf("SetUp with an unknown field = %v after checking %v, want it refused before the store checks it", err, c.given)
	}
	if _, err := h.SetUp(t.Context(), cfg, "keeper", nil); err == nil || !strings.Contains(err.Error(), "/secrets on keeper") {
		t.Errorf("SetUp on a store that does not need it = %v, want how to turn it on", err)
	}
}

// TestSetUpSavesWhatTheStoreSettledOn verifies that a setup saves the token as the variable the store names, each setting as written, turns
// the store on, drops what the store kept for the old token and says what the load gives each variable. A later setup that keeps the
// saved token does not save another token.
func TestSetUpSavesWhatTheStoreSettledOn(t *testing.T) {
	t.Setenv("CHEST_TOKEN_NAME", "CHEST_NAMED_TOKEN")
	t.Setenv("CHEST_LOADED_VALUE", "")
	c := &chest{settled: Settled{Token: "a-chest-token", TokenEnv: "${CHEST_TOKEN_NAME}", Identity: "a chest", Warnings: []string{"A doubt."},
		Settings: []Saved{{Key: chestTokenEnv, Value: "${CHEST_TOKEN_NAME}"}, {Key: chestFolder, Value: "/srv/chest"}}}}
	h, cfg, path := stores(t, "", c)
	// The stores load once the host serves, and a setup says what that load does.
	h.Serve(nil)
	done, err := h.SetUp(t.Context(), cfg, "chest", map[string]string{TokenField: "a-chest-token"})
	if err != nil || done.Refusal != nil || !done.SavedToken || done.EnvToken || done.Identity != "a chest" {
		t.Fatalf("SetUp = %+v, %v, want it done with the token saved", done, err)
	}
	if !slices.Equal(done.Outcomes, []Outcome{{Name: "CHEST_LOADED_VALUE", Action: "export"}}) ||
		!slices.Equal(done.Warnings, []string{"A doubt.", "A load warning."}) {
		t.Errorf("SetUp = %+v, want what the load does and both warnings", done)
	}
	if got := file(t, path); !h.Enabled(cfg, "chest") || !strings.Contains(got, "${CHEST_TOKEN_NAME}") || !strings.Contains(got, "/srv/chest") {
		t.Errorf("config.yaml after the setup =\n%s\nwant the store on and its settings as written", got)
	}
	if dotenv := cfg.Dotenv(); dotenv["CHEST_NAMED_TOKEN"] != "a-chest-token" || dotenv["CHEST_TOKEN"] != "" {
		t.Errorf("keys file after the setup = %v, want the token in the variable the store names", dotenv)
	}
	if !slices.Equal(c.cleared, []string{cfg.ProfileDir("default")}) {
		t.Errorf("the store cleared %v, want the profile folder once", c.cleared)
	}
	c.settled = Settled{EnvToken: true, Settings: []Saved{{Key: chestFolder}}, Loaded: map[string]string{"1BAD": "b"}}
	done, err = h.SetUp(t.Context(), cfg, "chest", map[string]string{chestFolder: ""})
	if err != nil || done.SavedToken || !done.EnvToken || !slices.Equal(done.Outcomes, []Outcome{{Name: "1BAD", Action: "skip_invalid"}}) {
		t.Errorf("SetUp with the saved token = %+v, %v, want what the check loaded and no new token", done, err)
	}
	if len(c.cleared) != 1 || cfg.Stored(chestFolder) != nil || cfg.Dotenv()["CHEST_NAMED_TOKEN"] != "a-chest-token" {
		t.Errorf("after it the store cleared %v, the folder is %v and the keys file holds %v, want only the folder cleared", c.cleared,
			cfg.Stored(chestFolder), cfg.Dotenv())
	}
}

// TestPickersComeFromTheStoresThatOwnSome verifies that the pickers from every store that owns some are listed and that the other stores
// add nothing.
func TestPickersComeFromTheStoresThatOwnSome(t *testing.T) {
	h, _, _ := stores(t, "", &chest{})
	if pickers := h.Pickers(); len(pickers) != 1 || pickers[0].Kind != "chest-folder" {
		t.Errorf("Pickers = %+v, want only the chest's picker", pickers)
	}
	h, _, _ = stores(t, "")
	if pickers := h.Pickers(); len(pickers) != 0 {
		t.Errorf("Pickers without a store that owns some = %+v, want an empty list", pickers)
	}
}
