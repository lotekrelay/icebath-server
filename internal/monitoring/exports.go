package monitoring

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	monitoringconfig "github.com/lotekrelay/icebath-server/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// sendLimit bounds how long flushing one export waits.
const sendLimit = 30 * time.Second

// unsent is the summary line that lists what the host's exports never send.
const unsent = "Prompts, messages, tool payloads, paths, and user-chosen names are never exported."

// down warns that the service that sends the collector export is stopped, and says how to start it.
const down = "The monitoring service is stopped. Start it with /services up monitoring."

// Health says how an export does at a glance.
type Health int

const (
	// The export is turned off.
	Idle Health = iota
	// The export works, or has nothing against it so far.
	Healthy
	// The export is turned on and paused, or its last delivery failed and is tried again.
	Degraded
	// The export is turned on and what it sends is lost.
	Failing
)

// Export is the state of one way telemetry leaves this server.
type Export struct {
	// Word that names the export in requests and commands, and its name for a person.
	Name, Title string
	// Profile for this state, or empty when the export covers the whole server.
	Profile string
	// Toggle setting that turns the export on and off.
	Setting string
	// Whether the toggle is on, whether telemetry leaves, and why it does not.
	Enabled, On bool
	Off         string
	// Short state for a person, and how it reads at a glance.
	Headline string
	Health   Health
	// Text that says which data leaves this computer and where it goes, the question to ask before the toggle changes, and the summary for
	// a command's answer, with one sentence per line.
	Leaves, Confirm, Said string
	// Problems with the setup, and warnings that do not stop the export.
	Problems, Warnings []string
	// Whether the service that sends the export runs.
	Running bool
	// One entry for each kind of telemetry in the export.
	Deliveries []Delivery
	// Pause between batches, request timeout, and how long a failed batch is retried.
	Interval, Timeout, Retry time.Duration
	// Items still being recorded, items queued for the next batch, the queue's capacity, items that wait for another try, and batches kept
	// on disk.
	Open, Queued, Queue, Retrying, Spooled int
	// Items dropped because the queue was full, when the export counts them apart from Delivery.Lost.
	Dropped int64
	// Facts about the setup that only this export has.
	Facts []Fact
	// How a scraper reads the export, or nil when the server sends the export.
	Scraped *Scraped
}

// Delivery is where an export sends one kind of telemetry and how that goes.
type Delivery struct {
	Send
	// Payload compression (gzip or none).
	Compression string
	// True when falling back to the default local address.
	Standard bool
	// Whether the export carries this kind of telemetry.
	On bool
	// Whether counters are exported as changes since the last export.
	Delta bool
	// Names of the request headers, sorted.
	Headers []string
}

// Fact is one detail about an export's setup, in words for a person.
type Fact struct {
	Name, Value string
}

// Scraped describes how a scraper reads an export.
type Scraped struct {
	// URL the scraper reads, empty while the server listens on no address, and who may read it.
	At, Access string
	// Whether the bearer token exists.
	Token bool
}

// Flushed is the result after one export sent its queued items.
type Flushed struct {
	// Name of the export.
	Export string
	// Whether everything queued was sent, or nothing was queued.
	Went bool
	Said string
	// Whether nothing was tried, because the export is off or its service is stopped.
	Skipped bool
}

// Exporter is a Registrant that adds a separate export. The host lists, watches, tests and flushes it beside the host's exports.
type Exporter interface {
	// Name is the word that names the export in requests and commands.
	Name() string
	// Export returns the export's state for cfg's profile.
	Export(cfg *config.Config) Export
	// Try sends a test for cfg's profile, whether the export is on or off, and returns how each signal went.
	Try(ctx context.Context, cfg *config.Config) []Tried
	// Flush sends the export's queued items for cfg's profile at once.
	Flush(ctx context.Context, cfg *config.Config) Flushed
	// Listen calls fn with a profile whenever the export's state may have changed for it, or with "" when the state may have changed for
	// every profile, until stop is called. fn returns at once. It never calls the exporter, because the exporter may hold locks during the
	// call.
	Listen(fn func(profile string)) (stop func())
}

// Listeners are the functions to call when an export's state may have changed. The zero value is empty and ready to use.
type Listeners struct {
	mu    sync.Mutex
	added int
	told  map[int]func(profile string)
}

// Listen adds fn, which Moved calls until stop is called.
func (l *Listeners) Listen(fn func(profile string)) (stop func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.told == nil {
		l.told = map[int]func(profile string){}
	}
	l.added++
	id := l.added
	l.told[id] = fn
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.told, id)
	}
}

