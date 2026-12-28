package server

import (
	"maps"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
)

// TestOnlyWhatReadsIsOpenToAnAgent verifies that an agent process may read NeMo Relay's state and its changes, and nothing that writes,
// starts or validates, and that Switch and Save are reported as CanLower demands to the approvals guard.
func TestOnlyWhatReadsIsOpenToAnAgent(t *testing.T) {
	want := []string{nemorelayv1connect.NemoRelayServiceStatusProcedure, nemorelayv1connect.NemoRelayServiceWatchProcedure}
	if got := slices.Sorted(slices.Values((&service{}).Reads())); !slices.Equal(got, want) {
		t.Fatalf("Reads() = %v, want %v", got, want)
	}
	demands := map[string]string{
		nemorelayv1connect.NemoRelayServiceSwitchProcedure: server.CanLower,
		nemorelayv1connect.NemoRelayServiceSaveProcedure:   server.CanLower,
	}
	if got := (&service{}).Demands(); !maps.Equal(got, demands) {
		t.Fatalf("Demands() = %v, want %v", got, demands)
	}
}
