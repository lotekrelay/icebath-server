package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath-server/v2/internal/hooks/config"
	nemorelayconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	nemorelayv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
)

// TestWhatLetsAPluginRunNeedsCanLower verifies that NemoRelayService holds turning NeMo Relay on and saving the plugins file to CanLower
// before anything runs or is written, that Switch turns NeMo Relay off without it, and that the settings declare free what takes a plugin
// away, turning NeMo Relay off and keeping one more plugin out, and nothing that lets one run.
func TestWhatLetsAPluginRunNeedsCanLower(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	nemorelayconfig.Register(cfg)
	// No runtimes are given, so a request that gets past the check panics on its first use of them, which counts as going on.
	svc := &service{config: cfg}
	held := func(err error) bool {
		return connect.CodeOf(err) == connect.CodePermissionDenied && strings.Contains(err.Error(), "does not allow")
	}
	went := func(do func() error) (err error) {
		defer func() {
			if recover() != nil {
				err = nil
			}
		}()
		return do()
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if err := went(func() error {
			return svc.Switch(ctx, &nemorelayv1.SwitchRequest{Profile: "default", On: true}, nemorelayv1connect.NemoRelayServiceSwitchServerStream{})
		}); !held(err) {
			t.Errorf("NemoRelayService.Switch on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.Save(ctx, &nemorelayv1.SaveRequest{Profile: "default", Text: "plugins: []\n"}); !held(err) {
			t.Errorf("NemoRelayService.Save through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if err := cfg.In("default").Set(nemorelayconfig.Enabled, true); err != nil {
			t.Error(err)
		}
		if err := went(func() error {
			return svc.Switch(ctx, &nemorelayv1.SwitchRequest{Profile: "default"}, nemorelayv1connect.NemoRelayServiceSwitchServerStream{})
		}); err != nil {
			t.Errorf("NemoRelayService.Switch off through a ticket without CanLower = %v, want it allowed", err)
		}
	})
	profile := cfg.In("default")
	if profile.GetBool(nemorelayconfig.Enabled) {
		t.Error("NemoRelayService.Switch off through a ticket without CanLower left NeMo Relay on")
	}
	if err := profile.Set(nemorelayconfig.Off, []string{"redactor"}); err != nil {
		t.Fatal(err)
	}
	free := func(key string, value any) bool {
		_, setting, ok := profile.Setting(key)
		if !ok {
			t.Fatalf("%s is not a setting", key)
		}
		return profile.Frees(setting, value)
	}
	if !free(nemorelayconfig.Enabled, false) || !free(nemorelayconfig.Off, []string{"guard", "redactor"}) {
		t.Error("turning NeMo Relay off or keeping one more plugin out is held, want it free")
	}
	if free(nemorelayconfig.Enabled, true) || free(nemorelayconfig.Off, []string{"guard"}) || free(nemorelayconfig.Off, nil) {
		t.Error("turning NeMo Relay on or letting a plugin run is free, want it held")
	}
	if free(nemorelayconfig.PluginsFile, "other.toml") {
		t.Error("choosing another plugins file is free, want it held")
	}
}
