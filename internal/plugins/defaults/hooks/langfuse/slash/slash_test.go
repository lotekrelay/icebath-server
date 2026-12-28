package slash

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/monitoring"
	monitoringserver "github.com/lotekrelay/icebath-server/v2/internal/monitoring/server"
	langfuseconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/langfuse/config"
	langfusemonitoring "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/langfuse/monitoring"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	monitoringv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/monitoring/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/monitoring/v1/monitoringv1connect"
	statusv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/status/v1"
)

// The keys for a Langfuse project that does not exist.
const (
	publicKey = "pk-lf-0123456789abcdef"
	secretKey = "sk-lf-fedcba9876543210"
)

// langfused returns settings over the test's own folder, the traces over them, and a client for the MonitoringService that lists them. The
// settings have the Langfuse settings and their guard registered and a default profile, and the environment variables that set or override
// them are cleared.
func langfused(t *testing.T) (*config.Config, *traces.Traces, monitoringv1connect.MonitoringServiceClient) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"ICEBATH_LANGFUSE_PUBLIC_KEY", "LANGFUSE_PUBLIC_KEY", "ICEBATH_LANGFUSE_SECRET_KEY", "LANGFUSE_SECRET_KEY",
		"ICEBATH_LANGFUSE_BASE_URL", "LANGFUSE_BASE_URL", "LANGFUSE_HOST", "ICEBATH_LANGFUSE_SAMPLE_RATE", "LANGFUSE_SAMPLE_RATE",
		"LANGFUSE_TRACING_ENABLED", "OTEL_SDK_DISABLED", "ICEBATH_LANGFUSE_ENV", "LANGFUSE_TRACING_ENVIRONMENT"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(dir)
	mo := monitoring.New(cfg)
	langfuseconfig.Register(cfg)
	traces.Guarded(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	traced := traces.New(cfg, nil)
	langfusemonitoring.Register(&mo.Registry, cfg, traced)
	srv := server.New(cfg)
	monitoringserver.Register(srv, cfg, mo)
	return cfg, traced, monitoringv1connect.NewMonitoringServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
}

// exported returns the Langfuse export in answer.
func exported(t *testing.T, answer *monitoringv1.OverviewResponse) *monitoringv1.Export {
	t.Helper()
	for _, export := range answer.GetExports() {
		if export.GetName() == langfuseconfig.Key {
			return export
		}
	}
	t.Fatalf("exports = %v, want the Langfuse export among them", answer.GetExports())
	return nil
}

// fact returns the value of the fact called name in export, or "" when export lacks that fact.
func fact(export *monitoringv1.Export, name string) string {
	for _, each := range export.GetFacts() {
		if each.GetName() == name {
			return each.GetValue()
		}
	}
	return ""
}

// TestTurningTracingOnIsKeptToTheUser verifies that /langfuse on, which sends every turn off this computer, is refused to a sender who
// may not lower a protection (tools.GuardOf) before anything is written, and that /langfuse off stays open to that sender.
func TestTurningTracingOnIsKeptToTheUser(t *testing.T) {
	cfg, _, _ := langfused(t)
	c := commands{config: cfg}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	profile := cfg.In("default")
	if said, err := c.run(guarded, &slash.Call{Argument: "on", Config: profile}); err == nil || !strings.Contains(err.Error(), unproven) {
		t.Errorf("/langfuse on from a guarded sender = %q, %v, want it refused", said, err)
	}
	if profile.GetBool(langfuseconfig.Enabled) {
		t.Fatal("a refused /langfuse on turned tracing on")
	}
	if said, err := c.run(guarded, &slash.Call{Argument: "off", Config: profile}); err != nil {
		t.Errorf("/langfuse off from a guarded sender = %q, %v, want it allowed", said, err)
	}
}

