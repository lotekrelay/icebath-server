package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
)

// probe runs the test callback inside a request context authenticated by a ticket.
type probe struct {
	mu  sync.Mutex
	run func(ctx context.Context) error
}

func (*probe) Mount(*connect.Server) {}

func (p *probe) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
	mux.HandleFunc("GET /v1/probe", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		run := p.run
		p.mu.Unlock()
		if run != nil {
			_ = run(r.Context())
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (p *probe) withTicket(t *testing.T, dir string, srv *server.Server, addr string, ask server.TicketAsk, fn func(context.Context) error) {
	t.Helper()
	ask.Instance = srv.Instance()
	var issued server.TicketAnswer
	if err := server.Query(t.Context(), dir, server.VerbTicket, ask, &issued); err != nil {
		t.Fatalf("mint ticket (%+v): %v", ask, err)
	}
	var (
		ran bool
		got error
	)
	p.mu.Lock()
	p.run = func(ctx context.Context) error {
		ran = true
		got = fn(ctx)
		return got
	}
	p.mu.Unlock()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/v1/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(server.TicketHeader, issued.Ticket)
	if ask.Profile != "" {
		request.Header.Set(server.ProfileHeader, ask.Profile)
	}
	response, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent || !ran {
		t.Fatalf("probe status = %d (ran=%t), want 204", response.StatusCode, ran)
	}
	if got != nil {
		t.Fatal(got)
	}
}

type testStarter struct {
	name   string
	claims bool
	plan   func(ctx context.Context) error
}

func (*testStarter) Sources() []runner.Source { return nil }

func (s *testStarter) Service() runner.Service {
	return runner.Service{Name: s.name, Title: "Service " + s.name, Claims: s.claims}
}

func (s *testStarter) Start(ctx context.Context, _ *runner.Runner) error {
	if s.plan != nil {
		return s.plan(ctx)
	}
	<-ctx.Done()
	return nil
}

type unreadyStarter struct {
	*testStarter
	why string
}

func (u *unreadyStarter) Unready() string { return u.why }

func waitUntil(t *testing.T, timeout time.Duration, check func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func setupHarness(t *testing.T, registrants ...runner.Registrant) (*config.Config, *runner.Runner, *server.Server, *probe, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })

	srv := server.New(cfg)
	check := &probe{}
	srv.Register(check)

	rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
	for _, r := range registrants {
		rn.Register(r)
	}

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "helper", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("helper"); err != nil {
		t.Fatal(err)
	}

	rn.Start(t.Context())
	t.Cleanup(func() { rn.Close() })
	waitUntil(t, 5*time.Second, func() bool { return rn.Claimed("helper") }, "helper profile claim")

	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	return cfg, rn, srv, check, hosted.Address()
}

func problemNames(problems []server.Problem) []string {
	out := make([]string, 0, len(problems))
	for _, p := range problems {
		out = append(out, p.Name)
	}
	slices.Sort(out)
	return out
}

func TestUnwellAndControlRespectScopedGrants(t *testing.T) {
	helperSvc := &unreadyStarter{
		testStarter: &testStarter{name: "helper-unwell", claims: true},
		why:         "Helper warming.",
	}
	hostSvc := &unreadyStarter{
		testStarter: &testStarter{name: "host-unwell", claims: false},
		why:         "Host warming.",
	}
	cfg, rn, srv, check, addr := setupHarness(t, helperSvc, hostSvc)

	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, met, err := rn.Await(waitCtx, nil, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("services did not start: met=%t err=%v", met, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		unwell := 0
		for _, st := range rn.Here() {
			if st.Unwell() != "" {
				unwell++
			}
		}
		return unwell == 2
	}, "both services unhealthy")

	svc := &service{config: cfg, runner: rn}

	// Plain context sees both unhealthy services.
	if got := problemNames(svc.Unwell(context.Background())); !slices.Equal(got, []string{"helper-unwell", "host-unwell"}) {
		t.Fatalf("plain Unwell = %v, want [helper-unwell host-unwell]", got)
	}

	// Host-scoped grant also sees both unhealthy services.
	hostAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeInteractive, Scope: server.ScopeHost}
	check.withTicket(t, cfg.Dir(), srv, addr, hostAsk, func(ctx context.Context) error {
		if got := problemNames(svc.Unwell(ctx)); !slices.Equal(got, []string{"helper-unwell", "host-unwell"}) {
			t.Errorf("host-scoped Unwell = %v, want [helper-unwell host-unwell]", got)
		}
		return nil
	})

	// Helper-scoped grant sees only helper-unwell and cannot run Control.
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, helperAsk, func(ctx context.Context) error {
		if got := problemNames(svc.Unwell(ctx)); !slices.Equal(got, []string{"helper-unwell"}) {
			t.Errorf("helper-scoped Unwell = %v, want [helper-unwell]", got)
		}
		_, err := svc.Control(ctx, &runnerv1.ControlRequest{Name: "helper-unwell", Verb: runner.VerbDown})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("scoped Control code = %v (err=%v), want CodePermissionDenied", connect.CodeOf(err), err)
		}
		if ce, ok := errors.AsType[*connect.Error](err); !ok || ce.Message() != runner.HostOnly {
			t.Errorf("scoped Control message = %v, want %q", err, runner.HostOnly)
		}
		return nil
	})

	// Other-scoped grant sees neither helper-unwell (another profile's service) nor host-unwell.
	otherAsk := server.TicketAsk{Profile: "other", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, otherAsk, func(ctx context.Context) error {
		if got := problemNames(svc.Unwell(ctx)); len(got) != 0 {
			t.Errorf("other-scoped Unwell = %v, want empty", got)
		}
		return nil
	})
}

