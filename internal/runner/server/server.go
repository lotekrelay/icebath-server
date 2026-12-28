package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

type service struct {
	config *config.Config
	runner *runner.Runner
	// Answers to resends and service controls with a request ID. A repeat with the same ID gets the first answer, so it does not send a
	// delivery or control a service twice
	resent     server.Receipts[*runnerv1.ResendResponse]
	controlled server.Receipts[*runnerv1.ControlResponse]
	// Answers to cancels, drops and revives with a request ID. A repeat with the same ID gets the first answer. Without that answer, it
	// would find that the run already ended, that the delivery already settled or that the destination was already revived
	cancelled server.Receipts[*runnerv1.CancelResponse]
	dropped   server.Receipts[*runnerv1.DropResponse]
	revived   server.Receipts[*runnerv1.ReviveResponse]
	// Answers to stops, resumes and removals of background jobs with a request ID. A repeat with the same ID gets the first answer. Without
	// that answer, it would find that the job was already stopped, running or gone
	stoppedJobs server.Receipts[*runnerv1.StopJobResponse]
	resumedJobs server.Receipts[*runnerv1.ResumeJobResponse]
	removedJobs server.Receipts[*runnerv1.RemoveJobResponse]
}

func Register(host *server.Server, cfg *config.Config, rn *runner.Runner) {
	host.Register(&service{config: cfg, runner: rn})
}

func (s *service) Mount(services *connect.Server) {
	runnerv1connect.RegisterRunnerServiceHandler(services, s)
}

// Reads lists the calls that an agent process may make, which only read runs, deliveries, services and background jobs. Such a process sees
// only the background jobs from services that allow it (runner.Worker.AgentReads).
func (s *service) Reads() []string {
	return []string{runnerv1connect.RunnerServiceListProcedure, runnerv1connect.RunnerServiceWatchProcedure,
		runnerv1connect.RunnerServiceTargetsProcedure, runnerv1connect.RunnerServiceCheckProcedure,
		runnerv1connect.RunnerServiceServicesProcedure, runnerv1connect.RunnerServiceWatchServicesProcedure,
		runnerv1connect.RunnerServiceWaitProcedure, runnerv1connect.RunnerServiceAttemptsProcedure,
		runnerv1connect.RunnerServiceRunOfProcedure, runnerv1connect.RunnerServiceRunsProcedure,
		runnerv1connect.RunnerServiceDeliveriesProcedure, runnerv1connect.RunnerServiceDeadTargetsProcedure,
		runnerv1connect.RunnerServiceJobsProcedure, runnerv1connect.RunnerServiceWatchJobsProcedure,
		runnerv1connect.RunnerServiceFollowJobProcedure}
}

// Demands lists the calls that need a capability when a service says that they lower a protection (runner.Worker.HoldsTask, HoldsUnit).
func (s *service) Demands() map[string]string {
	return map[string]string{
		runnerv1connect.RunnerServiceControlProcedure:   server.CanLower,
		runnerv1connect.RunnerServiceStopJobProcedure:   server.CanLower,
		runnerv1connect.RunnerServiceResumeJobProcedure: server.CanLower,
		runnerv1connect.RunnerServiceRemoveJobProcedure: server.CanLower,
	}
}

// agent reports whether the request comes from a process started by the agent.
func agent(ctx context.Context) bool {
	grant, ok := server.Granted(ctx)
	return ok && grant.Agent
}

func (s *service) List(ctx context.Context, request *runnerv1.ListRequest) (*runnerv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.list(cfg), nil
}

// list reads the profile's active and recently finished runs.
func (s *service) list(cfg *config.Config) *runnerv1.ListResponse {
	titles := s.titles()
	response := &runnerv1.ListResponse{}
	for _, record := range s.runner.Live(cfg.Profile()) {
		response.Live = append(response.Live, s.run(cfg, record, titles))
	}
	for _, record := range s.runner.Recent(cfg.Profile()) {
		response.Recent = append(response.Recent, s.run(cfg, record, titles))
	}
	return response
}

