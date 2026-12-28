package monitoring

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	monitoringconfig "github.com/lotekrelay/icebath-server/v2/internal/monitoring/config"
)

func TestTestLeavesExportQueueUnchanged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	mo := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	mo.opening()
	mo.taken(true, true, 100)
	mo.Tell(Event{Name: Tested})
	before, _ := mo.Queued()
	if before != 1 {
		t.Fatalf("Queued() after Tell = %d, want 1", before)
	}
	mo.Test(context.Background())
	after, _ := mo.Queued()
	if after != before {
		t.Fatalf("Queued() after Test = %d, want %d", after, before)
	}
}

// flushable returns a host over settings of its own, which export to address when it is not empty.
func flushable(t *testing.T, address string) (*Monitoring, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(monitoringconfig.ExportVariable, "")
	t.Setenv("OTEL_SDK_DISABLED", "")
	if address != "" {
		t.Setenv(monitoringconfig.ExportVariable, "true")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", address)
	}
	cfg := config.New(dir)
	mo := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return mo, cfg
}

// sender is an export of a plugin that answers a flush with flushed and records what it was asked with.
type sender struct {
	name     string
	flushed  Flushed
	profiles []string
	bounded  bool
}

func (*sender) Metrics() []Metric { return nil }

func (s *sender) Name() string { return s.name }

func (s *sender) Export(cfg *config.Config) Export {
	return Export{Name: s.name, Title: s.name, Profile: cfg.Profile()}
}

func (*sender) Try(context.Context, *config.Config) []Tried { return nil }

func (s *sender) Flush(ctx context.Context, cfg *config.Config) Flushed {
	_, s.bounded = ctx.Deadline()
	s.profiles = append(s.profiles, cfg.Profile())
	return s.flushed
}

func (*sender) Listen(func(profile string)) (stop func()) { return func() {} }

// measured is a registrant that brings no export.
type measured struct{}

func (measured) Metrics() []Metric { return nil }

// TestFlushReportsEveryExport verifies that a flush of no named export reaches every export that sends, each for the profile asked about
// and under a time limit, that the answer names every one in order with its own outcome when one of them fails, that a named flush
// reaches that export alone in any letter case, and that a scraped and an unknown export are refused before anything is sent.
func TestFlushReportsEveryExport(t *testing.T) {
	mo, cfg := flushable(t, "")
	failing := &sender{name: "failing", flushed: Flushed{Export: "misnamed", Said: "The service refused the batch."}}
	working := &sender{name: "working", flushed: Flushed{Went: true, Said: "Sent 2 traces."}}
	taken := &sender{name: monitoringconfig.CollectorExport, flushed: Flushed{Went: true, Said: "Not the collector."}}
	for _, registrant := range []Registrant{failing, measured{}, working, taken} {
		mo.Register(registrant)
	}

	all, err := mo.Flush(t.Context(), cfg, "")
	want := []Flushed{
		{Export: monitoringconfig.CollectorExport, Skipped: true, Said: mo.Plan().Off},
		{Export: "failing", Said: "The service refused the batch."},
		{Export: "working", Went: true, Said: "Sent 2 traces."},
	}
	if err != nil || !slices.Equal(all, want) {
		t.Fatalf("Flush of every export = %+v, %v, want %+v", all, err, want)
	}
	if !failing.bounded || !working.bounded {
		t.Error("an export was flushed without a time limit")
	}
	if all, err := mo.Flush(t.Context(), cfg, " Working "); err != nil || !slices.Equal(all, want[2:]) {
		t.Errorf("Flush of one export = %+v, %v, want %+v", all, err, want[2:])
	}
	for name, refused := range map[string]error{monitoringconfig.PrometheusExport: ErrScraped, "nobody": ErrUnknownExport} {
		if all, err := mo.Flush(t.Context(), cfg, name); !errors.Is(err, refused) || len(all) > 0 {
			t.Errorf("Flush of %s = %+v, %v, want %v", name, all, err, refused)
		}
	}
	if _, err := mo.Flush(t.Context(), cfg, "nobody"); err == nil || !strings.Contains(err.Error(), "collector, failing and working") {
		t.Errorf("Flush of an unknown export = %v, want the exports it can flush named", err)
	}
	profile := cfg.Profile()
	if !slices.Equal(failing.profiles, []string{profile}) || !slices.Equal(working.profiles, []string{profile, profile}) ||
		len(taken.profiles) > 0 {
		t.Errorf("flushed for profiles %v, %v and %v, want one for the failing export, two for the working one and none for the one "+
			"whose name is taken", failing.profiles, working.profiles, taken.profiles)
	}
}

