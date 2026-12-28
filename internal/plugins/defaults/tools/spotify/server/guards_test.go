package server

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	spotifysignin "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/signin"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinserver "github.com/lotekrelay/icebath-server/v2/internal/signin/server"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

// TestSigningInToSpotifyIsGuarded verifies that starting a Spotify sign-in and handing it the pasted address, which save the account's
// tokens, need CanLower, and that cancelling, renewing and signing out do not.
func TestSigningInToSpotifyIsGuarded(t *testing.T) {
	cfg := config.New(t.TempDir())
	srv := server.New(cfg)
	signIns := signin.New(cfg)
	signinserver.Register(&srv.Registry, cfg, signIns)
	spotifysignin.Register(&signIns.Registry, nil)
	held := srv.Guarding(server.CanLower)
	for _, procedure := range []string{signinv1connect.SignInServiceStartProcedure, signinv1connect.SignInServiceAnswerProcedure} {
		if !slices.Contains(held, procedure) {
			t.Errorf("Guarding(CanLower) = %v, want %s among them", held, procedure)
		}
	}
	for _, action := range []signin.Action{signin.Cancelling, signin.Renewing, signin.SigningOut} {
		if signIns.Holds(spotifysignin.Subject, action) {
			t.Errorf("Holds(%s) = true, want it open", action)
		}
	}
}