// Watch sends the profile's runs at once and again each time they differ from the last answer sent, until the client goes away.
func (s *service) Watch(ctx context.Context, request *runnerv1.ListRequest, stream runnerv1connect.RunnerServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	var last *runnerv1.ListResponse
	return s.runner.FollowRuns(ctx, cfg.Profile(), func() error {
		response := s.list(cfg)
		if last != nil && proto.Equal(response, last) {
			return nil
		}
		last = response
		return stream.Send(response)
	})
}

// titles maps each run source name to its display title.
func (s *service) titles() map[string]string {
	titles := map[string]string{}
	for _, source := range s.runner.Sources() {
		titles[source.Name] = source.Title
	}
	return titles
}

// run converts a runner.Record to its protobuf representation, including the full reply text and the addresses its result goes to,
// labelled for cfg, whether the runner sends it there or the source that started the run does.
func (s *service) run(cfg *config.Config, record runner.Record, titles map[string]string) *runnerv1.Run {
	delivers := record.Delivers()
	out := &runnerv1.Run{Id: record.ID, Source: record.Source, SourceTitle: titles[record.Source], Title: record.Title,
		Session: record.Session, State: record.State, Started: timestamppb.New(record.Started), Failure: record.Reply.Failure,
		Reply: record.Reply.Text, Deliver: delivers, DeliverShown: s.runner.Said(cfg, delivers),
		Elsewhere: record.PID != 0 && record.PID != os.Getpid(), Attempt: int32(max(record.Attempt, 1))}
	if !record.Ended.IsZero() {
		out.Ended = timestamppb.New(record.Ended)
	}
	for _, sending := range record.Sent {
		sent := &runnerv1.Sending{Address: sending.Address, Tries: int32(sending.Tries), Error: sending.Err, Delivered: sending.Delivered,
			Id: sending.ID, Unknown: sending.Unknown, Held: sending.Held, Failure: sending.Failure, Resendable: sending.Resendable(),
			Droppable: sending.Droppable(), Shown: s.runner.Said(cfg, sending.Address)}
		if !sending.Next.IsZero() {
			sent.Next = timestamppb.New(sending.Next)
		}
		out.Sent = append(out.Sent, sent)
	}
	return out
}

