package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	configserver "github.com/lotekrelay/icebath-server/v2/internal/config/server"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/proxy"
	proxyconfig "github.com/lotekrelay/icebath-server/v2/internal/proxy/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// TestSharingTheSignInIsGuarded verifies that the proxy's settings declare turning it off free and turning it on and choosing its upstream
// or its address not, and that each of them reaches the whole server, so a connection held to one profile cannot change it.
func TestSharingTheSignInIsGuarded(t *testing.T) {
	cfg := config.New(t.TempDir())
	proxyconfig.Register(cfg, func() []config.Option { return nil })
	for key, value := range map[string]any{proxyconfig.Enabled: true, proxyconfig.Upstream: "auto", proxyconfig.Address: "0.0.0.0:8653"} {
		_, setting, ok := cfg.Setting(key)
		if !ok || !setting.Wide || cfg.Frees(setting, value) {
			t.Errorf("%s: found %v, wide %v, change to %v free %v, want it wide and held", key, ok, setting.Wide, value,
				cfg.Frees(setting, value))
		}
	}
	if _, setting, _ := cfg.Setting(proxyconfig.Enabled); !cfg.Frees(setting, false) {
		t.Error("turning the sign-in proxy off is held, want it free")
	}
}

// TestTheStatusTellsWhatToDoInAnyClient verifies that the lines SignInProxyService.Status answers with say what starts the proxy and
// where to sign in to an upstream in words that hold in any client, each upstream in its own sentence, while /signin-proxy gives its
// slash commands and lists the upstreams.
func TestTheStatusTellsWhatToDoInAnyClient(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	px := proxy.New(cfg, &provider.Registry{}, &credentials.Registry{}, nil)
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
	verbs := &Verbs{proxy: px}
	plain := strings.Join(verbs.Status(cfg.In("default"), false).GetLines(), "\n")
	if !strings.Contains(plain, "The sign-in proxy is off. Start it to let apps use your provider sign-in.") ||
		strings.Contains(plain, "/"+proxyconfig.Name) {
		t.Errorf("Status lines = %q, want how to start it without a slash command", plain)
	}
	if slashed := strings.Join(verbs.Lines(cfg.In("default"), false, Slashed), "\n"); !strings.Contains(slashed,
		"Start it with /"+proxyconfig.Name+" start.") {
		t.Errorf("/%s status = %q, want its start command", proxyconfig.Name, slashed)
	}
	offer := proxy.Offer{Upstream: proxy.Upstream{Name: "acme", Title: "Acme"}, Label: "Acme Cloud"}
	if got, want := Plain.offer(offer, true), "Acme (acme) needs a sign-in. Sign in to Acme Cloud in this profile's providers. The proxy "+
		"forwards with it."; got != want {
		t.Errorf("the plain line of an upstream without a sign-in = %q, want %q", got, want)
	}
	if got, want := Slashed.offer(offer, true), "- acme: Acme, needs a sign-in to Acme Cloud in /providers (in use)"; got != want {
		t.Errorf("the /%s line of an upstream without a sign-in = %q, want %q", proxyconfig.Name, got, want)
	}
	if got := remedy(offer); got != "Sign in to Acme Cloud in this profile's providers." {
		t.Errorf("Offer.remedy = %q, want the sign-in in words that hold in any client", got)
	}
}

// TestStartingNeedsTheTermsConfirmed verifies that a settings write refuses to turn the proxy on before the user confirmed the provider
// terms and leaves it off, turns it on once they are confirmed and says what it still needs, and turns it off again.
func TestStartingNeedsTheTermsConfirmed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	px := proxy.New(cfg, &provider.Registry{}, &credentials.Registry{}, nil)
	srv := server.New(cfg)
	Register(srv, cfg, px, nil)
	configserver.Register(srv, cfg, &provider.Registry{}, nil, nil, nil)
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
	settings := configv1connect.NewConfigServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	set := func(value string, consented bool) (*configv1.SetResponse, error) {
		return settings.Set(t.Context(), &configv1.SetRequest{Profile: "default", Key: proxyconfig.Enabled, Value: value, Consented: consented})
	}
	if _, err := set("true", false); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), proxyconfig.Notice) {
		t.Fatalf("turning the proxy on without consent = %v, want the terms to confirm", err)
	}
	if cfg.In("default").GetBool(proxyconfig.Enabled) {
		t.Fatal("a refused write turned the sign-in proxy on")
	}
	started, err := set("true", true)
	if err != nil || !cfg.In("default").GetBool(proxyconfig.Enabled) ||
		!strings.Contains(started.GetNote(), "No provider offers a sign-in the sign-in proxy can use.") {
		t.Fatalf("turning the proxy on with consent = %v, %v, want it on, saying no upstream can be used", started, err)
	}
	ended, err := set("false", false)
	if err != nil || cfg.In("default").GetBool(proxyconfig.Enabled) || !strings.Contains(ended.GetNote(), "will stop within a few seconds") {
		t.Fatalf("turning the proxy off = %v, %v, want it off with a sentence", ended, err)
	}
	if got := BaseURL("127.0.0.1:8653"); got != "http://127.0.0.1:8653/v1" {
		t.Errorf("BaseURL() = %q", got)
	}
}
