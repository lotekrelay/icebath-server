package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	secretsconfig "github.com/lotekrelay/icebath-server/v2/internal/secrets/config"
	egressv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/egress/v1"
)

// TestSetupKeepsReferences verifies that variable references matching the target value are preserved while new values are flagged for overwrite.
func TestSetupKeepsReferences(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: ironconfig.Key, Title: "Key proxy", Settings: []config.Setting{
		{Key: ironconfig.TunnelPort, Title: "Port", Default: ironconfig.DefaultTunnelPort},
		{Key: ironconfig.Source, Title: "Source", Default: ironconfig.FromEnv},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_PORT", "9191")
	const store = "store_a"
	t.Setenv("ICEBATH_TEST_SOURCE", store)
	if err := cfg.Set(ironconfig.TunnelPort, "${ICEBATH_TEST_PORT}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(ironconfig.Source, "${ICEBATH_TEST_SOURCE}"); err != nil {
		t.Fatal(err)
	}
	if !kept(cfg, ironconfig.TunnelPort, 9191) || !kept(cfg, ironconfig.Source, store) {
		t.Fatal("variable reference matching target value was not preserved")
	}
	if kept(cfg, ironconfig.TunnelPort, 9292) || kept(cfg, ironconfig.Source, ironconfig.FromEnv) {
		t.Fatal("new value was unexpectedly preserved")
	}
	// Verify credentialSource returns the raw written reference.
	if got := credentialSource(cfg); got != "${ICEBATH_TEST_SOURCE}" {
		t.Fatalf("credentialSource(cfg) = %q, want ${ICEBATH_TEST_SOURCE}", got)
	}
}

// vault is a secret store with one provider key. It says what it lacks and what it loads.
type vault struct {
	lacks string
	holds map[string]string
}

func (v *vault) Sources() []secrets.Source { return []secrets.Source{v} }

func (v *vault) Spec() secrets.Spec {
	return secrets.Spec{Name: "vault_a", Label: "Vault A", Short: "Vault A", Shape: secrets.Bulk}
}

func (v *vault) Fetch(context.Context, secrets.Fetch) secrets.Result {
	return secrets.Result{Secrets: v.holds}
}

func (v *vault) Needs(context.Context, secrets.Fetch) (string, string) { return "Needs setup", v.lacks }

// TestTheKeysComeFromTheStoreTheTurnNames verifies that a turn asked for the keys from a secret store loads their names from that store.
// The turn says in plain words what is wrong with a store the profile does not have, one that is off, one that is not set up and an empty
// one. A turn without a source uses the source in the settings.
func TestTheKeysComeFromTheStoreTheTurnNames(t *testing.T) {
	held := &vault{holds: map[string]string{"PROVIDER_KEY": "sk-a"}}
	s, cfg := keyProxy(t, held)
	at := &turn{service: s, ctx: t.Context(), cfg: cfg, tell: func(*egressv1.TurnEvent) error { return nil }}
	refused := func(source, want string) {
		t.Helper()
		if names, _, why := at.storeNames(source); names != nil || !strings.Contains(strings.Join(why, " "), want) {
			t.Errorf("storeNames(%s) = %v, %q, want a refusal saying %q", source, names, why, want)
		}
	}
	refused("vault_b", "no secret store named vault_b")
	refused("vault_a", "Vault A, but it is turned off")
	if err := cfg.Set(secretsconfig.Of("vault_a", secretsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	held.lacks = "No vault is chosen."
	refused("vault_a", "No vault is chosen.")
	held.lacks = ""
	if names, label, why := at.storeNames("vault_a"); !slices.Equal(names, []string{"PROVIDER_KEY"}) || label != "Vault A" || why != nil {
		t.Errorf("storeNames(vault_a) = %v, %q, %q, want only PROVIDER_KEY", names, label, why)
	}
	held.holds = nil
	refused("vault_a", "empty list of secrets")
	if got := at.source(&egressv1.TurnRequest{}); got != ironconfig.FromEnv {
		t.Errorf("source for a turn that leaves it out = %q, want %q", got, ironconfig.FromEnv)
	}
	if err := cfg.Set(ironconfig.Source, "vault_a"); err != nil {
		t.Fatal(err)
	}
	if got := at.source(&egressv1.TurnRequest{}); got != "vault_a" {
		t.Errorf("source for a turn that leaves it out = %q, want the one in the settings", got)
	}
	unknown := s.turn(t.Context(), cfg, &egressv1.TurnRequest{On: true, Again: true, CredentialSource: "vault_b"},
		func(*egressv1.TurnEvent) error { return nil })
	if unknown.ended.GetOk() || !strings.Contains(unknown.ended.GetNote(), "no secret store named vault_b") {
		t.Errorf("a turn to an unknown store ended with %v, want it refused by name", unknown.ended)
	}
}