// stamped converts at to a protobuf Timestamp, or nil if zero.
func stamped(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// attempt converts a runner.Attempt to its protobuf representation.
func attempt(a runner.Attempt) *runnerv1.Attempt {
	return &runnerv1.Attempt{Id: a.ID, Kind: a.Kind, Run: a.Run, Source: a.Source, Origin: a.Origin, Title: a.Title,
		Number: int32(a.Number), Pid: int32(a.PID), Status: a.Status, Scheduled: stamped(a.Scheduled), Claimed: stamped(a.Claimed),
		Started: stamped(a.Started), Finished: stamped(a.Finished), Progress: stamped(a.Progress), Error: a.Error, Halt: a.Halt,
		Cause: a.Cause, Reason: a.Reason, Exited: a.Exited, Exit: int32(a.Exit), InputTokens: a.Input, OutputTokens: a.Output, Cost: a.Cost,
		Session: a.Session, Address: a.Address, Delivery: a.Delivery, Outcome: a.Outcome}
}

func (s *service) Attempts(ctx context.Context, request *runnerv1.AttemptsRequest) (*runnerv1.AttemptsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	query := runner.Query{Run: request.GetRun(), Source: request.GetSource(), Origin: request.GetOrigin(), Kind: request.GetKind(),
		Status: request.GetStatus(), Session: request.GetSession(), Limit: int(request.GetLimit()), Offset: int(request.GetOffset())}
	if request.GetBefore() != nil {
		query.Before = request.GetBefore().AsTime()
	}
	attempts, err := s.runner.Attempts(cfg, query)
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	total, err := s.runner.AttemptsTotal(cfg, query)
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	response := &runnerv1.AttemptsResponse{Total: int32(total)}
	for _, a := range attempts {
		response.Attempts = append(response.Attempts, attempt(a))
	}
	return response, nil
}

func (s *service) RunOf(ctx context.Context, request *runnerv1.RunOfRequest) (*runnerv1.RunOfResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, ok, err := s.runner.RunOf(ctx, cfg, request.GetSession())
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	if !ok {
		return &runnerv1.RunOfResponse{}, nil
	}
	return &runnerv1.RunOfResponse{Found: true, Attempt: attempt(found)}, nil
}

func (s *service) Runs(ctx context.Context, request *runnerv1.RunsRequest) (*runnerv1.RunsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	runs, err := s.runner.Runs(ctx, cfg, request.GetSource(), request.GetOrigin(), int(request.GetLimit()), int(request.GetOffset()))
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	response := &runnerv1.RunsResponse{}
	for _, ran := range runs {
		response.Runs = append(response.Runs, &runnerv1.RunSession{Attempt: attempt(ran.Attempt), Session: ran.Session})
	}
	return response, nil
}

// deliveryStates lists every state of a queued delivery, the words DeliveriesRequest.states takes.
func deliveryStates() []string {
	return []string{runner.DeliveryWaiting, runner.DeliverySending, runner.DeliveryDelivered, runner.DeliveryFailed, runner.DeliveryUnknown}
}

// Deliveries lists the profile's queued deliveries in the states the request asks for, or in every state when the request leaves the
// states empty, and refuses any other word, which would match nothing.
func (s *service) Deliveries(ctx context.Context, request *runnerv1.DeliveriesRequest) (*runnerv1.DeliveriesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	known := deliveryStates()
	for _, state := range request.GetStates() {
		if !slices.Contains(known, state) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%q is not a delivery state. Ask for %s, or for no state "+
				"to list every delivery.", strs.Typed(state), strs.Or(known)))
		}
	}
	queued, err := s.runner.Deliveries(cfg, request.GetRun(), int(request.GetLimit()), request.GetStates()...)
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	response := &runnerv1.DeliveriesResponse{}
	for _, q := range queued {
		response.Deliveries = append(response.Deliveries, &runnerv1.Queued{Id: q.ID, Run: q.Run, Source: q.Source, Origin: q.Origin,
			Title: q.Title, Address: q.Address, Failure: q.Failure, Keyed: q.Keyed, State: q.State, Tries: int32(q.Tries),
			Next: stamped(q.Next), Error: q.Err, Held: q.Held, Created: stamped(q.Created), Updated: stamped(q.Updated),
			Resendable: q.State == runner.DeliveryFailed || q.State == runner.DeliveryUnknown, Droppable: q.State == runner.DeliveryWaiting,
			Shown: s.runner.Said(cfg, q.Address)})
	}
	return response, nil
}

// Resend queues a failed or unconfirmed delivery again. A repeat with the same request ID for the same delivery gets the first answer and
// does not queue the delivery a second time.
func (s *service) Resend(ctx context.Context, request *runnerv1.ResendRequest) (*runnerv1.ResendResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.resent.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*runnerv1.ResendResponse, error) {
		done, err := s.runner.Resend(cfg, request.GetId())
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &runnerv1.ResendResponse{Done: done}, nil
	})
}

func (s *service) Drop(ctx context.Context, request *runnerv1.DropRequest) (*runnerv1.DropResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.dropped.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*runnerv1.DropResponse, error) {
		done, err := s.runner.Drop(cfg, request.GetId())
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &runnerv1.DropResponse{Done: done}, nil
	})
}