func TestScopedServicesListsStoppedClaimsAndUnwellReportsCrashed(t *testing.T) {
	sched := &testStarter{name: "sched", claims: true}
	crasher := &unreadyStarter{
		testStarter: &testStarter{
			name:   "crasher",
			claims: true,
			plan:   func(context.Context) error { return errors.New("crasher failed") },
		},
		why: "Starting.",
	}
	cfg, rn, srv, check, addr := setupHarness(t, sched, crasher)

	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, met, err := rn.Await(waitCtx, []string{"sched"}, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("sched did not start: met=%t err=%v", met, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		for _, st := range rn.Here() {
			if st.Name == "crasher" && st.Last.Died() && !st.Up && st.Unwell() != "" {
				return true
			}
		}
		return false
	}, "crasher crash recorded")

	if _, err := rn.Control("sched", runner.VerbDown, 0); err != nil {
		t.Fatalf("stop sched: %v", err)
	}
	downCtx, downCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer downCancel()
	if _, met, err := rn.Await(downCtx, []string{"sched"}, runner.UntilDown, false, 0); err != nil || !met {
		t.Fatalf("sched did not stop: met=%t err=%v", met, err)
	}

	svc := &service{config: cfg, runner: rn}
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, helperAsk, func(ctx context.Context) error {
		resp, err := svc.Services(ctx, &runnerv1.ServicesRequest{})
		if err != nil {
			return fmt.Errorf("scoped Services: %w", err)
		}
		var foundSched *runnerv1.Service
		for _, item := range resp.GetServices() {
			if item.GetName() == "sched" {
				foundSched = item
				break
			}
		}
		if foundSched == nil {
			t.Errorf("scoped Services omitted stopped claims service sched: %v", resp.GetServices())
		} else {
			if foundSched.GetUp() {
				t.Errorf("sched Up = true, want false")
			}
			if !slices.Equal(foundSched.GetProfiles(), []string{"helper"}) {
				t.Errorf("sched Profiles = %v, want [helper]", foundSched.GetProfiles())
			}
		}

		problems := svc.Unwell(ctx)
		foundCrasher := false
		for _, p := range problems {
			if p.Name == "crasher" && p.Why != "" {
				foundCrasher = true
				break
			}
		}
		if !foundCrasher {
			t.Errorf("scoped Unwell = %+v, want crasher problem", problems)
		}
		return nil
	})
}

// engines is a service that runs an engine for each of its profiles and one every profile shares, and holds stopping them.
type engines struct {
	testStarter
	profiles []string
	mu       sync.Mutex
	on       map[string]bool
	moved    []func()
}

