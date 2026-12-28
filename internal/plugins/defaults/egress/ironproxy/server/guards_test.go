package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
)

// TestTurningTheKeyProxyOffIsGuardedLikeItsSwitch verifies that turning the key proxy on and off, stopping it and restarting it need the
// same capability as writing its switch through ConfigService.Set, and that reading its state, starting it and reloading it do not. For
// stopping and restarting, RunnerService.Control asks for that capability.
func TestTurningTheKeyProxyOffIsGuardedLikeItsSwitch(t *testing.T) {
	want := map[string]string{
		egressv1connect.EgressServiceTurnProcedure: server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("EgressService guards no procedure, so a client that could not write the key proxy switch can turn the proxy off")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
	for verb, held := range map[string]bool{runner.VerbUp: false, runner.VerbDown: true, runner.VerbRestart: true} {
		if Holds(verb) != held {
			t.Errorf("Holds(%s) = %v, want %v", verb, !held, held)
		}
	}
}