// TestFlushEmptiesTheCollectorsQueue verifies that a flush of the collector export hands the queued events to the export loop, which
// sends them at once and answers with the outcome: sent, refused by the collector, or not answered in time. While the loop does not run
// the flush is skipped and says how to start the service.
func TestFlushEmptiesTheCollectorsQueue(t *testing.T) {
	var logs atomic.Int64
	var refuses atomic.Bool
	entered, held := make(chan struct{}), make(chan struct{})
	var first sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(func() {
			close(entered)
			<-held
		})
		if r.URL.Path == "/v1/logs" {
			logs.Add(1)
		}
		if refuses.Load() {
			http.Error(w, "", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	release := sync.OnceFunc(func() { close(held) })
	defer release()
	mo, cfg := flushable(t, server.URL)
	flush := func(ctx context.Context) Flushed {
		t.Helper()
		all, err := mo.Flush(ctx, cfg, monitoringconfig.CollectorExport)
		if err != nil || len(all) != 1 || all[0].Export != monitoringconfig.CollectorExport {
			t.Fatalf("Flush = %+v, %v, want one answer for the collector", all, err)
		}
		return all[0]
	}
	if got := flush(t.Context()); !got.Skipped || got.Went || got.Said != down {
		t.Errorf("Flush while the service is stopped = %+v, want it skipped with %q", got, down)
	}

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- mo.Run(ctx) }()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the export loop sent nothing to the collector")
	}
	// The loop waits for the collector's answer, so nothing takes the request of a caller that already left.
	left, leave := context.WithCancel(t.Context())
	leave()
	if got := flush(left); got.Went || got.Skipped || !strings.Contains(got.Said, "has not answered yet") {
		t.Errorf("Flush while the collector does not answer = %+v, want it to say so", got)
	}
	release()

	if got := flush(t.Context()); !got.Went {
		t.Errorf("Flush = %+v, want it to go through", got)
	}
	before := logs.Load()
	mo.Tell(Event{Name: Tested})
	if got := flush(t.Context()); !got.Went || got.Skipped {
		t.Errorf("Flush with an event queued = %+v, want it sent", got)
	}
	if queued, _ := mo.Queued(); queued != 0 || logs.Load() != before+1 {
		t.Errorf("after Flush %d events are queued and the collector got %d new log batches, want 0 and 1", queued, logs.Load()-before)
	}
	refuses.Store(true)
	mo.Tell(Event{Name: Tested})
	if got := flush(t.Context()); got.Went || got.Skipped || !strings.Contains(got.Said, "400") {
		t.Errorf("Flush the collector refuses = %+v, want the refusal", got)
	}

	cancel()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if got := flush(t.Context()); !got.Skipped || got.Said != down {
		t.Errorf("Flush after the service stopped = %+v, want it skipped with %q", got, down)
	}
}

