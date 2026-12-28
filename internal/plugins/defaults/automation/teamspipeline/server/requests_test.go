package server

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/teamspipeline/words"
	teamspipelinev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. effects counts what the requests did.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
	}
}

// TestRunSentAgainTakesEffectOnce verifies that Run sent again with the same request ID gets the first answer without running the meeting
// job again, while another request ID, or a request without an ID, runs it again. It also verifies that /teams-pipeline ask queues the
// meeting it names.
func TestRunSentAgainTakesEffectOnce(t *testing.T) {
	cfg, teams, rpc := piped(t)
	kept(t, cfg, &pipeline.Job{ID: "failed", Status: pipeline.Failed, Updated: time.Now().UTC(), Meeting: pipeline.Meeting{ID: "m1"}})
	// The profile has no Microsoft sign-in, so each run of the job fails at once and counts one more try.
	tries := func() int {
		job, _ := pipeline.Find(cfg, "failed")
		return job.Tries
	}
	sentOnce(t, "Run", func(id string) (*teamspipelinev1.JobResponse, error) {
		return rpc.Run(t.Context(), &teamspipelinev1.RunRequest{Id: "failed", RequestId: id})
	}, tries)
	jobs := func() int {
		listed, _ := pipeline.Jobs(cfg, nil, 0)
		return len(listed)
	}
	before := jobs()
	if said, err := words.Run(t.Context(), teams, cfg, "ask m2", ""); err != nil || jobs() != before+1 {
		t.Errorf("/teams-pipeline ask m2 = %q, %v with %d meetings queued, want one", said, err, jobs()-before)
	}
}
