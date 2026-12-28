package server

import (
	"context"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/connector/v1/connectorv1connect"
)

// TestMakingALinkCodeIsKeptToTheUser verifies that a link code, which admits whichever chat account sends it to the shared bot, needs
// CanLower through ConnectorService.RequestLink and through /connector link. It also verifies that a guarded sender is refused a code
// before the connector gets any request.
func TestMakingALinkCodeIsKeptToTheUser(t *testing.T) {
	want := map[string]string{connectorv1connect.ConnectorServiceRequestLinkProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// No connector is given, so a link that gets as far as asking for a code panics and fails the test.
	v := &Verbs{config: cfg}
	const unproven = "icebath cannot verify that you started this client."
	if said, err := v.Run(tools.WithGuard(context.Background(), unproven), cfg, "link telegram"); err == nil ||
		!strings.Contains(err.Error(), unproven) {
		t.Errorf("/connector link from a guarded sender = %q, %v, want it refused", said, err)
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		// The refusal keeps its own code and words, as RequestLink's guard refuses.
		said, err := v.Run(ctx, cfg, "link telegram")
		if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.HasPrefix(err.Error(), "permission_denied: This connection's ticket ") ||
			!strings.Contains(err.Error(), "does not allow") {
			t.Errorf("/connector link through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
	})
}
