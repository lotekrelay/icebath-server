package words

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
)

// TestSigningTheBotInIsKeptToTheUser verifies that /meet signin, which lets the meeting bot join calls as the Google account, is refused
// to a sender who may not lower a protection (slash.Guard) and held to CanLower for a client (server.Demand) before a sign-in starts,
// with the refusal's own code and words.
func TestSigningTheBotInIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// No meeting bot is given, so a sign-in that gets past the checks panics and fails the test.
	const unproven = "icebath cannot verify that you started this client."
	if said, err := Run(tools.WithGuard(context.Background(), unproven), nil, nil, cfg.In("default"), "signin", "tui", ""); err == nil ||
		!strings.Contains(err.Error(), unproven) {
		t.Errorf("/meet signin from a guarded sender = %q, %v, want it refused", said, err)
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if said, err := Run(ctx, nil, nil, cfg.In("default"), "signin", "tui", ""); connect.CodeOf(err) != connect.CodePermissionDenied ||
			!strings.Contains(err.Error(), "does not allow") || !strings.HasPrefix(err.Error(), "permission_denied: This connection's ticket ") {
			t.Errorf("/meet signin through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
	})
}