func (s *service) Cancel(ctx context.Context, request *runnerv1.CancelRequest) (*runnerv1.CancelResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.cancelled.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*runnerv1.CancelResponse, error) {
		record, err := s.runner.StopRun(cfg.Profile(), request.GetId(), request.GetReason())
		if _, ok := errors.AsType[*connect.Error](err); ok {
			return nil, err
		}
		if err != nil {
			return nil, server.Refuse(connect.CodeUnavailable,
				fmt.Errorf("Could not ask the icebath process that runs it to stop the run: %v. Try again.", err))
		}
		return &runnerv1.CancelResponse{Message: runner.Stopping(record), Run: s.run(cfg, record, s.titles())}, nil
	})
}

func (s *service) DeadTargets(ctx context.Context, request *runnerv1.DeadTargetsRequest) (*runnerv1.DeadTargetsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &runnerv1.DeadTargetsResponse{}
	for _, dead := range s.runner.DeadTargets(cfg) {
		response.Targets = append(response.Targets, &runnerv1.DeadTarget{Key: dead.Key, Kind: dead.Kind, Chat: dead.Chat, Address: dead.Address,
			Reason: dead.Why, Marked: stamped(dead.Marked), Expires: stamped(dead.Expires())})
	}
	return response, nil
}

func (s *service) Revive(ctx context.Context, request *runnerv1.ReviveRequest) (*runnerv1.ReviveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + strings.TrimSpace(request.GetTarget())
	return s.revived.Once(ctx, scope, request.GetRequestId(), func() (*runnerv1.ReviveResponse, error) {
		done, err := s.runner.Revive(cfg, request.GetTarget())
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &runnerv1.ReviveResponse{Done: done}, nil
	})
}

func (s *service) Targets(ctx context.Context, request *runnerv1.TargetsRequest) (*runnerv1.TargetsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &runnerv1.TargetsResponse{}
	for _, target := range s.runner.Targets(cfg) {
		response.Targets = append(response.Targets, &runnerv1.Target{Kind: target.Kind, Title: target.Title, About: target.About, Rest: target.Rest})
	}
	return response, nil
}

func (s *service) Check(ctx context.Context, request *runnerv1.CheckRequest) (*runnerv1.CheckResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &runnerv1.CheckResponse{Marks: runner.Marks(s.runner.Destinations(ctx, cfg), request.GetAddresses())}
	for _, checked := range s.runner.Checks(cfg, request.GetAddresses()) {
		if response.Problem == "" {
			response.Problem = checked.Problem
		}
		response.Addresses = append(response.Addresses, &runnerv1.Address{Kind: checked.Kind, Rest: checked.Rest, Shown: checked.Shown,
			Address: checked.Address, Problem: checked.Problem})
	}
	return response, nil
}

func (s *service) Services(ctx context.Context, _ *runnerv1.ServicesRequest) (*runnerv1.ServicesResponse, error) {
	return s.services(ctx), nil
}

// services reads the services in this and peer instances that ctx's connection may see.
func (s *service) services(ctx context.Context) *runnerv1.ServicesResponse {
	response := &runnerv1.ServicesResponse{}
	for _, standing := range visibleStandings(ctx, s.runner.Services()) {
		response.Services = append(response.Services, serviceOf(standing))
	}
	return response
}

// WatchServices sends the services at once and again each time they differ from the last answer sent, until the client goes away.
func (s *service) WatchServices(ctx context.Context, _ *runnerv1.ServicesRequest,
	stream runnerv1connect.RunnerServiceWatchServicesServerStream) error {
	var last *runnerv1.ServicesResponse
	return s.runner.FollowServices(ctx, func() error {
		response := s.services(ctx)
		if last != nil && proto.Equal(response, last) {
			return nil
		}
		last = response
		return stream.Send(response)
	})
}