// TestTheSettingRefusesTracingThatCannotExport verifies that a guarded write of langfuse.enabled is refused without both project keys or
// with a key that is a template, and writes nothing then. The write is taken once both keys are set. The setting does not declare turning
// tracing on as free.
func TestTheSettingRefusesTracingThatCannotExport(t *testing.T) {
	cfg, _, _ := langfused(t)
	profile := cfg.In("default")
	refused := func(want string) {
		t.Helper()
		if err := profile.Change(langfuseconfig.Enabled, true); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("turning tracing on = %v, want it refused with %q", err, want)
		}
		if profile.GetBool(langfuseconfig.Enabled) {
			t.Fatal("a refused write turned tracing on")
		}
	}
	refused("Both Langfuse project keys are required")
	for key, value := range map[string]string{langfuseconfig.PublicKey: "pk-lf-your-public-key", langfuseconfig.SecretKey: secretKey} {
		if err := profile.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	refused("looks like a placeholder template")
	if err := profile.Set(langfuseconfig.PublicKey, publicKey); err != nil {
		t.Fatal(err)
	}
	said, err := traces.Switch(profile, true)
	if err != nil || !profile.GetBool(langfuseconfig.Enabled) || !strings.HasPrefix(said, "Langfuse is enabled for profile default.") {
		t.Fatalf("turning tracing on with both keys = %q, %v, want it on and said", said, err)
	}
	if said, err = traces.Switch(profile, false); err != nil || profile.GetBool(langfuseconfig.Enabled) ||
		!strings.HasPrefix(said, "Langfuse is disabled for profile default.") {
		t.Fatalf("turning tracing off = %q, %v, want it off and said", said, err)
	}
	if _, setting, ok := profile.Setting(langfuseconfig.Enabled); !ok || profile.Frees(setting, true) {
		t.Fatal("turning tracing on is declared free, though it sends every turn off this computer")
	}
}

// TestTracingTurnsOnTogetherWithItsKeys verifies that one save may turn tracing on and set both project keys, in any order.
func TestTracingTurnsOnTogetherWithItsKeys(t *testing.T) {
	cfg, _, _ := langfused(t)
	profile := cfg.In("default")
	var plans []*config.Plan
	for _, each := range []struct {
		key   string
		value any
	}{{langfuseconfig.Enabled, true}, {langfuseconfig.PublicKey, publicKey}, {langfuseconfig.SecretKey, secretKey}} {
		_, setting, ok := profile.Setting(each.key)
		if !ok {
			t.Fatalf("%s is not a setting", each.key)
		}
		plans = append(plans, profile.Plan(setting, "", each.key, each.value, each.value, each.value))
	}
	if err := config.KeepAll(plans...); err != nil {
		t.Fatalf("saving the keys and the toggle at once = %v, want them saved", err)
	}
	if target := traces.Of(profile); !target.On {
		t.Fatalf("tracing after the save is off: %s", target.Off)
	}
}

