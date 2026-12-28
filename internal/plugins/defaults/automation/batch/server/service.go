package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/trajectories"
	batchv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
)

// Default page size for batch row listings.
const rowsPage = 200

// service exposes batch RPC endpoints while delegating lifecycle to Batches, which is owned by the runner host.
type service struct {
	config  *config.Config
	batches *Batches
}

// Register creates Batches, registers its Connect service, and returns it for runner, slash command, and HTTP API wiring.
func Register(registry *server.Registry, cfg *config.Config, host *runner.Runner, toolset *tools.Registry, shells *terminal.Terminal,
	kept *trajectories.Registry) *Batches {
	batches := New(cfg, host, toolset, shells, kept.Host())
	registry.Register(service{config: cfg, batches: batches})
	return batches
}

func (s service) Mount(services *connect.Server) {
	batchv1connect.RegisterBatchServiceHandler(services, s)
}

// Guards leaves starting a batch to the user, because a batch sets what its runs may write without asking.
func (s service) Guards() map[string]string {
	return map[string]string{batchv1connect.BatchServiceStartProcedure: server.CanLower}
}

// Reads lists the calls that only read batches, which an agent process may make.
func (s service) Reads() []string {
	return []string{batchv1connect.BatchServiceStartOptionsProcedure, batchv1connect.BatchServiceGetProcedure,
		batchv1connect.BatchServiceRowsProcedure}
}