func (e *engines) Units(_ context.Context, cfg *config.Config) []runner.Unit {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []runner.Unit{{Name: "shared", Title: "Shared engine", State: runner.UnitRunning, Verbs: []string{runner.VerbRestart}}}
	if slices.Contains(e.profiles, cfg.Profile()) {
		unit := runner.Unit{Name: "engine", Title: "Engine", Profile: cfg.Profile(), State: runner.UnitStopped, Verbs: []string{runner.VerbUp}}
		if e.on[cfg.Profile()] {
			unit.State, unit.Verbs = runner.UnitRunning, []string{runner.VerbDown}
		}
		out = append(out, unit)
	}
	return out
}

func (*engines) HoldsUnit(_, verb string) bool { return verb == runner.VerbDown }

func (e *engines) ControlUnit(_ context.Context, cfg *config.Config, unit, verb string) (runner.Acted, error) {
	if unit != "engine" {
		return runner.Acted{}, runner.NoUnit("Engines", unit, "engine")
	}
	e.turn(cfg.Profile(), verb == runner.VerbUp)
	return runner.Acted{Done: verb + " " + cfg.Profile()}, nil
}

func (e *engines) FollowUnits(ctx context.Context, moved func()) {
	e.mu.Lock()
	e.moved = append(e.moved, moved)
	e.mu.Unlock()
	<-ctx.Done()
}

// turn runs or stops the engine of profile and tells the followers.
func (e *engines) turn(profile string, on bool) {
	e.mu.Lock()
	if e.on == nil {
		e.on = map[string]bool{}
	}
	e.on[profile] = on
	moved := slices.Clone(e.moved)
	e.mu.Unlock()
	for _, fn := range moved {
		fn()
	}
}

// unitsOf lists the units in answer that belong to the service name, each with its profile and state.
func unitsOf(answer *runnerv1.ServicesResponse, name string) []string {
	var out []string
	for _, each := range answer.GetServices() {
		if each.GetName() == name {
			for _, unit := range each.GetUnits() {
				out = append(out, unit.GetName()+"@"+unit.GetProfile()+" "+unit.GetState())
			}
		}
	}
	slices.Sort(out)
	return out
}

// TestAUnitIsControlledByConnectionsThatReachItsProfile verifies that a connection for one profile sees that profile's units and the shared
// units, and starts its own profile's unit and no other. It is refused the verb that its service protects when it lacks the capability to
// lower a protection. A caller that reaches every profile controls each unit.
func TestAUnitIsControlledByConnectionsThatReachItsProfile(t *testing.T) {
	kept := &engines{testStarter: testStarter{name: "engines"}, profiles: []string{"helper", "other"}}
	cfg, rn, srv, check, addr := setupHarness(t, kept)
	svc := &service{config: cfg, runner: rn}
	every := []string{"engine@helper stopped", "engine@other stopped", "shared@ running"}
	waitUntil(t, 5*time.Second, func() bool {
		answer, err := svc.Services(context.Background(), &runnerv1.ServicesRequest{})
		return err == nil && slices.Equal(unitsOf(answer, "engines"), every)
	}, "every profile's units, and the shared unit once")
	control := func(ctx context.Context, profile, unit, verb string) (*runnerv1.ControlResponse, error) {
		return svc.Control(ctx, &runnerv1.ControlRequest{Name: "engines", Profile: profile, Unit: unit, Verb: verb})
	}
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, helperAsk, func(ctx context.Context) error {
		answer, err := svc.Services(ctx, &runnerv1.ServicesRequest{})
		if got, want := unitsOf(answer, "engines"), []string{"engine@helper stopped", "shared@ running"}; err != nil || !slices.Equal(got, want) {
			t.Errorf("units a helper connection sees = %v, %v, want %v", got, err, want)
		}
		if _, err := control(ctx, "other", "engine", runner.VerbUp); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("starting another profile's unit = %v, want PermissionDenied", err)
		}
		started, err := control(ctx, "helper", "engine", runner.VerbUp)
		if err != nil || started.GetDone() != "up helper" || started.GetUnit().GetState() != runner.UnitRunning {
			t.Errorf("starting the unit in the connection's own profile = %v, %v, want it running", started, err)
		}
		if _, err := control(ctx, "helper", "engine", runner.VerbDown); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("a held verb without the capability = %v, want PermissionDenied", err)
		}
		if _, err := control(ctx, "helper", "", runner.VerbUp); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("starting the whole service = %v, want PermissionDenied", err)
		}
		return nil
	})
	for _, profile := range []string{"helper", "other"} {
		if stopped, err := control(context.Background(), profile, "engine", runner.VerbDown); err != nil || stopped.GetUnit().GetState() != runner.UnitStopped {
			t.Errorf("stopping the unit in profile %s from everywhere = %v, %v, want it stopped", profile, stopped, err)
		}
	}
	if _, err := control(context.Background(), "helper", "gearbox", runner.VerbUp); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("a unit the service does not have = %v, want NotFound", err)
	}
}

