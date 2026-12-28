package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath-server/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	monitoringv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/monitoring/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/monitoring/v1/monitoringv1connect"
	statusv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/status/v1"
)

type service struct {
	config     *config.Config
	monitoring *monitoring.Monitoring

	// Answers of the Test requests that carried a request ID
	tested server.Receipts[*monitoringv1.TestResponse]
}

func Register(host *server.Server, cfg *config.Config, mo *monitoring.Monitoring) {
	host.Register(&service{config: cfg, monitoring: mo})
}

func (s *service) Mount(services *connect.Server) {
	monitoringv1connect.RegisterMonitoringServiceHandler(services, s)
}

// Guards keeps making a /metrics token to the user: it saves a new key to the server's metrics and hands it to the caller, as a
// ConfigService write of the token variable needs CanLower.
func (s *service) Guards() map[string]string {
	return map[string]string{
		monitoringv1connect.MonitoringServiceTokenProcedure: server.CanLower,
	}
}

// Reads lists the procedures that an agent process may call. They only read the exports' state and do not return a secret. Addresses are
// redacted, headers are listed without their values, and the scrape token is reported only as present or not.
func (s *service) Reads() []string {
	return []string{monitoringv1connect.MonitoringServiceOverviewProcedure, monitoringv1connect.MonitoringServiceWatchProcedure}
}

// Routes exposes /metrics using monitoring's own access-control settings.
func (s *service) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
	mux.HandleFunc(monitoring.ScrapePath, s.monitoring.Serve)
}

func (s *service) Overview(ctx context.Context, request *monitoringv1.OverviewRequest) (*monitoringv1.OverviewResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.overview(ctx, cfg), nil
}

// Watch streams the overview at once and again whenever it differs from the last one sent. It hears every export, the settings and the
// server's address, and builds the overview again once the changes settled for a second.
func (s *service) Watch(ctx context.Context, request *monitoringv1.OverviewRequest,
	out monitoringv1connect.MonitoringServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	moved := newChanges()
	defer moved.stop()
	defer s.monitoring.Follow(cfg.Profile(), moved.heard)()
	var last *monitoringv1.OverviewResponse
	for {
		now := s.overview(ctx, cfg)
		if !proto.Equal(now, last) {
			if err := out.Send(now); err != nil {
				return err
			}
			last = now
		}
		select {
		case <-ctx.Done():
			return nil
		case <-moved.woke:
		}
	}
}

// overview describes every export for cfg's profile, and what the server exports about itself. The response has the IDs for the profiles
// that the caller in ctx reaches.
func (s *service) overview(ctx context.Context, cfg *config.Config) *monitoringv1.OverviewResponse {
	mo := s.monitoring
	response := &monitoringv1.OverviewResponse{Kind: string(mo.Purpose())}
	for _, export := range mo.Exports(cfg) {
		response.Exports = append(response.Exports, exported(export))
	}
	attributes, unsent := mo.Resource()
	response.Unsent = unsent
	for _, attribute := range attributes {
		response.Resource = append(response.Resource, &monitoringv1.Attribute{Key: attribute.Key, Value: attribute.Value})
		switch attribute.Key {
		case "icebath.install.id":
			response.Ids = append(response.Ids, &monitoringv1.Id{What: "This install", Id: attribute.Value})
		case "service.instance.id":
			response.Ids = append(response.Ids, &monitoringv1.Id{What: "This process", Id: attribute.Value})
		}
	}
	names, _ := profile.Names(s.config)
	reaches, scoped := server.Scoped(ctx)
	for _, name := range names {
		if scoped && !reaches(name) {
			continue
		}
		response.Ids = append(response.Ids, &monitoringv1.Id{What: "Profile " + name, Id: mo.Opaque(name)})
	}
	return response
}

// marks maps how an export does to its wire value, built on first use.
var marks = sync.OnceValue(func() map[monitoring.Health]statusv1.Mark {
	return map[monitoring.Health]statusv1.Mark{monitoring.Idle: statusv1.Mark_MARK_OFF, monitoring.Healthy: statusv1.Mark_MARK_GOOD,
		monitoring.Degraded: statusv1.Mark_MARK_WARN, monitoring.Failing: statusv1.Mark_MARK_BAD}
})

// stamp converts a time to a protobuf Timestamp, or returns nil when the time is zero.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// exported converts the state of an export to its message.
func exported(export monitoring.Export) *monitoringv1.Export {
	out := &monitoringv1.Export{Name: export.Name, Title: export.Title, Profile: export.Profile, Setting: export.Setting, Enabled: export.Enabled,
		On: export.On, Off: export.Off, Headline: export.Headline, Mark: marks()[export.Health], Leaves: export.Leaves, Confirm: export.Confirm,
		Said: export.Said, Problems: export.Problems, Warnings: export.Warnings, Running: export.Running, Open: int32(export.Open),
		Queued: int32(export.Queued), Queue: int32(export.Queue), Retrying: int32(export.Retrying), Spooled: int32(export.Spooled),
		Dropped: export.Dropped}
	for _, delivery := range export.Deliveries {
		out.Signals = append(out.Signals, &monitoringv1.Signal{Name: delivery.Signal, Where: delivery.Where, Protocol: delivery.Protocol,
			Compression: delivery.Compression, Standard: delivery.Standard, Sent: delivery.On, Last: stamp(delivery.Last),
			Tried: stamp(delivery.Tried), Failure: delivery.Failure, Failures: int32(delivery.Failures), Taken: delivery.Sent,
			Refused: delivery.Refused, Lost: delivery.Lost, Headers: delivery.Headers, Delta: delivery.Delta})
	}
	for _, fact := range export.Facts {
		out.Facts = append(out.Facts, &monitoringv1.Fact{Name: fact.Name, Value: fact.Value})
	}
	if scraped := export.Scraped; scraped != nil {
		out.Scrape = &monitoringv1.Scrape{At: scraped.At, Access: scraped.Access, Token: scraped.Token}
		return out
	}
	out.Interval, out.Timeout, out.Retry = durationpb.New(export.Interval), durationpb.New(export.Timeout), durationpb.New(export.Retry)
	return out
}