// TestEmptiedSaysHowTheQueueWent verifies the outcome a flush reports for the events the collector took and the failure it met.
func TestEmptiedSaysHowTheQueueWent(t *testing.T) {
	refused := errors.New("Collector returned 400 Bad Request.")
	for name, c := range map[string]struct {
		plan Plan
		sent int
		err  error
		want Flushed
	}{
		"turned off": {plan: Plan{Off: "Export is off."}, want: Flushed{Skipped: true, Said: "Export is off."}},
		"nothing":    {plan: Plan{On: true}, want: Flushed{Went: true, Said: "No events were queued for the collector."}},
		"all":        {plan: Plan{On: true}, sent: 2, want: Flushed{Went: true, Said: "Sent 2 events to the collector."}},
		"none":       {plan: Plan{On: true}, err: refused, want: Flushed{Said: "Collector returned 400 Bad Request."}},
		"some": {plan: Plan{On: true}, sent: 1, err: refused,
			want: Flushed{Said: "Sent 1 event to the collector. Collector returned 400 Bad Request."}},
	} {
		if got := emptied(c.plan, c.sent, c.err); got != c.want {
			t.Errorf("%s: emptied = %+v, want %+v", name, got, c.want)
		}
	}
}

// listener is the server that serves /metrics at address, and tells whoever asked when address changes.
type listener struct {
	Listeners
	address string
}

func (l *listener) Serving() (address string, since time.Time) { return l.address, time.Time{} }

func (l *listener) Readdressed(fn func()) (stop func()) { return l.Listen(func(string) { fn() }) }

// moving is a sender that tells its listeners when its export changes.
type moving struct {
	sender
	heard Listeners
}

func (m *moving) Listen(fn func(profile string)) (stop func()) { return m.heard.Listen(fn) }

// TestFollowHearsWhatExportsReturns verifies that Exports lists the collector, the Prometheus scrape and then the registered exports, and
// that Follow hears a change of any of them and of the server's address, but none of another profile and none once it was stopped.
func TestFollowHearsWhatExportsReturns(t *testing.T) {
	mo, cfg := flushable(t, "")
	plugin, server := &moving{sender: sender{name: "plugin"}}, &listener{}
	mo.Register(plugin)
	mo.Behind(server)
	var names []string
	for _, export := range mo.Exports(cfg) {
		names = append(names, export.Name)
	}
	if want := []string{monitoringconfig.CollectorExport, monitoringconfig.PrometheusExport, "plugin"}; !slices.Equal(names, want) {
		t.Fatalf("Exports = %q, want %q", names, want)
	}
	if scraped := mo.Exports(cfg)[1]; scraped.On || scraped.Scraped == nil || scraped.Scraped.At != "" || scraped.Health != Idle {
		t.Errorf("scrape of a server that listens nowhere = %+v, want it off without an address", scraped)
	}
	server.address = "127.0.0.1:7433"
	if scraped := mo.Exports(cfg)[1]; scraped.Scraped == nil || !strings.Contains(scraped.Scraped.At, "127.0.0.1:7433"+ScrapePath) {
		t.Errorf("scrape of a server that listens = %+v, want its address", scraped)
	}

	// The settings are watched in the background, which hears nothing while no setting changes, so the count is atomic.
	var told atomic.Int64
	stop := mo.Follow(cfg.Profile(), func() { told.Add(1) })
	for _, c := range []struct {
		name  string
		moved func()
		tells bool
	}{
		{"the collector", func() { mo.heard.Moved("") }, true},
		{"the plugin for this profile", func() { plugin.heard.Moved(cfg.Profile()) }, true},
		{"the plugin for every profile", func() { plugin.heard.Moved("") }, true},
		{"the plugin for another profile", func() { plugin.heard.Moved("work") }, false},
		{"the address", func() { server.Moved("") }, true},
	} {
		before := told.Load()
		c.moved()
		if (told.Load() > before) != c.tells {
			t.Errorf("a change of %s was heard %d times, want it heard %t", c.name, told.Load()-before, c.tells)
		}
	}
	stop()
	before := told.Load()
	mo.heard.Moved("")
	plugin.heard.Moved("")
	server.Moved("")
	if told.Load() != before {
		t.Errorf("Follow heard %d changes after it was stopped", told.Load()-before)
	}
}