// toiler is a service that runs background jobs, one map of them per profile. A job it is told to stop runs on for a moment.
type toiler struct {
	testStarter
	// open lets a process started by the agent read the jobs, and holds lists the actions that lower a protection
	open  bool
	holds []runner.TaskAction
	mu    sync.Mutex
	tasks map[string]map[string]runner.Task
	did   []string
	moved []func()
}

func (w *toiler) Tasks(cfg *config.Config) []runner.Task {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Collect(maps.Values(w.tasks[cfg.Profile()]))
}

func (w *toiler) Task(cfg *config.Config, id string) (runner.Task, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.tasks[cfg.Profile()][id]; ok {
		return t, nil
	}
	return runner.Task{}, connect.NewError(connect.CodeNotFound, "No such job.")
}

func (w *toiler) AgentReads() bool { return w.open }

func (w *toiler) HoldsTask(action runner.TaskAction) bool { return slices.Contains(w.holds, action) }

// set keeps t as a job of profile and tells the followers.
func (w *toiler) set(profile string, t runner.Task, did ...string) {
	w.mu.Lock()
	if w.tasks == nil {
		w.tasks = map[string]map[string]runner.Task{}
	}
	if w.tasks[profile] == nil {
		w.tasks[profile] = map[string]runner.Task{}
	}
	w.tasks[profile][t.ID] = t
	w.did = append(w.did, did...)
	moved := slices.Clone(w.moved)
	w.mu.Unlock()
	for _, fn := range moved {
		fn()
	}
}

func (w *toiler) StopTask(cfg *config.Config, id string) (string, error) {
	t, err := w.Task(cfg, id)
	if err != nil {
		return "", err
	}
	if !t.Stoppable {
		return "", connect.NewError(connect.CodeFailedPrecondition, "Nothing to stop.")
	}
	t.Stoppable = false
	w.set(cfg.Profile(), t, "stop "+id)
	time.AfterFunc(50*time.Millisecond, func() {
		t.State, t.Resumable = runner.TaskStopped, true
		w.set(cfg.Profile(), t, "ended "+id)
	})
	return "Stopping " + id + ".", nil
}

func (w *toiler) ResumeTask(cfg *config.Config, id string) (runner.Task, error) {
	t, err := w.Task(cfg, id)
	if err != nil {
		return runner.Task{}, err
	}
	t.State, t.Stoppable, t.Resumable = runner.TaskRunning, true, false
	w.set(cfg.Profile(), t, "resume "+id)
	return t, nil
}

func (w *toiler) RemoveTask(_ context.Context, cfg *config.Config, id string) (string, error) {
	t, err := w.Task(cfg, id)
	if err != nil {
		return "", err
	}
	if t.State == runner.TaskRunning {
		return "", connect.NewError(connect.CodeFailedPrecondition, "The job runs elsewhere.")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.tasks[cfg.Profile()], id)
	w.did = append(w.did, "remove "+id)
	return "Removed " + id + ".", nil
}

func (w *toiler) FollowTasks(ctx context.Context, _ *config.Config, moved func()) {
	w.mu.Lock()
	w.moved = append(w.moved, moved)
	w.mu.Unlock()
	moved()
	<-ctx.Done()
}

// done returns what was done to the jobs, in order.
func (w *toiler) done() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.did)
}

