package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	designconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	skillsconfig "github.com/lotekrelay/icebath-server/v2/internal/skills/config"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
)

// errWent marks a request that got past every check to the packs.
var errWent = errors.New("went on to the packs")

// TestTurningADesignPackOnIsKeptToTheUser verifies that what turns a design pack on, /design on and /hallmark-install, is refused to a
// sender who may not lower a protection (tools.GuardOf) and needs CanLower from a client (server.Demand) before anything is written.
// Turning a pack off and a dry install do not need it. Each pack's setting declares that turning it off is free and that turning it on is
// not.
func TestTurningADesignPackOnIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	designconfig.Register(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	// No packs are given, so a request that gets past the checks to them panics, which counts as going on.
	v := &Verbs{config: cfg}
	from := From{Profile: "default"}
	went := func(do func() error) (err error) {
		defer func() {
			if recover() != nil {
				err = errWent
			}
		}()
		return do()
	}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	if said, err := v.Run(guarded, from, "on hallmark"); err == nil || !strings.Contains(err.Error(), unproven) {
		t.Errorf("/design on from a guarded sender = %q, %v, want it refused", said, err)
	}
	if said, err := v.Install(guarded, from, ""); err == nil || !strings.Contains(err.Error(), unproven) {
		t.Errorf("/hallmark-install from a guarded sender = %q, %v, want it refused", said, err)
	}
	if err := went(func() error { _, err := v.Install(guarded, from, "--dry-run"); return err }); !errors.Is(err, errWent) {
		t.Errorf("/hallmark-install --dry-run from a guarded sender = %v, want it to go on", err)
	}
	if said, err := v.Run(guarded, from, "off hallmark"); err != nil {
		t.Errorf("/design off from a guarded sender = %q, %v, want it allowed", said, err)
	}
	held := func(err error) bool {
		return connect.CodeOf(err) == connect.CodePermissionDenied && strings.Contains(err.Error(), "does not allow")
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if said, err := v.Line(ctx, from, "/design on hallmark"); !held(err) ||
			!strings.HasPrefix(err.Error(), "permission_denied: This connection's") {
			t.Errorf("/design on through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
		if said, err := v.Install(ctx, from, ""); !held(err) {
			t.Errorf("/hallmark-install through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
	})
	profile := cfg.In("default")
	for _, pack := range packs.List() {
		_, setting, ok := profile.Setting(pack.Key)
		if !ok || !profile.Frees(setting, false) || profile.Frees(setting, true) || profile.Frees(setting, nil) {
			t.Errorf("free changes of %s: found %v, off %v, on %v, reset %v, want only turning the pack off", pack.Key, ok,
				profile.Frees(setting, false), profile.Frees(setting, true), profile.Frees(setting, nil))
		}
	}
	if cfg.In("default").GetBool(designconfig.Hallmark) {
		t.Fatal("a refused request turned Hallmark on")
	}
}