// Control applies a verb to a background service in this or another icebath process, or to one unit in that service. To control the whole
// service, a caller must reach every profile and have the capability to lower a protection. A repeat with the same request ID for the same
// service gets the first answer and does not restart or start the service a second time.
func (s *service) Control(ctx context.Context, request *runnerv1.ControlRequest) (*runnerv1.ControlResponse, error) {
	if strings.TrimSpace(request.GetUnit()) != "" {
		return s.controlUnit(ctx, request)
	}
	if grant, ok := server.Granted(ctx); ok && grant.Scope != server.ScopeHost {
		return nil, connect.NewError(connect.CodePermissionDenied, runner.HostOnly)
	}
	if err := server.Demand(ctx, server.CanLower, ""); err != nil {
		return nil, err
	}
	scope := scoped(request.GetName(), strconv.Itoa(int(request.GetPid())))
	return s.controlled.Once(ctx, scope, request.GetRequestId(), func() (*runnerv1.ControlResponse, error) {
		done, err := s.runner.Control(request.GetName(), request.GetVerb(), int(request.GetPid()))
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &runnerv1.ControlResponse{Done: done}, nil
	})
}

// controlUnit applies a verb to a service unit for the profile in the request. The connection must reach that profile. It also needs the
// capability to lower a protection when the service says that the verb lowers a protection. A repeat with the same request ID for the same
// unit gets the first answer. Once a verb begins, it runs to its end, so a repeat after a lost connection finds that answer.
func (s *service) controlUnit(ctx context.Context, request *runnerv1.ControlRequest) (*runnerv1.ControlResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !server.Reaches(ctx, cfg.Profile()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "This connection cannot reach profile "+cfg.Profile()+", whose "+
			"processes it asked to control.")
	}
	if s.runner.HoldsUnit(request.GetName(), request.GetUnit(), request.GetVerb()) {
		if err := server.Demand(ctx, server.CanLower, ""); err != nil {
			return nil, err
		}
	}
	scope := scoped(request.GetName(), strconv.Itoa(int(request.GetPid())), cfg.Profile(), request.GetUnit(), request.GetVerb())
	return s.controlled.Once(ctx, scope, request.GetRequestId(), func() (*runnerv1.ControlResponse, error) {
		acted, err := s.runner.ControlUnit(context.WithoutCancel(ctx), cfg, request.GetName(), request.GetUnit(), request.GetVerb(),
			int(request.GetPid()))
		if err != nil {
			return nil, refused(err)
		}
		response := &runnerv1.ControlResponse{Done: acted.Done, Refusal: acted.Refusal, Hint: acted.Hint, Notes: acted.Notes}
		if acted.Unit != nil {
			response.Unit = acted.Unit.Message()
		}
		if acted.Task != nil {
			response.Job = acted.Task.Message()
		}
		return response, nil
	})
}

// scoped joins the parts that identify a request into the scope for its request ID. It trims each part and puts it in lower case.
func scoped(parts ...string) string {
	for i, part := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(part))
	}
	return strings.Join(parts, "\x00")
}