// TestRemoveJobStopsAJobThatRunsHereFirst verifies that RemoveJob stops a job that runs in this process, waits until it ended and then
// removes it, whichever service it belongs to. A repeat with the same request ID gets the first answer. RemoveJob waits for a job that is
// already stopping. It refuses a job that runs in another process, in its service's own words, and leaves that job alone.
func TestRemoveJobStopsAJobThatRunsHereFirst(t *testing.T) {
	kept := &toiler{testStarter: testStarter{name: "toil"}}
	_, _, rpc := composed(t, kept)
	running := runner.Task{State: runner.TaskRunning, Stoppable: true, Removable: true, Started: time.Now()}
	named := func(id string, change func(t *runner.Task)) {
		task := running
		task.ID = id
		change(&task)
		kept.set(profile.Default, task)
	}
	named("here", func(*runner.Task) {})
	named("winding", func(t *runner.Task) { t.Stoppable = false })
	named("elsewhere", func(t *runner.Task) { t.Stoppable, t.Removable = false, false })
	remove := func(id, request string) (string, error) {
		answer, err := rpc.RemoveJob(t.Context(), &runnerv1.RemoveJobRequest{Id: id, RequestId: request})
		return answer.GetDone(), err
	}
	for range 2 {
		if said, err := remove("here", "drop-1"); err != nil || said != "Removed here." {
			t.Fatalf("RemoveJob for a running job = %q, %v, want it removed", said, err)
		}
	}
	if got, want := kept.done(), []string{"stop here", "ended here", "remove here"}; !slices.Equal(got, want) {
		t.Fatalf("RemoveJob for a running job did %v, want %v", got, want)
	}
	if _, err := remove("here", ""); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("RemoveJob for the gone job = %v, want NotFound", err)
	}
	time.AfterFunc(50*time.Millisecond, func() {
		named("winding", func(t *runner.Task) { t.State, t.Stoppable = runner.TaskStopped, false })
	})
	if said, err := remove("winding", ""); err != nil || said != "Removed winding." {
		t.Errorf("RemoveJob for a job that winds down = %q, %v, want it removed once it ended", said, err)
	}
	if _, err := remove("elsewhere", ""); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "The job runs elsewhere.") {
		t.Errorf("RemoveJob for a job in another process = %v, want its service's refusal", err)
	}
	if slices.Contains(kept.done(), "stop elsewhere") {
		t.Error("RemoveJob stopped a job that runs in another process")
	}
}