// Moved calls every function added by Listen with profile, "" for every profile.
func (l *Listeners) Moved(profile string) {
	l.mu.Lock()
	if len(l.told) == 0 {
		l.mu.Unlock()
		return
	}
	told := make([]func(profile string), 0, len(l.told))
	for _, fn := range l.told {
		told = append(told, fn)
	}
	l.mu.Unlock()
	for _, fn := range told {
		fn(profile)
	}
}

// Addressed is the server that serves /metrics: the address it listens on, and who to tell when that address changes.
type Addressed interface {
	Serving() (address string, since time.Time)
	Readdressed(fn func()) (stop func())
}

// Behind sets the server that serves /metrics. Without that server, the scrape has no address.
func (m *Monitoring) Behind(server Addressed) {
	m.server = server
}

// served returns the /metrics URL a scraper reads, empty while the server listens on no address.
func (m *Monitoring) served() string {
	if m.server == nil {
		return ""
	}
	at, _ := m.server.Serving()
	return m.ScrapeAt(at)
}

// ErrUnknownExport refuses a request that names an export nobody registered.
var ErrUnknownExport = errors.New("unknown export")

// ErrScraped refuses to test or flush an export a scraper reads.
var ErrScraped = errors.New("export is read by a scraper")

// refusal is a sentence for a person that matches one of the errors above.
type refusal struct {
	said string
	of   error
}

func (r *refusal) Error() string { return r.said }

func (r *refusal) Unwrap() error { return r.of }

// exporters returns the collector export and then every registered one, the first of each name.
func (m *Monitoring) exporters() []Exporter {
	out := []Exporter{collector{monitoring: m}}
	for _, registrant := range m.all() {
		exporter, ok := registrant.(Exporter)
		if !ok || exporter.Name() == monitoringconfig.PrometheusExport ||
			slices.ContainsFunc(out, func(taken Exporter) bool { return taken.Name() == exporter.Name() }) {
			continue
		}
		out = append(out, exporter)
	}
	return out
}

// named returns the exporter called name in any letter case, or every exporter when name is empty.
func (m *Monitoring) named(name string) ([]Exporter, error) {
	all := m.exporters()
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return all, nil
	}
	if name == monitoringconfig.PrometheusExport {
		return nil, &refusal{of: ErrScraped, said: "A scraper reads the Prometheus metrics at " + ScrapePath +
			", so there is nothing to test or flush."}
	}
	names := make([]string, len(all))
	for i, exporter := range all {
		if names[i] = exporter.Name(); names[i] == name {
			return []Exporter{exporter}, nil
		}
	}
	return nil, &refusal{of: ErrUnknownExport, said: "There is no telemetry export called " + name + ". icebath can send through " +
		strs.And(names) + "."}
}

// Exports returns every export in its state for cfg's profile: the collector, the Prometheus scrape, and then the registered exports.
func (m *Monitoring) Exports(cfg *config.Config) []Export {
	var out []Export
	for i, exporter := range m.exporters() {
		out = append(out, exporter.Export(cfg))
		if i == 0 {
			out = append(out, m.scraped())
		}
	}
	return out
}

// Try sends a test through the export called name, or through every export that sends when name is empty.
func (m *Monitoring) Try(ctx context.Context, cfg *config.Config, name string) ([]Tried, error) {
	exporters, err := m.named(name)
	if err != nil {
		return nil, err
	}
	var out []Tried
	for _, exporter := range exporters {
		for _, tried := range exporter.Try(ctx, cfg) {
			tried.Export = exporter.Name()
			out = append(out, tried)
		}
	}
	return out, nil
}

// Flush sends what the export called name, or every export that sends when name is empty, holds queued.
func (m *Monitoring) Flush(ctx context.Context, cfg *config.Config, name string) ([]Flushed, error) {
	exporters, err := m.named(name)
	if err != nil {
		return nil, err
	}
	out := make([]Flushed, 0, len(exporters))
	for _, exporter := range exporters {
		limited, cancel := context.WithTimeout(ctx, sendLimit)
		flushed := exporter.Flush(limited, cfg)
		cancel()
		flushed.Export = exporter.Name()
		out = append(out, flushed)
	}
	return out, nil
}

