package server

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath-server/v2/internal/monitoring/config"
	monitoringv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/monitoring/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/monitoring/v1/monitoringv1connect"
)

// TestTestAnswersARepeatOnce verifies that a test export sent again with the same request ID gets the first answer and sends nothing
// again, and that another request ID, and none, send again: each send that is tried is recorded as the signal's latest attempt.
func TestTestAnswersARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	// Nothing listens on port 1, so every send is tried and refused at once.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	svc := &service{config: cfg, monitoring: monitoring.New(cfg)}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	tried := func() time.Time {
		var latest time.Time
		for _, sent := range svc.monitoring.Sends() {
			if sent.Tried.After(latest) {
				latest = sent.Tried
			}
		}
		return latest
	}
	send := func(id string) (*monitoringv1.TestResponse, error) {
		return svc.Test(context.Background(), &monitoringv1.TestRequest{RequestId: id})
	}
	first, err := send("request-a")
	attempt := tried()
	if err != nil || attempt.IsZero() {
		t.Fatalf("Test = %v, %v, want a send tried", first, err)
	}
	if again, err := send("request-a"); err != nil || !proto.Equal(first, again) || !tried().Equal(attempt) {
		t.Errorf("Test sent again with its request ID = %v, %v, want the first answer and no send tried", again, err)
	}
	for _, id := range []string{"request-b", ""} {
		before := tried()
		if _, err := send(id); err != nil || !tried().After(before) {
			t.Errorf("Test with request ID %q = %v, want a send tried again", id, err)
		}
	}
}

// queued is an export of a plugin whose flush answers with flushed.
type queued struct {
	name    string
	flushed monitoring.Flushed
}

func (queued) Metrics() []monitoring.Metric { return nil }

func (q queued) Name() string { return q.name }

func (q queued) Export(cfg *config.Config) monitoring.Export {
	return monitoring.Export{Name: q.name, Title: q.name, Profile: cfg.Profile()}
}

func (queued) Try(context.Context, *config.Config) []monitoring.Tried { return nil }

func (q queued) Flush(_ context.Context, cfg *config.Config) monitoring.Flushed {
	flushed := q.flushed
	flushed.Said += " (" + cfg.Profile() + ")"
	return flushed
}

func (queued) Listen(func(profile string)) (stop func()) { return func() {} }

// TestFlushAnswersForEveryExport verifies that MonitoringService.Flush answers with the outcome of every export for the profile it
// names, a failed one beside the others, that a named export is flushed alone, and that an unknown export, a scraped export and an
// unknown profile are refused with the codes the contract gives.
func TestFlushAnswersForEveryExport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(monitoringconfig.ExportVariable, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	svc := &service{config: cfg, monitoring: monitoring.New(cfg)}
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	svc.monitoring.Register(queued{name: "failing", flushed: monitoring.Flushed{Said: "Refused"}})
	svc.monitoring.Register(queued{name: "working", flushed: monitoring.Flushed{Went: true, Said: "Sent"}})

	working := &monitoringv1.Flushed{Export: "working", Went: true, Said: "Sent (work)"}
	want := &monitoringv1.FlushResponse{Flushed: []*monitoringv1.Flushed{
		{Export: monitoringconfig.CollectorExport, Skipped: true, Said: svc.monitoring.Plan().Off},
		{Export: "failing", Said: "Refused (work)"}, working}}
	if got, err := svc.Flush(t.Context(), &monitoringv1.FlushRequest{Profile: "work"}); err != nil || !proto.Equal(got, want) {
		t.Errorf("Flush = %v, %v, want %v", got, err, want)
	}
	want = &monitoringv1.FlushResponse{Flushed: []*monitoringv1.Flushed{working}}
	if got, err := svc.Flush(t.Context(), &monitoringv1.FlushRequest{Profile: "work", Export: "working"}); err != nil ||
		!proto.Equal(got, want) {
		t.Errorf("Flush of one export = %v, %v, want %v", got, err, want)
	}
	for _, c := range []struct {
		request *monitoringv1.FlushRequest
		code    connect.Code
	}{
		{&monitoringv1.FlushRequest{Export: "nobody"}, connect.CodeNotFound},
		{&monitoringv1.FlushRequest{Export: monitoringconfig.PrometheusExport}, connect.CodeFailedPrecondition},
		{&monitoringv1.FlushRequest{Profile: "missing"}, connect.CodeNotFound},
	} {
		if got, err := svc.Flush(t.Context(), c.request); connect.CodeOf(err) != c.code {
			t.Errorf("Flush of %v = %v, %v, want the code %v", c.request, got, err, c.code)
		}
	}
}

// counted is an export of a plugin that holds as many events as held says.
type counted struct {
	queued
	held  atomic.Int64
	heard monitoring.Listeners
}

func (c *counted) Export(*config.Config) monitoring.Export {
	return monitoring.Export{Name: "counted", Title: "Counted", Queued: int(c.held.Load())}
}

func (c *counted) Listen(fn func(profile string)) (stop func()) { return c.heard.Listen(fn) }

// TestWatchSendsTheOverviewWhenItChanges verifies that MonitoringService.Watch sends the overview at once and again once an export says it
// changed, with what that export holds by then.
func TestWatchSendsTheOverviewWhenItChanges(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	svc := &service{config: cfg, monitoring: monitoring.New(cfg)}
	export := &counted{queued: queued{name: "counted"}}
	svc.monitoring.Register(export)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	services := connect.NewServer()
	svc.Mount(services)
	client := monitoringv1connect.NewMonitoringServiceClient(connect.NewClient(connectinprocess.New(services)))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := client.Watch(ctx, &monitoringv1.OverviewRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	holds := func() int32 {
		t.Helper()
		overview, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		for _, one := range overview.GetExports() {
			if one.GetName() == "counted" {
				return one.GetQueued()
			}
		}
		t.Fatalf("overview = %v, want the export of the plugin", overview)
		return 0
	}
	if got := holds(); got != 0 {
		t.Fatalf("the first overview holds %d events, want 0", got)
	}
	export.held.Store(3)
	export.heard.Moved("default")
	if got := holds(); got != 3 {
		t.Errorf("the overview after a change holds %d events, want 3", got)
	}
}
