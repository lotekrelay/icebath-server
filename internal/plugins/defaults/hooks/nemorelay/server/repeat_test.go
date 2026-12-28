package server

import (
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	nemorelayconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/config"
	nemorelayrunner "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	runnerserver "github.com/lotekrelay/icebath-server/v2/internal/runner/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
)

// TestARestartThatFailedRunsAgainUnderItsRequestID verifies that RunnerService.Control does not keep an answer for a runtime restart that
// failed. A restart refused while NeMo Relay is disabled leaves nothing under its request ID, so the same ID sent once NeMo Relay is
// enabled tries the restart. That restart fails, because the test's runtimes lack a package manager to install the runtime. The same ID
// tries it again, and so does another ID or a request without an ID.
func TestARestartThatFailedRunsAgainUnderItsRequestID(t *testing.T) {
	srv, cfg, rt := composed(t)
	rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { rn.Close() })
	nemorelayrunner.Register(&rn.Registry, rt)
	runnerserver.Register(srv, cfg, rn)
	services := runnerv1connect.NewRunnerServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	var moved atomic.Int32
	defer rt.Listen(func(string) { moved.Add(1) })()
	restart := func(id string) error {
		t.Helper()
		_, err := services.Control(t.Context(), &runnerv1.ControlRequest{Profile: "default", Name: nemorelayconfig.Service,
			Unit: nemorelayrunner.Unit, Verb: runner.VerbRestart, RequestId: id})
		return err
	}
	if err := restart("restart-a"); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("restart while NeMo Relay is disabled = %v, want FailedPrecondition saying it is disabled", err)
	}
	if moved.Load() != 0 {
		t.Fatalf("a refused restart moved the runtime %d times, want it untouched", moved.Load())
	}
	if err := cfg.In("default").Set(nemorelayconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	tried := func(id, what string) {
		t.Helper()
		before := moved.Load()
		err := restart(id)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "package manager") {
			t.Fatalf("restart %s = %v, want FailedPrecondition saying no package manager installs the runtime", what, err)
		}
		if moved.Load() == before {
			t.Fatalf("restart %s did not try to start the runtime", what)
		}
	}
	tried("restart-a", "with the request ID of a refused one")
	tried("restart-a", "with the request ID of a failed one")
	tried("restart-b", "with another request ID")
	tried("", "with no request ID")
}

// TestTheRuntimeRefusesWhatItDoesNotTake verifies that the service refuses to stop a profile's runtime with InvalidArgument, because it
// starts again with the next message, and refuses a unit it does not have with NotFound.
func TestTheRuntimeRefusesWhatItDoesNotTake(t *testing.T) {
	_, cfg, rt := relayed(t)
	rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { rn.Close() })
	nemorelayrunner.Register(&rn.Registry, rt)
	for _, c := range []struct {
		unit, verb string
		want       connect.Code
	}{{nemorelayrunner.Unit, runner.VerbDown, connect.CodeInvalidArgument}, {"engine", runner.VerbRestart, connect.CodeNotFound}} {
		_, err := rn.ControlUnit(t.Context(), cfg.In("default"), nemorelayconfig.Service, c.unit, c.verb, 0)
		if connect.CodeOf(err) != c.want {
			t.Errorf("%s of unit %s = %v, want %v", c.verb, c.unit, err, c.want)
		}
	}
}