// Follow calls fn whenever what Exports returns for profile, or the profiles and resource attributes the host exports, may have changed,
// until stop is called. fn returns at once.
func (m *Monitoring) Follow(profile string, fn func()) (stop func()) {
	ours := func(changed string) {
		if changed == "" || changed == profile {
			fn()
		}
	}
	stops := []func(){m.config.FollowProfiles(fn)}
	for _, exporter := range m.exporters() {
		stops = append(stops, exporter.Listen(ours))
	}
	if m.server != nil {
		stops = append(stops, m.server.Readdressed(fn))
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

// collector is the export to an OpenTelemetry collector, which covers the whole server.
type collector struct {
	monitoring *Monitoring
}

func (collector) Name() string {
	return monitoringconfig.CollectorExport
}

func (c collector) Export(*config.Config) Export {
	m := c.monitoring
	plan := m.Plan()
	out := Export{Name: c.Name(), Title: "Collector export", Setting: monitoringconfig.Enabled,
		Enabled: m.config.GetBool(monitoringconfig.Enabled), On: plan.On, Off: plan.Off, Problems: slices.Clone(plan.Problems), Interval: plan.Interval, Timeout: plan.Timeout, Retry: plan.Retry,
		Queue: plan.Queue, Running: m.ending() != nil}
	out.Queued, out.Dropped = m.Queued()
	if issue := m.KeyIssue(); issue != "" {
		out.Warnings = append(out.Warnings, issue)
	}
	if out.On && !out.Running {
		out.Warnings = append(out.Warnings, down)
	}
	sends := m.Sends()
	failing := false
	for _, name := range Signals {
		target := plan.Targets[name]
		delivery := Delivery{Send: Send{Signal: name}, Compression: target.Compression, Standard: target.Standard, On: plan.carries(name),
			Delta: plan.Delta && name == SignalMetrics}
		if i := slices.IndexFunc(sends, func(sent Send) bool { return sent.Signal == name }); i >= 0 {
			delivery.Send = sends[i]
		}
		delivery.Where, delivery.Protocol = target.Shown, target.Protocol
		for header := range target.Headers {
			delivery.Headers = append(delivery.Headers, header)
		}
		slices.Sort(delivery.Headers)
		failing = failing || delivery.On && delivery.Failure != ""
		out.Deliveries = append(out.Deliveries, delivery)
	}
	where := plan.Targets[SignalMetrics].Shown
	switch {
	case out.On && failing:
		out.Headline, out.Health = "On (export failing)", Failing
	case out.On:
		out.Headline, out.Health = "On, exporting to "+where, Healthy
	case out.Enabled:
		out.Headline, out.Health = "On (export paused)", Degraded
	default:
		out.Headline, out.Health = "Off", Idle
	}
	what := plan.kinds() + " of this server are exported to " + where + ". " + unsent
	switch {
	case out.On && !plan.Metrics && !plan.Events && !plan.Spans && !plan.Logs:
		out.Leaves = "Every kind of telemetry is turned off, so nothing is exported."
	case out.On:
		out.Leaves = strs.Capital(what)
	case !out.Enabled:
		out.Leaves = "When enabled, " + what
	default:
		out.Leaves = "Export is paused, so nothing leaves this computer. Once it resumes, " + what
	}
	out.Confirm = "Send the " + plan.kinds() + " of this server to " + where + "?"
	if out.Enabled {
		out.Confirm = "Stop sending the " + plan.kinds() + " of this server to " + where + "?"
	}
	out.Said = c.said(plan, out)
	return out
}

// said summarizes the export for a person, one sentence per line.
func (collector) said(plan Plan, export Export) string {
	lines := []string{plan.Off}
	if plan.On {
		lines[0] = "Export is enabled: metrics every " + strs.Span(plan.Interval) + ", events immediately."
	}
	for _, delivery := range export.Deliveries {
		line := strs.Capital(delivery.Signal) + " to " + delivery.Where + " over " + delivery.Protocol
		switch {
		case !delivery.On:
			line += ": disabled"
		case delivery.Failure != "":
			line += ": failing (" + strings.TrimSuffix(delivery.Failure, ".") + ")"
		case !delivery.Last.IsZero():
			line += ": last accepted at " + delivery.Last.Format(time.DateTime)
		}
		lines = append(lines, line+".")
	}
	lines = append(lines, strs.Count(export.Queued, "event")+" queued, "+strs.Number(float64(export.Dropped))+" dropped due to overflow.")
	lines = append(append(lines, export.Problems...), export.Warnings...)
	return strings.Join(append(lines, unsent), "\n")
}

func (c collector) Try(ctx context.Context, _ *config.Config) []Tried {
	return c.monitoring.Test(ctx)
}

func (c collector) Listen(fn func(profile string)) (stop func()) {
	return c.monitoring.heard.Listen(fn)
}

// Flush asks the export loop to send the queued events now and waits for the outcome. The loop is the only sender, so what fails is
// retried for as long as any other batch.
func (c collector) Flush(ctx context.Context, _ *config.Config) Flushed {
	m := c.monitoring
	plan := m.Plan()
	if !plan.On {
		return Flushed{Skipped: true, Said: plan.Off}
	}
	ended := m.ending()
	if ended == nil {
		return Flushed{Skipped: true, Said: down}
	}
	late := Flushed{Said: "The collector has not answered yet. icebath keeps sending the queued events."}
	asked := make(chan Flushed, 1)
	select {
	case m.flushes <- asked:
	case <-ended:
		return Flushed{Skipped: true, Said: down}
	case <-ctx.Done():
		return late
	}
	select {
	case flushed := <-asked:
		return flushed
	case <-ctx.Done():
		return late
	}
}

// emptied says how sending the queued events went.
func emptied(plan Plan, sent int, err error) Flushed {
	said := "Sent " + strs.Count(sent, "event") + " to the collector."
	switch {
	case !plan.On:
		return Flushed{Skipped: true, Said: plan.Off}
	case err != nil && sent == 0:
		return Flushed{Said: strs.Full(err.Error())}
	case err != nil:
		return Flushed{Said: said + " " + strs.Full(err.Error())}
	case sent == 0:
		return Flushed{Went: true, Said: "No events were queued for the collector."}
	}
	return Flushed{Went: true, Said: said}
}

// ending returns the channel closed when the export loop that runs now ends, nil while none runs.
func (m *Monitoring) ending() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ended
}

// carries reports whether plan exports signal.
func (p Plan) carries(signal string) bool {
	switch signal {
	case SignalMetrics:
		return p.Metrics
	case SignalLogs:
		return p.Events || p.Logs
	}
	return p.Spans
}

// kinds lists what plan exports, in words, and says telemetry when every kind is turned off.
func (p Plan) kinds() string {
	var kinds []string
	if p.Metrics {
		kinds = append(kinds, "metrics")
	}
	if p.Events || p.Spans {
		kinds = append(kinds, "events")
	}
	if p.Logs {
		kinds = append(kinds, "logged warnings and errors")
	}
	if len(kinds) == 0 {
		return "telemetry"
	}
	return strs.And(kinds)
}

// scraped returns the state of the metrics a Prometheus scraper reads at /metrics.
func (m *Monitoring) scraped() Export {
	cfg := m.config
	at, access, on := m.served(), cfg.GetString(monitoringconfig.Access), cfg.GetBool(monitoringconfig.Scrape)
	out := Export{Name: monitoringconfig.PrometheusExport, Title: "Prometheus", Setting: monitoringconfig.Scrape, Enabled: on, On: on,
		Running:    true,
		Deliveries: []Delivery{{Send: Send{Signal: SignalMetrics, Where: at, Protocol: "http"}, On: on}},
		Scraped:    &Scraped{At: at, Access: access, Token: cfg.Getenv(monitoringconfig.TokenVariable) != ""}}
	where := at
	if where == "" {
		where = ScrapePath + " on the icebath server"
	}
	what := "this server's metrics are served at " + where + " (" + admitted(access) + ")."
	if on {
		out.Headline, out.Health, out.Leaves = "On, served at "+where, Healthy, strs.Capital(what)+" "+unsent
		out.Confirm = "Stop serving this server's metrics at " + where + "?"
		out.Said = strs.Capital(what) + "\n" + unsent
		return out
	}
	out.Off = "Prometheus metrics are disabled. Enable scraping in /settings monitoring to serve them."
	out.Headline, out.Leaves = "Off", "When enabled, "+what+" "+unsent
	out.Confirm = "Serve this server's metrics at " + where + " (" + admitted(access) + ")?"
	out.Said = out.Off
	return out
}

// admitted describes who a /metrics access mode lets read the metrics.
func admitted(access string) string {
	switch access {
	case monitoringconfig.Open:
		return "open to anyone who can reach the server"
	case monitoringconfig.Local:
		return "open locally, token required remotely"
	}
	return "token required"
}
