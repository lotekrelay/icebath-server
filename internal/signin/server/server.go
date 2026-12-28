package server

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	signinv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/signin/v1/signinv1connect"
)

type service struct {
	config *config.Config
	host   *signin.SignIns
	// Answers to requests that carried a request ID, with one store for each call that takes a request ID
	started  server.Receipts[*signinv1.Step]
	answered server.Receipts[*signinv1.AnswerResponse]
	renewed  server.Receipts[*signinv1.RenewResponse]
	cleared  server.Receipts[*signinv1.SignOutResponse]
}

// Register mounts SignInService on registry.
func Register(registry *server.Registry, cfg *config.Config, host *signin.SignIns) {
	registry.Register(&service{config: cfg, host: host})
}

func (s *service) Mount(services *connect.Server) {
	signinv1connect.RegisterSignInServiceHandler(services, s)
}

// Guards keeps signing in to the user. Starting a sign-in and answering it save an account that the agent, its tools or its servers then
// use. The handlers for cancelling, renewing and signing out hold the caller themselves when the owner of the subject asks for it
// (signin.Holder).
func (s *service) Guards() map[string]string {
	return map[string]string{
		signinv1connect.SignInServiceStartProcedure:  server.CanLower,
		signinv1connect.SignInServiceAnswerProcedure: server.CanLower,
	}
}

// Demands lists the calls that the owner of a sign-in may hold to the user (signin.Holder). Their handlers then hold the caller. The
// approvals guard refuses an agent command that calls any of these or any guarded procedure.
func (s *service) Demands() map[string]string {
	return map[string]string{
		signinv1connect.SignInServiceCancelProcedure:  server.CanLower,
		signinv1connect.SignInServiceRenewProcedure:   server.CanLower,
		signinv1connect.SignInServiceSignOutProcedure: server.CanLower,
	}
}

// Close cancels the running sign-ins when the server stops.
func (s *service) Close() error {
	return s.host.Close()
}

// scoped joins the profile a request acts for and what it names into the scope its request ID is kept under.
func scoped(parts ...string) string {
	return strings.Join(parts, "\x00")
}

// named joins what subject names into a part of a scope.
func named(subject signin.Subject) string {
	return scoped(subject.Kind, subject.Name, subject.Account)
}

// held holds the request to the user's own standing when the owner of subject holds action on it.
func (s *service) held(ctx context.Context, subject signin.Subject, action signin.Action) error {
	if !s.host.Holds(subject, action) {
		return nil
	}
	return server.Demand(ctx, server.CanLower, "")
}

func (s *service) List(ctx context.Context, request *signinv1.ListRequest) (*signinv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, err := s.host.List(ctx, cfg, signin.Asked{Subject: signin.SubjectOf(request.GetSubject()), Look: request.GetLook()})
	if err != nil {
		return nil, err
	}
	return &signinv1.ListResponse{SignIns: listed}, nil
}

// Start runs a sign-in and streams its steps. When an earlier request carried the same request ID, this one waits for the earlier flow to
// end, and gets its flow ID and its last step without a second flow. A flow has no last step when its client left before it ended, so the
// same request ID then starts a new flow.
func (s *service) Start(ctx context.Context, request *signinv1.StartRequest, stream signinv1connect.SignInServiceStartServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wait := request.GetTimeoutSeconds()
	if math.IsNaN(wait) || math.IsInf(wait, 0) || wait < 0 {
		return connect.NewError(connect.CodeInvalidArgument, "Sign-in timeout must be a non-negative number of seconds.")
	}
	// A wait longer than a duration holds lasts as long as one can, rather than wrapping around to a negative or arbitrary length.
	timeout := time.Duration(math.MaxInt64)
	if nanos := wait * float64(time.Second); nanos < float64(math.MaxInt64) {
		timeout = time.Duration(nanos)
	}
	planned, err := s.host.Plan(ctx, cfg, signin.Request{Subject: signin.SubjectOf(request.GetSubject()),
		Method: strings.TrimSpace(request.GetMethod()), Settings: request.GetSettings(), Title: request.GetTitle(),
		Into: strings.TrimSpace(request.GetInto()), Draft: strings.TrimSpace(request.GetDraft()),
		Elsewhere: signin.Elsewhere(ctx, request.GetRemote(), request.GetHere()), Relays: request.GetRelay(), Timeout: timeout})
	if err != nil {
		return err
	}
	ran := false
	last, err := s.started.Once(ctx, planned.Scope(), request.GetRequestId(), func() (*signinv1.Step, error) {
		ran = true
		return s.host.Run(ctx, cfg, planned, stream.Send)
	})
	if ran || err != nil {
		return err
	}
	if err := stream.Send(&signinv1.Step{Id: last.GetId()}); err != nil {
		return err
	}
	return stream.Send(last)
}

// Answer passes an answer to a sign-in once per request ID. An answer that is sent again never answers the flow's next question, and gets
// the first response again after the flow ended.
func (s *service) Answer(ctx context.Context, request *signinv1.AnswerRequest) (*signinv1.AnswerResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.answered.Once(ctx, scoped(cfg.Profile(), request.GetId()), request.GetRequestId(), func() (*signinv1.AnswerResponse, error) {
		return s.host.Answer(cfg.Profile(), request)
	})
}

func (s *service) Cancel(ctx context.Context, request *signinv1.CancelRequest) (*signinv1.CancelResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(request.GetId())
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Sign-in flow ID is required.")
	}
	subject, ok := s.host.Of(cfg.Profile(), id)
	if !ok {
		return &signinv1.CancelResponse{}, nil
	}
	if err := s.held(ctx, subject, signin.Cancelling); err != nil {
		return nil, err
	}
	s.host.Cancel(cfg.Profile(), id)
	return &signinv1.CancelResponse{}, nil
}

func (s *service) Renew(ctx context.Context, request *signinv1.RenewRequest) (*signinv1.RenewResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	subject := signin.SubjectOf(request.GetSubject())
	if err := s.held(ctx, subject, signin.Renewing); err != nil {
		return nil, err
	}
	return s.renewed.Once(ctx, scoped(cfg.Profile(), named(subject)), request.GetRequestId(), func() (*signinv1.RenewResponse, error) {
		return s.host.Renew(lasting(ctx, request.GetRequestId()), cfg, subject)
	})
}

func (s *service) SignOut(ctx context.Context, request *signinv1.SignOutRequest) (*signinv1.SignOutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	subject := signin.SubjectOf(request.GetSubject())
	if err := s.held(ctx, subject, signin.SigningOut); err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), named(subject), strconv.FormatBool(request.GetAll()))
	return s.cleared.Once(ctx, scope, request.GetRequestId(), func() (*signinv1.SignOutResponse, error) {
		return s.host.SignOut(lasting(ctx, request.GetRequestId()), cfg, subject, request.GetAll())
	})
}

// lasting returns the context for the work a request starts. Without a request ID it is ctx. With a request ID it is ctx without its
// cancellation, so the first request finishes what it started after its connection dropped, and the request sent again reads its answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}
