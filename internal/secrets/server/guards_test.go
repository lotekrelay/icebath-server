package server

import (
	"context"
	"maps"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
)

// TestWhatLoadsSecretsIsGuardedLikeTheSettings verifies that setting a store up, saving its token, turning it on, mapping or renaming a
// variable, reordering the stores and previewing a store need the capability writing the secrets settings through ConfigService.Set
// needs, and that reading, checking, reloading, unmapping and forgetting a token do not.
func TestWhatLoadsSecretsIsGuardedLikeTheSettings(t *testing.T) {
	want := map[string]string{
		secretsv1connect.SecretServiceSwitchProcedure:    server.CanLower,
		secretsv1connect.SecretServiceBindProcedure:      server.CanLower,
		secretsv1connect.SecretServiceRenameProcedure:    server.CanLower,
		secretsv1connect.SecretServiceReorderProcedure:   server.CanLower,
		secretsv1connect.SecretServicePreviewProcedure:   server.CanLower,
		secretsv1connect.SecretServiceSaveTokenProcedure: server.CanLower,
		secretsv1connect.SecretServiceSetupProcedure:     server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("SecretService guards no procedure, so a client that could not write the secrets settings can turn a store on")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}

// TestSetupFormHoldsValuesLikeSetup verifies that a caller without CanLower can read the setup form, and is refused a form with its own
// values. Those values could choose the server that gets the saved token or the program that runs.
func TestSetupFormHoldsValuesLikeSetup(t *testing.T) {
	s, cfg := keeping(t, "")
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if _, err := s.SetupForm(ctx, &secretsv1.SetupFormRequest{Profile: "default", Name: "keeper"}); err != nil {
			t.Errorf("SetupForm without values = %v, want it answered", err)
		}
		_, err := s.SetupForm(ctx, &secretsv1.SetupFormRequest{Profile: "default", Name: "keeper", Values: map[string]string{"token": "a-keeper-token"}})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("SetupForm with values = %v, want PermissionDenied", err)
		}
	})
}