// Refused gives a batch domain error the Connect code that says what kind of refusal it is.
func Refused(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if errors.Is(err, ErrNoBatch) {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	if errors.Is(err, ErrDown) {
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	if _, ok := errors.AsType[stateError](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	if _, ok := errors.AsType[takenError](err); ok {
		return connect.NewError(connect.CodeAlreadyExists, err.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// protoOptions converts internal Options to protobuf format.
func protoOptions(o Options) *batchv1.Options {
	return &batchv1.Options{Name: o.Name, Dataset: o.Dataset, BatchSize: int32(o.Size), Workers: int32(o.Workers),
		Distribution: o.Distribution, Toolsets: o.Toolsets, Restricted: o.Restricted, MaxTurns: int32(o.Turns), Provider: o.Provider,
		Model: o.Model, Effort: o.Effort, Instructions: o.Instructions, Prefill: o.Prefill, MaxSamples: int32(o.Samples),
		RowTimeout: int32(o.Timeout), Retries: proto.Int32(int32(o.Retries)), RequireReasoning: proto.Bool(o.Reasoning),
		Compress: proto.Bool(o.Compress), Speed: o.Speed, Writable: o.Writable}
}

// optionsOf converts protobuf Options to internal format, taking each unset optional field from defaults. The zero numbers and empty
// texts are left for checked to fill.
func optionsOf(o *batchv1.Options, defaults Options) Options {
	out := Options{Name: o.GetName(), Dataset: o.GetDataset(), Size: int(o.GetBatchSize()), Workers: int(o.GetWorkers()),
		Distribution: o.GetDistribution(), Toolsets: o.GetToolsets(), Restricted: o.GetRestricted(), Turns: int(o.GetMaxTurns()),
		Provider: o.GetProvider(), Model: o.GetModel(), Effort: o.GetEffort(), Instructions: o.GetInstructions(), Prefill: o.GetPrefill(),
		Samples: int(o.GetMaxSamples()), Timeout: int(o.GetRowTimeout()), Retries: defaults.Retries, Reasoning: defaults.Reasoning,
		Compress: defaults.Compress, Speed: o.GetSpeed(), Writable: o.GetWritable()}
	if o.Retries != nil {
		out.Retries = int(o.GetRetries())
	}
	if o.RequireReasoning != nil {
		out.Reasoning = o.GetRequireReasoning()
	}
	if o.Compress != nil {
		out.Compress = o.GetCompress()
	}
	return out
}

// datasetStem is the file name of dataset without its folder and its extension. A batch started without a name is named after it. Both
// slash kinds separate folders, since the client that sent the path may run on another system.
func datasetStem(dataset string) string {
	name := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(dataset), "\\", "/"), "/")
	name = name[strings.LastIndex(name, "/")+1:]
	if dot := strings.LastIndex(name, "."); dot > 0 {
		name = name[:dot]
	}
	return name
}

func protoUsage(u Usage) *batchv1.Usage {
	return &batchv1.Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning,
		ApiCalls: u.Calls, Cost: u.Cost}
}

// StartOptions reads the toolset distributions and the default batch options.
func (s service) StartOptions(ctx context.Context, request *batchv1.StartOptionsRequest) (*batchv1.StartOptionsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &batchv1.StartOptionsResponse{Defaults: protoOptions(Defaults(cfg))}
	for _, d := range Distributions(cfg) {
		out := &batchv1.Distribution{Name: d.Name, Description: d.About, Own: d.Own}
		for _, chance := range d.Chances {
			out.Chances = append(out.Chances, &batchv1.Chance{Toolsets: chance.Entry, Percent: int32(chance.Percent)})
		}
		response.Distributions = append(response.Distributions, out)
	}
	return response, nil
}

func (s service) Get(ctx context.Context, request *batchv1.GetRequest) (*batchv1.GetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	record, err := s.batches.Record(cfg, request.GetName())
	if err != nil {
		return nil, Refused(err)
	}
	task, batch := s.batches.current(cfg, record)
	response := &batchv1.GetResponse{Job: task.Message(), Options: batch.GetOptions(), Log: s.batches.Log(cfg, record), Batch: batch}
	if stats, ok := s.batches.Statistics(cfg, record); ok {
		out := &batchv1.Statistics{AssistantTurns: int32(stats.Turns), WithReasoning: int32(stats.With), WithoutReasoning: int32(stats.Without),
			Discarded: int32(stats.Discarded), DurationSeconds: stats.Seconds, Usage: protoUsage(stats.Usage)}
		for _, tool := range stats.Tools {
			out.Tools = append(out.Tools, &batchv1.ToolStat{Name: tool.Name, Count: int32(tool.Count), Success: int32(tool.Success),
				Failure: int32(tool.Failure), SuccessRate: tool.SuccessRate, FailureRate: tool.FailureRate})
		}
		response.Statistics = out
	}
	return response, nil
}

func (s service) Rows(ctx context.Context, request *batchv1.RowsRequest) (*batchv1.RowsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	limit := int(request.GetLimit())
	if limit <= 0 {
		limit = rowsPage
	}
	rows, total, err := s.batches.Rows(cfg, request.GetName(), request.GetState(), max(int(request.GetOffset()), 0), limit)
	if err != nil {
		return nil, Refused(err)
	}
	response := &batchv1.RowsResponse{Total: int32(total)}
	for _, row := range rows {
		response.Rows = append(response.Rows, &batchv1.Row{Index: int32(row.Index), State: row.State, Session: row.Session, Run: row.Run,
			Attempts: int32(row.Attempts), Error: row.Error, Started: stamp(row.Started), Ended: stamp(row.Ended), Usage: protoUsage(row.Usage),
			Toolsets: row.Toolsets, Completed: row.Completed, Partial: row.Partial, ToolCalls: int32(row.Calls), Prompt: row.Prompt})
	}
	return response, nil
}

// Start begins a batch. A request sent again with the same request ID for the same batch name gets the first answer and does not start a
// second batch.
func (s service) Start(ctx context.Context, request *batchv1.StartRequest) (*batchv1.StartResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + strings.TrimSpace(request.GetOptions().GetName())
	return s.batches.started.Once(ctx, scope, request.GetRequestId(), func() (*batchv1.StartResponse, error) {
		options := optionsOf(request.GetOptions(), Defaults(cfg))
		if strings.TrimSpace(options.Name) == "" {
			options.Name = s.batches.Unused(cfg, datasetStem(options.Dataset))
		}
		record, err := s.batches.Begin(cfg, options)
		if err != nil {
			return nil, Refused(err)
		}
		task, batch := s.batches.current(cfg, record)
		return &batchv1.StartResponse{Job: task.Message(), Batch: batch}, nil
	})
}
