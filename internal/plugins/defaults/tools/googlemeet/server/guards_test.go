package server

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	meetsignin "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/googlemeet/signin"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinserver "github.com/lotekrelay/icebath-server/v2/internal/signin/server"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

// TestSigningTheMeetingBotInIsGuarded verifies that signing the meeting bot in, which lets it join calls as the Google account, needs
// CanLower, and that cancelling it, checking it and signing out do not.
func TestSigningTheMeetingBotInIsGuarded(t *testing.T) {
	cfg := config.New(t.TempDir())
	srv := server.New(cfg)
	signIns := signin.New(cfg)
	signinserver.Register(&srv.Registry, cfg, signIns)
	meetsignin.Register(&signIns.Registry, nil)
	held := srv.Guarding(server.CanLower)
	for _, procedure := range []string{signinv1connect.SignInServiceStartProcedure, signinv1connect.SignInServiceAnswerProcedure} {
		if !slices.Contains(held, procedure) {
			t.Errorf("Guarding(CanLower) = %v, want %s among them", held, procedure)
		}
	}
	for _, action := range []signin.Action{signin.Cancelling, signin.Renewing, signin.SigningOut} {
		if signIns.Holds(meetsignin.Subject, action) {
			t.Errorf("Holds(%s) = true, want it open", action)
		}
	}
}