func (s *service) Measures(ctx context.Context, request *monitoringv1.MeasuresRequest) (*monitoringv1.MeasuresResponse, error) {
	word := strings.ToLower(strings.TrimSpace(request.GetWord()))
	response := &monitoringv1.MeasuresResponse{}
	for _, measure := range s.monitoring.Measure(ctx) {
		if word != "" && !strings.Contains(measure.Name, word) {
			continue
		}
		out := &monitoringv1.Measure{Name: measure.Name, About: measure.About, Unit: measure.Unit, Kind: measure.Kind.String()}
		for _, sample := range measure.Points {
			out.Points = append(out.Points, &monitoringv1.Point{Labels: s.labels(sample.Labels), Value: sample.Value, Buckets: sample.Buckets,
				Bounds: sample.Bounds, Sum: sample.Sum})
		}
		response.Measures = append(response.Measures, out)
	}
	return response, nil
}

// labels converts internal Pairs into proto Labels with local and exported values.
func (s *service) labels(pairs []monitoring.Pair) []*monitoringv1.Label {
	out := make([]*monitoringv1.Label, 0, len(pairs))
	for _, pair := range pairs {
		out = append(out, &monitoringv1.Label{Name: pair.Name, Value: pair.Value, Sent: s.monitoring.Leaving(pair)})
	}
	return out
}

func (s *service) Events(context.Context, *monitoringv1.EventsRequest) (*monitoringv1.EventsResponse, error) {
	response := &monitoringv1.EventsResponse{}
	for _, told := range s.monitoring.Recent() {
		event := &monitoringv1.Event{Name: told.Name, Severity: told.Severity.String(), Cause: string(told.Cause), Labels: s.labels(told.Labels),
			At: timestamppb.New(told.At)}
		for _, n := range told.Values {
			event.Values = append(event.Values, &monitoringv1.Value{Name: n.Name, Value: n.Value})
		}
		response.Events = append(response.Events, event)
	}
	return response, nil
}

func (s *service) Test(ctx context.Context, request *monitoringv1.TestRequest) (*monitoringv1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.tested.Once(ctx, cfg.Profile()+"\x00"+request.GetExport(), key, func() (*monitoringv1.TestResponse, error) {
		// A test a request with a request ID started sends every signal when its caller leaves, so the request sent again gets the answer.
		ctx := ctx
		if key != "" {
			ctx = context.WithoutCancel(ctx)
		}
		all, err := s.monitoring.Try(ctx, cfg, request.GetExport())
		if err != nil {
			return nil, unnamed(err)
		}
		response := &monitoringv1.TestResponse{}
		for _, tried := range all {
			response.Tried = append(response.Tried, &monitoringv1.Tried{Export: tried.Export, Signal: tried.Signal, Where: tried.Where,
				Protocol: tried.Protocol, Went: tried.Went, Said: tried.Said, Skipped: tried.Skipped, Took: durationpb.New(tried.Took)})
		}
		return response, nil
	})
}

func (s *service) Flush(ctx context.Context, request *monitoringv1.FlushRequest) (*monitoringv1.FlushResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	all, err := s.monitoring.Flush(ctx, cfg, request.GetExport())
	if err != nil {
		return nil, unnamed(err)
	}
	response := &monitoringv1.FlushResponse{}
	for _, flushed := range all {
		response.Flushed = append(response.Flushed, &monitoringv1.Flushed{Export: flushed.Export, Went: flushed.Went, Said: flushed.Said,
			Skipped: flushed.Skipped})
	}
	return response, nil
}

// unnamed adds a Connect code to the error for a request with an unknown export, or with an export that cannot send.
func unnamed(err error) error {
	if errors.Is(err, monitoring.ErrUnknownExport) {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Token(ctx context.Context, _ *monitoringv1.TokenRequest) (*monitoringv1.TokenResponse, error) {
	// The token opens /metrics, which describes every profile this server hosts, so a connection held to one profile is not handed it.
	if _, scoped := server.Scoped(ctx); scoped {
		return nil, connect.NewError(connect.CodePermissionDenied, "The /metrics token opens the metrics of every profile on this server, "+
			"so only an icebath client connected for every profile can make one.")
	}
	token, err := s.monitoring.Token()
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Failed to save /metrics token: "+err.Error()+".")
	}
	return &monitoringv1.TokenResponse{Token: token, Variable: monitoringconfig.TokenVariable}, nil
}
