package server

import (
	"maps"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/monitoring/v1/monitoringv1connect"
)

// TestMakingAMetricsTokenIsGuarded verifies that making a /metrics token, which saves a new key to the server's metrics and hands it to
// the caller, needs CanLower, and that reading the monitoring state does not.
func TestMakingAMetricsTokenIsGuarded(t *testing.T) {
	want := map[string]string{monitoringv1connect.MonitoringServiceTokenProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}

// TestAnAgentProcessReadsTheExportsAndSendsNothing verifies that the procedures opened to an agent process are the ones that read the
// state of the exports, so a process the agent started can neither flush an export nor send a test, make a token or read the events.
func TestAnAgentProcessReadsTheExportsAndSendsNothing(t *testing.T) {
	want := []string{monitoringv1connect.MonitoringServiceOverviewProcedure, monitoringv1connect.MonitoringServiceWatchProcedure}
	if got := (&service{}).Reads(); !slices.Equal(got, want) {
		t.Fatalf("Reads() = %v, want %v", got, want)
	}
}
