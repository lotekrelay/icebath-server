package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
)

// TestSigningInIsKeptToTheUser verifies that /spotify signin, which saves the account's tokens for the agent, is refused to a sender who
// may not lower a protection (slash.Guard). A client needs CanLower (server.Demand) before a sign-in starts or a pasted address is
// delivered. The refusal keeps its own code, the same code SignInService.Start returns.
func TestSigningInIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	// No accounts are given, so a sign-in that gets past the checks panics and fails the test.
	v := &Verbs{config: cfg}
	from := From{Profile: "default"}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	for _, line := range []string{"signin", "signin http://127.0.0.1:8888/callback?code=abc"} {
		if said, err := v.Run(guarded, from, line); err == nil || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/spotify %s from a guarded sender = %q, %v, want it refused", line, said, err)
		}
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if said, err := v.Run(ctx, from, "signin"); connect.CodeOf(err) != connect.CodePermissionDenied ||
			!strings.Contains(err.Error(), "does not allow") || !strings.HasPrefix(err.Error(), "permission_denied: This connection's ticket ") {
			t.Errorf("/spotify signin through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
	})
}