// refused returns err unchanged when it already is a Connect error, and otherwise returns it as FailedPrecondition.
func refused(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

func (s *service) Jobs(ctx context.Context, request *runnerv1.JobsRequest) (*runnerv1.JobsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	tasks, err := s.runner.Tasks(cfg, request.GetOwner(), agent(ctx))
	if err != nil {
		return nil, err
	}
	return jobsOf(tasks), nil
}

// jobsOf converts background jobs to a Jobs response.
func jobsOf(tasks []runner.Task) *runnerv1.JobsResponse {
	response := &runnerv1.JobsResponse{}
	for _, t := range tasks {
		response.Jobs = append(response.Jobs, t.Message())
	}
	return response
}

// WatchJobs sends the jobs at once and again each time they differ from the last answer sent, until the client goes away.
func (s *service) WatchJobs(ctx context.Context, request *runnerv1.JobsRequest,
	stream runnerv1connect.RunnerServiceWatchJobsServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	var last *runnerv1.JobsResponse
	return s.runner.FollowTasks(ctx, cfg, request.GetOwner(), agent(ctx), func(tasks []runner.Task) error {
		response := jobsOf(tasks)
		if last != nil && proto.Equal(response, last) {
			return nil
		}
		last = response
		return stream.Send(response)
	})
}

// FollowJob sends the job at once and again each time it differs from the last one sent, and ends once it no longer runs.
func (s *service) FollowJob(ctx context.Context, request *runnerv1.JobRequest, stream runnerv1connect.RunnerServiceFollowJobServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	var last *runnerv1.Job
	return s.runner.FollowTask(ctx, cfg, request.GetOwner(), request.GetId(), agent(ctx), func(t runner.Task) error {
		message := t.Message()
		if last != nil && proto.Equal(message, last) {
			return nil
		}
		last = message
		return stream.Send(message)
	})
}

// held checks a request about the job id. The caller must have the capability to lower a protection when the job's service says that action
// lowers a protection.
func (s *service) held(ctx context.Context, cfg *config.Config, owner, id string, action runner.TaskAction) error {
	if !s.runner.HoldsTask(cfg, owner, id, action) {
		return nil
	}
	return server.Demand(ctx, server.CanLower, "")
}

// jobScope returns the scope for request IDs about owner's job id. It includes the owner because job IDs are unique only within one owner.
func jobScope(cfg *config.Config, owner, id string) string {
	return cfg.Profile() + "\x00" + strings.ToLower(strings.TrimSpace(owner)) + "\x00" + strings.TrimSpace(id)
}

// StopJob stops a running job. A repeat with the same request ID for the same job gets the first answer instead of finding that the job
// already stopped.
func (s *service) StopJob(ctx context.Context, request *runnerv1.StopJobRequest) (*runnerv1.StopJobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.held(ctx, cfg, request.GetOwner(), request.GetId(), runner.StopsTask); err != nil {
		return nil, err
	}
	scope := jobScope(cfg, request.GetOwner(), request.GetId())
	return s.stoppedJobs.Once(ctx, scope, request.GetRequestId(), func() (*runnerv1.StopJobResponse, error) {
		done, t, err := s.runner.StopTask(cfg, request.GetOwner(), request.GetId())
		if err != nil {
			return nil, refused(err)
		}
		return &runnerv1.StopJobResponse{Done: done, Job: t.Message()}, nil
	})
}

// ResumeJob runs a job again. A repeat with the same request ID for the same job gets the first answer instead of finding that the job
// already runs.
func (s *service) ResumeJob(ctx context.Context, request *runnerv1.ResumeJobRequest) (*runnerv1.ResumeJobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.held(ctx, cfg, request.GetOwner(), request.GetId(), runner.ResumesTask); err != nil {
		return nil, err
	}
	scope := jobScope(cfg, request.GetOwner(), request.GetId())
	return s.resumedJobs.Once(ctx, scope, request.GetRequestId(), func() (*runnerv1.ResumeJobResponse, error) {
		done, t, err := s.runner.ResumeTask(cfg, request.GetOwner(), request.GetId())
		if err != nil {
			return nil, refused(err)
		}
		return &runnerv1.ResumeJobResponse{Done: done, Job: t.Message()}, nil
	})
}

// RemoveJob removes a job from its service's records, and stops the job first when it runs. A repeat with the same request ID for the same
// job gets the first answer instead of finding that the job is gone. A removal with a request ID finishes even after its caller went away.
func (s *service) RemoveJob(ctx context.Context, request *runnerv1.RemoveJobRequest) (*runnerv1.RemoveJobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.held(ctx, cfg, request.GetOwner(), request.GetId(), runner.RemovesTask); err != nil {
		return nil, err
	}
	scope := jobScope(cfg, request.GetOwner(), request.GetId())
	return s.removedJobs.Once(ctx, scope, request.GetRequestId(), func() (*runnerv1.RemoveJobResponse, error) {
		work := ctx
		if request.GetRequestId() != "" {
			work = context.WithoutCancel(ctx)
		}
		done, err := s.runner.RemoveTask(work, cfg, request.GetOwner(), request.GetId())
		if err != nil {
			return nil, refused(err)
		}
		return &runnerv1.RemoveJobResponse{Done: done}, nil
	})
}

// waitFor is the default service wait timeout, and waitMost is the maximum allowed limit.
const (
	waitFor  = time.Minute
	waitMost = 10 * time.Minute
)

func (s *service) Wait(ctx context.Context, request *runnerv1.WaitRequest) (*runnerv1.WaitResponse, error) {
	limit := waitFor
	if given := request.GetLimit(); given != nil && given.AsDuration() > 0 {
		limit = min(given.AsDuration(), waitMost)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var visible func([]runner.Standing) []runner.Standing
	if grant, ok := server.Granted(ctx); ok && grant.Scope != server.ScopeHost {
		visible = func(standings []runner.Standing) []runner.Standing {
			return visibleStandings(ctx, standings)
		}
	}
	standings, met, err := s.runner.AwaitVisible(ctx, request.GetNames(), request.GetUntil(), request.GetAny(),
		int(request.GetPid()), visible)
	if err != nil {
		// A process that exited during the wait is a state the request met, while every other refusal names something the request got wrong.
		code := connect.CodeInvalidArgument
		if exited := (*runner.Exited)(nil); errors.As(err, &exited) {
			code = connect.CodeFailedPrecondition
		}
		return nil, server.Refuse(code, err)
	}
	response := &runnerv1.WaitResponse{Met: met}
	for _, standing := range standings {
		response.Services = append(response.Services, serviceOf(standing))
	}
	return response, nil
}

// visibleStandings filters service standings and their claimed profile lists to profiles reachable by ctx.
func visibleStandings(ctx context.Context, standings []runner.Standing) []runner.Standing {
	grant, ok := server.Granted(ctx)
	if !ok || grant.Scope == server.ScopeHost {
		return standings
	}
	return runner.Visible(standings, grant.Reaches)
}

// Unwell reports local services that are unhealthy (desired but not ready, or permanently stopped) for server health checks.
func (s *service) Unwell(ctx context.Context) []server.Problem {
	var out []server.Problem
	// Restrict profile-scoped callers to services claiming their profile, matching Services.
	for _, standing := range visibleStandings(ctx, s.runner.Here()) {
		if why := standing.Unwell(); why != "" {
			out = append(out, server.Problem{Name: standing.Name, Title: standing.Title, Why: why})
		}
	}
	return out
}

// serviceOf converts a runner.Standing to its protobuf representation.
func serviceOf(standing runner.Standing) *runnerv1.Service {
	out := &runnerv1.Service{Name: standing.Name, Title: standing.Title, About: standing.About, Pid: int32(standing.PID),
		Server: standing.Server, Elsewhere: standing.Elsewhere, Wanted: standing.Wanted, Held: standing.Held, Up: standing.Up,
		Since: timestamppb.New(standing.Since), Stopping: standing.Stopping, Late: standing.Late, Ready: standing.Ready,
		Unready: standing.Unready, Once: standing.Once, Gone: standing.Gone, Starts: int32(standing.Starts), Deaths: int32(standing.Deaths),
		Failing: int32(standing.Failing), Profiles: standing.Profiles, Said: standing.Said(), Unwell: standing.Unwell(),
		Health: standing.Health(), Verbs: standing.Verbs()}
	for _, unit := range standing.Units {
		out.Units = append(out.Units, unit.Message())
	}
	if standing.Limit > 0 {
		out.Limit = durationpb.New(standing.Limit)
	}
	if !standing.ReadySince.IsZero() {
		out.ReadySince = timestamppb.New(standing.ReadySince)
	}
	if !standing.Last.At.IsZero() {
		out.Last = &runnerv1.End{At: timestamppb.New(standing.Last.At), Ran: durationpb.New(standing.Last.Ran), Kind: standing.Last.Kind,
			Cause: standing.Last.Cause}
	}
	if !standing.Next.IsZero() {
		out.Next = timestamppb.New(standing.Next)
	}
	return out
}
