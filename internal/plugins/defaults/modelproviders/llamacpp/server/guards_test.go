package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
)

// TestWhatChangesTheDefaultModelIsGuarded verifies that choosing a downloaded model, using one and resuming a job through RunnerService,
// which may be a use job, need the capability ProviderService.SetPrimary needs, and that downloading, checking and pausing do not.
func TestWhatChangesTheDefaultModelIsGuarded(t *testing.T) {
	want := map[string]string{
		llamacppv1connect.LocalModelsServiceChooseProcedure: server.CanLower,
		llamacppv1connect.LocalModelsServiceUseProcedure:    server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
	for action, held := range map[runner.TaskAction]bool{runner.StopsTask: false, runner.ResumesTask: true, runner.RemovesTask: false} {
		if Holds(action) != held {
			t.Errorf("Holds(%s) = %v, want %v", action, !held, held)
		}
	}
}
