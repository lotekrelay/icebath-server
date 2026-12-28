package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath-server/v2/internal/monitoring/config"
	langfuseconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath-server/v2/internal/status"
)

// signalMedia is the kind of telemetry the images and videos of traced sessions are.
const signalMedia = "media"

func (measures) Name() string {
	return langfuseconfig.Key
}

// Export returns how the profile of cfg exports its traces, and the media they show.
func (m measures) Export(cfg *config.Config) monitoring.Export {
	standing := m.traces.Standing(cfg)
	headline, mark := traces.Headline(standing)
	out := monitoring.Export{Name: langfuseconfig.Key, Title: "Langfuse", Profile: cfg.Profile(), Setting: langfuseconfig.Enabled,
		Enabled: standing.Enabled, On: standing.On, Off: standing.Off, Headline: headline, Health: health(mark),
		Leaves: traces.Leaves(standing.Target), Confirm: traces.Confirm(standing.Target), Said: traces.Said(standing),
		Problems: standing.Problems, Warnings: standing.Warnings, Running: standing.Running, Interval: cfg.GetDuration(langfuseconfig.Interval),
		Timeout: cfg.GetDuration(langfuseconfig.Timeout), Retry: cfg.GetDuration(langfuseconfig.Retry), Open: standing.Open,
		Queued: standing.Waiting, Queue: cfg.GetInt(langfuseconfig.Queue), Retrying: standing.Retrying, Spooled: standing.Spooled}
	out.Deliveries = []monitoring.Delivery{
		{On: standing.On, Compression: monitoringconfig.None, Send: monitoring.Send{Signal: monitoring.SignalTraces, Where: standing.Shown,
			Protocol: monitoringconfig.HTTP, Last: standing.Last, Tried: standing.Tried, Failure: standing.Failure,
			Failures: int(standing.Failures), Sent: standing.Sent, Refused: standing.Refused, Lost: standing.Dropped}},
		{On: standing.On && standing.Media, Compression: monitoringconfig.None, Send: monitoring.Send{Signal: signalMedia,
			Where: standing.Shown, Failures: int(standing.UploadFails), Sent: standing.Uploads, Lost: standing.UploadFails}},
	}
	server := "Your own Langfuse server"
	if standing.Cloud {
		server = "Langfuse Cloud"
	}
	public, secret := "Not set", "Not set"
	if standing.Public != "" {
		public = standing.Public
	}
	if standing.Secret != "" {
		secret = "Set"
	}
	out.Facts = []monitoring.Fact{{Name: "Server", Value: server}, {Name: "Public key", Value: public}, {Name: "Secret key", Value: secret}}
	for _, fact := range traces.Facts(standing.Target) {
		out.Facts = append(out.Facts, monitoring.Fact(fact))
	}
	return out
}

// health returns the export health that a headline mark stands for.
func health(mark status.Mark) monitoring.Health {
	switch mark {
	case status.Good:
		return monitoring.Healthy
	case status.Warn:
		return monitoring.Degraded
	case status.Bad:
		return monitoring.Failing
	}
	return monitoring.Idle
}

// Try sends a content-free test trace to the profile's Langfuse project.
func (m measures) Try(ctx context.Context, cfg *config.Config) []monitoring.Tried {
	target := traces.Of(cfg)
	ok, said, took := m.traces.Tested(ctx, cfg)
	return []monitoring.Tried{{Signal: monitoring.SignalTraces, Where: target.Shown, Protocol: monitoringconfig.HTTP, Went: ok, Said: said,
		Skipped: !ok && (target.Public == "" || target.Secret == "" || len(target.Problems) > 0), Took: took}}
}

// Flush exports the profile's queued and retrying observations at once.
func (m measures) Flush(ctx context.Context, cfg *config.Config) monitoring.Flushed {
	on := traces.Of(cfg).On
	said, failed := m.traces.Flushed(ctx, cfg.Profile())
	return monitoring.Flushed{Went: !failed, Said: said, Skipped: !on}
}

// Listen hears every change in a profile's traces.
func (m measures) Listen(fn func(profile string)) (stop func()) {
	return m.traces.Listen(fn)
}
