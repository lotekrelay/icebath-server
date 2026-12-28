package server

import (
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	mcpsignin "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/mcp/signin"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
)

// TestWhatRunsAToolServerIsGuarded verifies that probing a tool server, which runs the command in the settings it is given, needs the same
// capability as saving a server and its credentials. Adding a server, which can sign in to it, needs that capability too. Reading,
// removing, signing out and cancelling a sign-in do not.
func TestWhatRunsAToolServerIsGuarded(t *testing.T) {
	guards := (&service{}).Guards()
	for _, procedure := range []string{
		mcpv1connect.McpServiceSaveProcedure,
		mcpv1connect.McpServiceEnableProcedure,
		mcpv1connect.McpServiceInstallConfigProcedure,
		mcpv1connect.McpServiceGitInstallProcedure,
		mcpv1connect.McpServiceSaveBearerProcedure,
		mcpv1connect.McpServiceSaveKeyProcedure,
		mcpv1connect.McpServiceSetValueProcedure,
		mcpv1connect.McpServiceSetFilterProcedure,
		mcpv1connect.McpServiceProbeProcedure,
		mcpv1connect.McpServiceAddProcedure,
	} {
		if guards[procedure] != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", procedure, guards[procedure], server.CanLower)
		}
	}
	for _, procedure := range []string{
		mcpv1connect.McpServiceListProcedure,
		mcpv1connect.McpServiceGetProcedure,
		mcpv1connect.McpServiceRemoveProcedure,
	} {
		if capability, guarded := guards[procedure]; guarded {
			t.Errorf("Guards()[%s] = %q, want it unguarded", procedure, capability)
		}
	}
	signIns := signin.New(config.New(t.TempDir()))
	mcpsignin.Register(&signIns.Registry, nil)
	for _, action := range []signin.Action{signin.Cancelling, signin.SigningOut} {
		if signIns.Holds(mcpsignin.Subject("remote"), action) {
			t.Errorf("Holds(%s) = true, want it open", action)
		}
	}
}