// TestTheExportSaysWhatWouldLeaveAndThatTheSenderStopped verifies what MonitoringService.Overview says. While export is disabled it says
// what would be exported once export is enabled. It does not claim an export or warn about a stopped sender. Once export is on without a
// running export service, it says what is exported and warns that the sender is stopped.
func TestTheExportSaysWhatWouldLeaveAndThatTheSenderStopped(t *testing.T) {
	cfg, _, service := langfused(t)
	overview := func() *monitoringv1.Export {
		t.Helper()
		answer, err := service.Overview(t.Context(), &monitoringv1.OverviewRequest{Profile: "default"})
		if err != nil {
			t.Fatalf("Overview error = %v", err)
		}
		return exported(t, answer)
	}
	disabled := overview()
	if !strings.HasPrefix(disabled.GetLeaves(), "When enabled, ") || slices.Contains(disabled.GetWarnings(), traces.Stopped) ||
		disabled.GetHeadline() != "Off" || disabled.GetProfile() != "default" || disabled.GetSetting() != langfuseconfig.Enabled {
		t.Fatalf("export while disabled = %v, want what would leave once enabled and no stopped-sender warning", disabled)
	}
	profile := cfg.In("default")
	for key, value := range map[string]string{langfuseconfig.PublicKey: publicKey, langfuseconfig.SecretKey: secretKey} {
		if err := profile.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := traces.Switch(profile, true); err != nil {
		t.Fatalf("Switch on error = %v", err)
	}
	exporting := overview()
	if !exporting.GetOn() || !strings.HasPrefix(exporting.GetLeaves(), "Session prompts, replies, tool calls, and results for this profile "+
		"are exported to ") {
		t.Fatalf("export while on = %v, want what is exported", exporting)
	}
	if !slices.Contains(exporting.GetWarnings(), traces.Stopped) || exporting.GetRunning() {
		t.Fatalf("export while on with no export service = %v, want the stopped-sender warning", exporting)
	}
	if exporting.GetConfirm() == disabled.GetConfirm() || !strings.Contains(exporting.GetSaid(), traces.Stopped) {
		t.Fatalf("export while on = %v, want the question to turn export off and the warning in the summary", exporting)
	}
}

// TestATestSentAgainWithItsRequestIDSendsOneTrace verifies that a MonitoringService.Test for the Langfuse export, sent again with an
// earlier request ID, gives the first answer again and does not send a second test trace. A test with another request ID, or without a
// request ID, sends one more trace. A test for an unregistered export is refused.
func TestATestSentAgainWithItsRequestIDSendsOneTrace(t *testing.T) {
	var traced atomic.Int32
	langfuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		traced.Add(1)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(langfuse.Close)
	cfg, _, service := langfused(t)
	profile := cfg.In("default")
	for key, value := range map[string]string{langfuseconfig.PublicKey: publicKey, langfuseconfig.SecretKey: secretKey,
		langfuseconfig.BaseURL: langfuse.URL} {
		if err := profile.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	test := func(id string) *monitoringv1.TestResponse {
		t.Helper()
		answer, err := service.Test(t.Context(), &monitoringv1.TestRequest{Profile: "default", Export: langfuseconfig.Key, RequestId: id})
		if err != nil {
			t.Fatalf("Test with request ID %q: %v", id, err)
		}
		return answer
	}
	went := func(answer *monitoringv1.TestResponse) bool {
		return len(answer.GetTried()) == 1 && answer.GetTried()[0].GetWent() && answer.GetTried()[0].GetExport() == langfuseconfig.Key
	}
	first := test("test-a")
	if !went(first) || traced.Load() != 1 {
		t.Fatalf("first Test = %v after %d traces, want it accepted after one trace", first, traced.Load())
	}
	if again := test("test-a"); !proto.Equal(again, first) || traced.Load() != 1 {
		t.Fatalf("Test sent again with its request ID = %v after %d traces, want the first answer after one trace", again, traced.Load())
	}
	if other := test("test-b"); !went(other) || traced.Load() != 2 {
		t.Fatalf("Test with another request ID = %v after %d traces, want a second trace", other, traced.Load())
	}
	if bare := test(""); !went(bare) || traced.Load() != 3 {
		t.Fatalf("Test with no request ID = %v after %d traces, want a third trace", bare, traced.Load())
	}
	if _, err := service.Test(t.Context(), &monitoringv1.TestRequest{Export: "nobody"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Test for an unregistered export = %v, want NotFound", err)
	}
}

// TestWatchSendsOneOverviewPerChange verifies that MonitoringService.Watch sends the overview at once, then exactly one for each change (a
// langfuse setting and a traced turn that opens), and nothing while nothing changes.
func TestWatchSendsOneOverviewPerChange(t *testing.T) {
	cfg, traced, service := langfused(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stream, err := service.Watch(ctx, &monitoringv1.OverviewRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Watch error = %v", err)
	}
	defer stream.Close()
	got := make(chan *monitoringv1.OverviewResponse, 8)
	go func() {
		defer close(got)
		for {
			answer, err := stream.Receive()
			if err != nil {
				return
			}
			got <- answer
		}
	}()
	next := func(after string) *monitoringv1.Export {
		t.Helper()
		select {
		case answer, ok := <-got:
			if !ok {
				t.Fatalf("the watch ended before the overview after %s arrived", after)
			}
			return exported(t, answer)
		case <-time.After(10 * time.Second):
			t.Fatalf("no overview arrived after %s", after)
		}
		return nil
	}

	first := next("the watch opened")
	if first.GetEnabled() || fact(first, "Sample rate") != "100%" || first.GetOpen() != 0 || first.GetHeadline() != "Off" ||
		first.GetMark() != statusv1.Mark_MARK_OFF {
		t.Fatalf("first export = %v, want export off, every message traced and nothing open", first)
	}

	profile := cfg.In("default")
	if err := profile.Set(langfuseconfig.SampleRate, 0.5); err != nil {
		t.Fatal(err)
	}
	sampled := next("the sample rate changed")
	if fact(sampled, "Sample rate") != "50%" || sampled.GetOpen() != 0 {
		t.Fatalf("export after the sample rate changed = %v, want half the messages traced", sampled)
	}

	traced.Prompted(ctx, profile, traces.Of(profile), hooks.Prompt{Session: "session-a", Turn: "turn-a", Message: "Hello."})
	opened := next("a traced turn opened")
	if opened.GetOpen() != 1 || fact(opened, "Sample rate") != "50%" {
		t.Fatalf("export after a traced turn opened = %v, want one open turn", opened)
	}

	select {
	case answer := <-got:
		t.Fatalf("an overview arrived while nothing changed: %v", answer)
	case <-time.After(3 * time.Second):
	}
}

// TestTheExportSaysWhatLangfuseAnswered verifies that a test and a flush are skipped with the reason while the export lacks its keys, that
// a flush sends the ended turns once, that a Langfuse refusal is reported and never counts as skipped, and that the export's mark follows
// what Langfuse answered last: good, bad for rejected keys, a warning for a failure and for an export that is on but cannot run, and off.
func TestTheExportSaysWhatLangfuseAnswered(t *testing.T) {
	var status, traced atomic.Int32
	status.Store(http.StatusOK)
	langfuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		traced.Add(1)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(langfuse.Close)
	cfg, recorder, service := langfused(t)
	profile, ctx := cfg.In("default"), t.Context()
	set := func(key string, value any) {
		t.Helper()
		if err := profile.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	test := func() *monitoringv1.Tried {
		t.Helper()
		answer, err := service.Test(ctx, &monitoringv1.TestRequest{Profile: "default", Export: langfuseconfig.Key})
		if err != nil || len(answer.GetTried()) != 1 {
			t.Fatalf("Test = %v, %v, want a single Langfuse signal", answer, err)
		}
		return answer.GetTried()[0]
	}
	flush := func() *monitoringv1.Flushed {
		t.Helper()
		answer, err := service.Flush(ctx, &monitoringv1.FlushRequest{Profile: "default", Export: langfuseconfig.Key})
		if err != nil || len(answer.GetFlushed()) != 1 || answer.GetFlushed()[0].GetExport() != langfuseconfig.Key {
			t.Fatalf("Flush = %v, %v, want the Langfuse outcome", answer, err)
		}
		return answer.GetFlushed()[0]
	}
	marked := func(when string, want statusv1.Mark) {
		t.Helper()
		answer, err := service.Overview(ctx, &monitoringv1.OverviewRequest{Profile: "default"})
		if err != nil {
			t.Fatal(err)
		}
		if export := exported(t, answer); export.GetMark() != want {
			t.Errorf("%s the export is marked %v (%s), want %v", when, export.GetMark(), export.GetHeadline(), want)
		}
	}
	// talked traces a turn from its message to its end.
	talked := func(turn string) {
		target := traces.Of(profile)
		recorder.Prompted(ctx, profile, target, hooks.Prompt{Session: "session-a", Turn: turn, Message: "Hello."})
		recorder.Ended(ctx, profile, target, hooks.TurnEnded{Session: "session-a", Turn: turn, Completed: true, Reason: "text_response(stop)"})
	}

	set(langfuseconfig.BaseURL, langfuse.URL)
	if tried := test(); tried.GetWent() || !tried.GetSkipped() || !strings.Contains(tried.GetSaid(), "project keys are required") {
		t.Errorf("Test without keys = %v, want it skipped with a list of the missing keys", tried)
	}
	if flushed := flush(); flushed.GetWent() || !flushed.GetSkipped() || flushed.GetSaid() == "" {
		t.Errorf("Flush while the export is off = %v, want it skipped with the reason", flushed)
	}
	marked("off,", statusv1.Mark_MARK_OFF)
	if traced.Load() != 0 {
		t.Fatalf("%d requests went out without keys", traced.Load())
	}

	set(langfuseconfig.PublicKey, publicKey)
	set(langfuseconfig.SecretKey, secretKey)
	if _, err := traces.Switch(profile, true); err != nil {
		t.Fatal(err)
	}
	talked("turn-a")
	if flushed := flush(); !flushed.GetWent() || flushed.GetSkipped() || !strings.HasPrefix(flushed.GetSaid(), "Exported ") || traced.Load() != 1 {
		t.Errorf("Flush after a turn = %v with %d requests, want the turn exported with one", flushed, traced.Load())
	}
	if flushed := flush(); !flushed.GetWent() || flushed.GetSkipped() || flushed.GetSaid() != "No traces were queued for export." ||
		traced.Load() != 1 {
		t.Errorf("Flush with nothing queued = %v with %d requests, want it said and nothing sent", flushed, traced.Load())
	}
	marked("after Langfuse took a turn", statusv1.Mark_MARK_GOOD)

	status.Store(http.StatusUnauthorized)
	talked("turn-b")
	if flushed := flush(); flushed.GetWent() || flushed.GetSkipped() || flushed.GetSaid() == "" {
		t.Errorf("Flush Langfuse refuses = %v, want the refusal", flushed)
	}
	marked("after Langfuse rejected the keys", statusv1.Mark_MARK_BAD)
	status.Store(http.StatusServiceUnavailable)
	if tried := test(); tried.GetWent() || tried.GetSkipped() || !strings.HasPrefix(tried.GetSaid(), "Langfuse did not accept the test trace.") {
		t.Errorf("Test Langfuse cannot take = %v, want the failure and not skipped", tried)
	}
	marked("after a Langfuse failure", statusv1.Mark_MARK_WARN)
	status.Store(http.StatusOK)
	if tried := test(); !tried.GetWent() || tried.GetSkipped() || tried.GetWhere() == "" {
		t.Errorf("Test Langfuse takes = %v, want it accepted with its destination", tried)
	}
	marked("after a test Langfuse took", statusv1.Mark_MARK_GOOD)
	set(langfuseconfig.PublicKey, "")
	marked("on without a key", statusv1.Mark_MARK_WARN)
}
