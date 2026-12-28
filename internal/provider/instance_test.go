package provider_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath-server/v2/internal/provider/config"
)

type specs struct{}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey, Aliases: []string{"acme-ai"}}}
}

func setup(t *testing.T) (*config.Config, *provider.Provider, *credentials.Credentials) {
	t.Helper()
	cfg := config.New(t.TempDir())
	p := provider.New(cfg)
	p.Register(specs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, p, creds
}

func TestInstancesOfOneKind(t *testing.T) {
	cfg, p, _ := setup(t)
	first, err := p.Add(cfg, "acme-ai", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.Add(cfg, "acme", "", "Acme two", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != "acme" || second.ID != "acme-two" || second.Label() != "Acme two" {
		t.Fatalf("added %q and %q (%q)", first.ID, second.ID, second.Label())
	}
	if err := cfg.Set("providers.acme-two.base_url", "https://other.test"); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Instance(cfg, "acme-two"); got.Spec.BaseURL != "https://other.test" {
		t.Fatalf("base URL of the second is %q", got.Spec.BaseURL)
	}
	// Spec specifies no default model, so Model.Read is empty until set.
	if got, _ := p.Instance(cfg, "acme"); got.Spec.BaseURL != "https://acme.test/v1" || got.Model.Read != "" {
		t.Fatalf("first provider lost defaults: %+v, default model %q", got.Spec, got.Model.Read)
	}
	if err := cfg.Set("providers.acme.default_model", "model-a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Instance(cfg, "acme"); got.Model.Read != "model-a" {
		t.Fatalf("default model = %q", got.Model.Read)
	}
	// Named resolves spec aliases to the first enabled provider, whereas Instance requires exact IDs.
	if got, ok := p.Named(cfg, "acme-ai"); !ok || got.ID != "acme" {
		t.Fatal("alias did not resolve to first provider")
	}
	if _, ok := p.Instance(cfg, "acme-ai"); ok {
		t.Fatal("Instance unexpectedly resolved spec alias")
	}
	if _, ok := cfg.Section("providers.acme-two"); !ok {
		t.Fatal("missing settings section for second provider")
	}
	if _, err := p.Remove(context.Background(), cfg, "acme-two"); err != nil {
		t.Fatal(err)
	}
	if len(p.Instances(cfg)) != 1 {
		t.Fatal("removed provider is still there")
	}
}

func TestAccounts(t *testing.T) {
	cfg, p, creds := setup(t)
	if _, err := p.Add(cfg, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("providers.acme.default_model", "model-a"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_ACME_KEY", "from-env")
	instance, _ := p.Instance(cfg, "acme")
	if route, err := creds.Route(context.Background(), instance, "", nil); err != nil || route.APIKey != "from-env" || route.Model != "model-a" {
		t.Fatalf("without account: %+v %v", route, err)
	}
	work, err := p.Connect(cfg, "acme", "", "Work", "", map[string]any{providerconfig.APIKeyField: "work-key"})
	if err != nil {
		t.Fatal(err)
	}
	home, err := p.Connect(cfg, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "home-key"})
	if err != nil {
		t.Fatal(err)
	}
	if work != "work" || home != "api-key" {
		t.Fatalf("accounts named %q and %q", work, home)
	}
	instance, _ = p.Instance(cfg, "acme")
	if route, _ := creds.Route(context.Background(), instance, "", nil); route.APIKey != "work-key" {
		t.Fatalf("first account not active: %q", route.APIKey)
	}
	if err := p.UseAccount(cfg, "acme", "api-key"); err != nil {
		t.Fatal(err)
	}
	instance, _ = p.Instance(cfg, "acme")
	if route, _ := creds.Route(context.Background(), instance, "", nil); route.APIKey != "home-key" {
		t.Fatalf("switched account gives %q", route.APIKey)
	}
	if _, err := p.RemoveAccount(context.Background(), cfg, "acme", "api-key"); err != nil {
		t.Fatal(err)
	}
	instance, _ = p.Instance(cfg, "acme")
	if instance.Account != "work" {
		t.Fatalf("active account after removal = %q, want work", instance.Account)
	}
}

// ownSpecs declares a kind whose providers each name a server of their own.
type ownSpecs struct{}

func (ownSpecs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "selfhost", DisplayName: "Self-hosted", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey,
		BaseURLEnv: "ICEBATH_TEST_SELFHOST_URL"}}
}

// TestAddRefusesAServerKindWithoutItsAddress verifies that a kind with no address of its own is added only with an address, or while the
// variable that names its address is set, and that the refusal says what to give.
func TestAddRefusesAServerKindWithoutItsAddress(t *testing.T) {
	cfg, p, _ := setup(t)
	p.Register(ownSpecs{})
	t.Setenv("ICEBATH_TEST_SELFHOST_URL", "")
	if _, err := p.Add(cfg, "selfhost", "", "", ""); err == nil || !strings.Contains(err.Error(), "needs the address of its server") {
		t.Fatalf("Add without an address err = %v, want it refused", err)
	}
	if _, err := p.Add(cfg, "selfhost", "", "", "http://127.0.0.1:8080/v1"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_SELFHOST_URL", "http://127.0.0.1:8081/v1")
	if _, err := p.Add(cfg, "selfhost", "second", "", ""); err != nil {
		t.Fatalf("Add with the address variable set: %v", err)
	}
}

// TestAddReusesTheProviderAtTheAddress verifies that adding a kind again at an existing provider's address answers with that
// provider, also when the address uses another name for this computer, and whether or not the kind has its own address. Another port,
// another kind and a separate name add another provider each.
func TestAddReusesTheProviderAtTheAddress(t *testing.T) {
	cfg, p, _ := setup(t)
	p.Register(ownSpecs{})
	for _, kind := range []string{"selfhost", "acme"} {
		first, err := p.Add(cfg, kind, "", "Rack", "http://127.0.0.1:8080/v1")
		if err != nil {
			t.Fatal(err)
		}
		for _, address := range []string{"http://127.0.0.1:8080/v1/", "http://localhost:8080/v1"} {
			if again, err := p.Add(cfg, kind, "", "", address); err != nil || again.ID != first.ID {
				t.Errorf("Add(%s) at %s = %q, %v, want the existing provider %q", kind, address, again.ID, err, first.ID)
			}
		}
		if other, err := p.Add(cfg, kind, "", "", "http://127.0.0.1:8081/v1"); err != nil || other.ID == first.ID {
			t.Errorf("Add(%s) at another port = %q, %v, want another provider", kind, other.ID, err)
		}
		if named, err := p.Add(cfg, kind, kind+"-two", "", "http://127.0.0.1:8080/v1"); err != nil || named.ID != kind+"-two" {
			t.Errorf("Add(%s) under a separate name = %q, %v, want it added", kind, named.ID, err)
		}
	}
}

// TestAddTellsServersApartByTheirAddress verifies which addresses belong to a provider's existing server: any letter case, a trailing
// slash, spaces around it, and every name of this computer with the same port and path, given or implied. Another scheme, port, path or
// host is another server, a separate name always adds a provider, and an empty address never reuses a provider.
func TestAddTellsServersApartByTheirAddress(t *testing.T) {
	for _, c := range []struct {
		written, address string
		same             bool
	}{
		{"http://127.0.0.1:8080/v1", "http://127.0.0.1:8080/v1//", true},
		{"http://127.0.0.1:8080/v1", "  http://127.0.0.1:8080/v1 ", true},
		{"http://127.0.0.1:8080/v1", "HTTP://LocalHost:8080/V1", true},
		{"http://127.0.0.1:8080/v1", "http://LocalHost:8080/V1", true},
		{"http://127.0.0.1:8080/v1", "http://[::1]:8080/v1/", true},
		{"http://localhost:8080/v1", "http://[::1]:8080/v1", true},
		{"http://[::1]:8080/v1", "http://127.0.0.1:8080/v1", true},
		{"http://localhost:8080/v1/", "http://127.0.0.1:8080/v1", true},
		{"http://localhost/v1", "http://127.0.0.1:80/v1", true},
		{"https://gpu.example.test/v1", "https://GPU.example.test/v1/", true},
		{"http://127.0.0.1:8080/v1", "http://localhost:8081/v1", false},
		{"http://127.0.0.1:8080/v1", "http://localhost/v1", false},
		{"http://127.0.0.1:8080/v1", "http://localhost:8080/v2", false},
		{"http://127.0.0.1:8080/v1", "http://localhost:8080", false},
		{"http://127.0.0.1:8080/v1", "https://localhost:8080/v1", false},
		{"http://127.0.0.1:8080/v1?pool=a", "http://localhost:8080/v1?pool=b", false},
		{"http://127.0.0.1:8080/v1", "http://192.168.1.5:8080/v1", false},
		{"https://gpu.example.test/v1", "https://gpu2.example.test/v1", false},
	} {
		for _, kind := range []string{"selfhost", "acme"} {
			cfg, p, _ := setup(t)
			p.Register(ownSpecs{})
			first, err := p.Add(cfg, kind, "", "", c.written)
			if err != nil {
				t.Fatal(err)
			}
			again, err := p.Add(cfg, kind, "", "", c.address)
			if err != nil || (again.ID == first.ID) != c.same {
				t.Errorf("Add of %s at %s beside %s = %q, %v, want the same provider %t", kind, c.address, c.written, again.ID, err, c.same)
			}
			if named, err := p.Add(cfg, kind, "rack", "", c.written); err != nil || named.ID != "rack" {
				t.Errorf("Add of %s at %s as rack = %q, %v, want a provider of that name", kind, c.written, named.ID, err)
			}
		}
	}
	cfg, p, _ := setup(t)
	first, err := p.Add(cfg, "acme", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := p.Add(cfg, "acme", "", "", " "); err != nil || again.ID == first.ID {
		t.Errorf("Add without an address = %q, %v, want another provider than %q", again.ID, err, first.ID)
	}
}

// TestKeptNamesOnlyFilesOfTheKeysFolder verifies that Kept takes a file directly in the keys folder of a profile, and nothing outside it.
func TestKeptNamesOnlyFilesOfTheKeysFolder(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, provider.Keys)
	for path, want := range map[string]bool{
		filepath.Join(keys, "cloud-1.json"):         true,
		filepath.Join(keys, "nested", "cloud.json"): false,
		keys:                                     false,
		filepath.Join(dir, "cloud.json"):         false,
		filepath.Join(keys, "..", "escape.json"): false,
		"cloud.json":                             false,
		filepath.Join(t.TempDir(), provider.Keys, "x"): false,
	} {
		if got := provider.KeptKey(dir, path); got != want {
			t.Errorf("KeptKey(%q) = %v, want %v", path, got, want)
		}
	}
}