// TestAJobCarriesItsServicesRecordAndNumbers verifies that Jobs, WatchJobs, FollowJob, StopJob and ResumeJob give a job with its service's
// typed message, that a fact made from a number has it as words, as a number and with its unit, that a fact in words has no number, and
// that a job without a typed message has none.
func TestAJobCarriesItsServicesRecordAndNumbers(t *testing.T) {
	kept := &toiler{testStarter: testStarter{name: "toil"}}
	_, _, rpc := composed(t, kept)
	record := &runnerv1.Unit{Name: "unit-a", Pid: 7}
	kept.set(profile.Default, runner.Task{ID: "typed", State: runner.TaskRunning, Stoppable: true, Removable: true, Started: time.Now(),
		Record: record, Facts: []runner.Fact{{Key: "model", Title: "Model", Value: "model-a"},
			runner.Numbered("tokens", "Tokens", int64(1<<53+1), runner.CountsTokens), runner.Numbered("failed", "Failed", int32(0), "rows"),
			runner.Numbered("ratio", "Ratio", 0.25, "")}})
	carries := func(what string, job *runnerv1.Job, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got, ok := client.RecordOf[runnerv1.Unit](job); !ok || !proto.Equal(got, record) {
			t.Errorf("record from %s = %v, want %v", what, got, record)
		}
		if other, ok := client.RecordOf[runnerv1.Service](job); ok {
			t.Errorf("record from %s read as another type = %v, want it refused", what, other)
		}
		want := []*runnerv1.Fact{{Key: "model", Title: "Model", Value: "model-a"},
			{Key: "tokens", Title: "Tokens", Value: "9007199254740993", Number: proto.Float64(1 << 53), Unit: "tokens"},
			{Key: "failed", Title: "Failed", Value: "0", Number: proto.Float64(0), Unit: "rows"},
			{Key: "ratio", Title: "Ratio", Value: "0.25", Number: proto.Float64(0.25)}}
		if !slices.EqualFunc(job.GetFacts(), want, func(a, b *runnerv1.Fact) bool { return proto.Equal(a, b) }) {
			t.Errorf("facts from %s = %v, want %v", what, job.GetFacts(), want)
		}
	}
	one := func(what string, answer *runnerv1.JobsResponse, err error) {
		t.Helper()
		if err != nil || len(answer.GetJobs()) != 1 {
			t.Fatalf("%s = %v, %v, want the one job", what, answer, err)
		}
		carries(what, answer.GetJobs()[0], nil)
	}
	listed, err := rpc.Jobs(t.Context(), &runnerv1.JobsRequest{})
	one("Jobs", listed, err)
	watching, err := rpc.WatchJobs(t.Context(), &runnerv1.JobsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer watching.Close()
	watched, err := watching.Receive()
	one("WatchJobs", watched, err)
	following, err := rpc.FollowJob(t.Context(), &runnerv1.JobRequest{Id: "typed"})
	if err != nil {
		t.Fatal(err)
	}
	defer following.Close()
	followed, err := following.Receive()
	carries("FollowJob", followed, err)
	stopped, err := rpc.StopJob(t.Context(), &runnerv1.StopJobRequest{Id: "typed"})
	carries("StopJob", stopped.GetJob(), err)
	waitUntil(t, 5*time.Second, func() bool { return slices.Contains(kept.done(), "ended typed") }, "the job to end")
	resumed, err := rpc.ResumeJob(t.Context(), &runnerv1.ResumeJobRequest{Id: "typed"})
	carries("ResumeJob", resumed.GetJob(), err)

	if bare := (runner.Task{ID: "bare"}).Message(); bare.GetRecord() != nil {
		t.Errorf("record of a job without a typed message = %v, want none", bare.GetRecord())
	}
}

// TestAJobRequestIDIsOneOfItsOwner verifies that two services can each have a job with the same ID. A stop, a resume and a removal with one
// request ID each act on the job that belongs to the service in the request.
func TestAJobRequestIDIsOneOfItsOwner(t *testing.T) {
	first, second := &toiler{testStarter: testStarter{name: "first"}}, &toiler{testStarter: testStarter{name: "second"}}
	_, _, rpc := composed(t, first, second)
	for _, kept := range []*toiler{first, second} {
		kept.set(profile.Default, runner.Task{ID: "same", State: runner.TaskRunning, Stoppable: true, Removable: true, Started: time.Now()})
	}
	each := func(what string, send func(owner string) error) {
		t.Helper()
		for _, owner := range []string{"first", "second", " First "} {
			if err := send(owner); err != nil {
				t.Fatalf("%s for owner %q = %v", what, owner, err)
			}
		}
	}
	ended := func(kept *toiler) func() bool {
		return func() bool { return slices.Contains(kept.done(), "ended same") }
	}
	each("StopJob", func(owner string) error {
		_, err := rpc.StopJob(t.Context(), &runnerv1.StopJobRequest{Owner: owner, Id: "same", RequestId: "r-1"})
		return err
	})
	waitUntil(t, 5*time.Second, ended(first), "first's job to end")
	waitUntil(t, 5*time.Second, ended(second), "second's job to end")
	each("ResumeJob", func(owner string) error {
		_, err := rpc.ResumeJob(t.Context(), &runnerv1.ResumeJobRequest{Owner: owner, Id: "same", RequestId: "r-1"})
		return err
	})
	each("RemoveJob", func(owner string) error {
		_, err := rpc.RemoveJob(t.Context(), &runnerv1.RemoveJobRequest{Owner: owner, Id: "same", RequestId: "r-1"})
		return err
	})
	want := []string{"stop same", "ended same", "resume same", "stop same", "ended same", "remove same"}
	for _, kept := range []*toiler{first, second} {
		if got := kept.done(); !slices.Equal(got, want) {
			t.Errorf("the requests did %v to %s's job, want %v", got, kept.name, want)
		}
	}
}

// TestAJobActionIsHeldAsItsServiceSays verifies that a connection without the capability to lower a protection is refused each action that
// the job's service protects. Removing a running job counts as a stop. The connection may take the other actions, and it sees only its own
// profile's jobs.
func TestAJobActionIsHeldAsItsServiceSays(t *testing.T) {
	kept := &toiler{testStarter: testStarter{name: "toil"}, holds: []runner.TaskAction{runner.ResumesTask}}
	strict := &toiler{testStarter: testStarter{name: "strict"}, holds: []runner.TaskAction{runner.StopsTask}}
	cfg, rn, srv, check, addr := setupHarness(t, kept, strict)
	ended := runner.Task{ID: "ended", State: runner.TaskStopped, Resumable: true, Removable: true, Started: time.Now()}
	kept.set("helper", ended)
	other := ended
	other.ID = "other"
	kept.set("other", other)
	strict.set("helper", runner.Task{ID: "busy", State: runner.TaskRunning, Stoppable: true, Removable: true, Started: time.Now()})
	svc := &service{config: cfg, runner: rn}
	helperAsk := server.TicketAsk{Profile: "helper", Purpose: server.PurposeNativeHTTP, Scope: server.ScopeProfile}
	check.withTicket(t, cfg.Dir(), srv, addr, helperAsk, func(ctx context.Context) error {
		listed, err := svc.Jobs(ctx, &runnerv1.JobsRequest{Profile: "helper", Owner: "toil"})
		if err != nil || len(listed.GetJobs()) != 1 || listed.GetJobs()[0].GetId() != "ended" {
			t.Errorf("Jobs of helper = %v, %v, want its one job", listed, err)
		}
		if _, err := svc.ResumeJob(ctx, &runnerv1.ResumeJobRequest{Profile: "helper", Id: "ended"}); connect.CodeOf(err) !=
			connect.CodePermissionDenied {
			t.Errorf("ResumeJob the service holds = %v, want PermissionDenied", err)
		}
		if _, err := svc.RemoveJob(ctx, &runnerv1.RemoveJobRequest{Profile: "helper", Id: "busy"}); connect.CodeOf(err) !=
			connect.CodePermissionDenied {
			t.Errorf("RemoveJob for a running job that the service does not let it stop = %v, want PermissionDenied", err)
		}
		if _, err := svc.RemoveJob(ctx, &runnerv1.RemoveJobRequest{Profile: "helper", Id: "ended"}); err != nil {
			t.Errorf("RemoveJob the service leaves open = %v, want it done", err)
		}
		return nil
	})
	if got := slices.Concat(kept.done(), strict.done()); !slices.Equal(got, []string{"remove ended"}) {
		t.Errorf("the connection did %v, want only the open removal", got)
	}
	if _, err := svc.RemoveJob(context.Background(), &runnerv1.RemoveJobRequest{Profile: "helper", Id: "busy"}); err != nil {
		t.Errorf("RemoveJob from the server's own process = %v, want it done", err)
	}
}

// TestAnAgentProcessReadsTheJobsOfServicesThatLetIt verifies that a process started by the agent may make the calls that read jobs. It gets
// the jobs from services that allow it, and is refused with PermissionDenied when it asks for another service.
func TestAnAgentProcessReadsTheJobsOfServicesThatLetIt(t *testing.T) {
	open := &toiler{testStarter: testStarter{name: "open"}, open: true}
	shut := &toiler{testStarter: testStarter{name: "shut"}}
	cfg, rn, _ := composed(t, open, shut)
	open.set(profile.Default, runner.Task{ID: "seen", State: runner.TaskStopped, Started: time.Now()})
	shut.set(profile.Default, runner.Task{ID: "hidden", State: runner.TaskStopped, Started: time.Now()})
	settings := cfg.In(profile.Default)
	reads := (&service{}).Reads()
	for _, procedure := range []string{runnerv1connect.RunnerServiceJobsProcedure, runnerv1connect.RunnerServiceWatchJobsProcedure,
		runnerv1connect.RunnerServiceFollowJobProcedure} {
		if !slices.Contains(reads, procedure) {
			t.Errorf("Reads() = %v, want %s among them", reads, procedure)
		}
	}
	for agent, want := range map[bool]int{true: 1, false: 2} {
		seen, err := rn.Tasks(settings, "", agent)
		if err != nil || len(seen) != want || agent && seen[0].ID != "seen" {
			t.Errorf("Tasks(agent %v) = %v, %v, want %d jobs", agent, seen, err, want)
		}
	}
	if _, err := rn.Tasks(settings, "shut", true); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Tasks for a service that keeps its jobs from the agent = %v, want PermissionDenied", err)
	}
	look := func(runner.Task) error { return nil }
	if err := rn.FollowTask(t.Context(), settings, "", "seen", true, look); err != nil {
		t.Errorf("FollowTask for a job the agent may read = %v", err)
	}
	if err := rn.FollowTask(t.Context(), settings, "", "hidden", true, look); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("FollowTask for a job the agent may not read = %v, want NotFound", err)
	}
}
