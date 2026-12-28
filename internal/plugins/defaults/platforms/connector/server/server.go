package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	connectorgateway "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/connector/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/connector/wire"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	connectorv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/connector/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/connector/v1/connectorv1connect"
)

// service serves ConnectorService.
type service struct {
	config *config.Config
	verbs  *Verbs
	// Answers to RequestLink requests that had a request ID
	linked server.Receipts[*connectorv1.RequestLinkResponse]
}

// lasting returns ctx without its cancellation when the request carries a request ID, so a request whose caller went away still
// finishes what it started at the connector and a repeat of it reads the answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register mounts ConnectorService and returns the verbs the /connector slash command shares.
func Register(registry *server.Registry, cfg *config.Config, apps *connectorgateway.Apps) *Verbs {
	verbs := &Verbs{config: cfg, apps: apps}
	registry.Register(&service{config: cfg, verbs: verbs})
	return verbs
}

// stamp converts a time the connector reported to its message, nil for the zero time of one it did not report.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

func (s *service) Mount(services *connect.Server) {
	connectorv1connect.RegisterConnectorServiceHandler(services, s)
}

// Guards lets only the user make a link code. Whichever account sends the code to the shared bot reaches the agent, just like an account on
// a chat app's allowlist (AccessService.Add). /connector link has its check in the verb itself (slash.Lowering). AccessService.Revoke
// removes a linked account.
func (s *service) Guards() map[string]string {
	return map[string]string{
		connectorv1connect.ConnectorServiceRequestLinkProcedure: server.CanLower,
	}
}

func (s *service) Status(ctx context.Context, request *connectorv1.StatusRequest) (*connectorv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	linked := s.verbs.apps.Linking(ctx, cfg)
	response := &connectorv1.StatusResponse{Configured: linked.Configured, Connected: linked.Connected, ManagedBy: linked.ManagedBy,
		Problem: linked.Problem, Exclusive: linked.Exclusive, Revoked: linked.Revoked, Pending: linked.Pending}
	for _, app := range linked.Apps {
		d := app.Descriptor
		shown := &connectorv1.App{Platform: app.Platform, Label: d.Label, BotUrl: app.Bot, Limit: int32(d.Limit), Unit: d.Unit, Ops: d.Ops,
			Dialect: d.Dialect, Drafts: d.Drafts, Edits: d.Edits, Threads: d.Threads, Context: d.Context, InChannel: d.InChannel,
			Blocks: d.Blocks, PiiSafe: d.PIISafe, Hint: d.Hint}
		for _, account := range app.Accounts {
			shown.Accounts = append(shown.Accounts, &connectorv1.Account{UserId: account.ID, Name: account.Name, LinkedAt: stamp(account.Linked)})
		}
		response.Apps = append(response.Apps, shown)
	}
	return response, nil
}

func (s *service) RequestLink(ctx context.Context, request *connectorv1.RequestLinkRequest) (*connectorv1.RequestLinkResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.linked.Once(ctx, cfg.Profile()+"\x00"+request.GetPlatform(), id, func() (*connectorv1.RequestLinkResponse, error) {
		code, err := s.verbs.apps.RequestLink(lasting(ctx, id), cfg, request.GetPlatform())
		if err != nil {
			return nil, refused(err)
		}
		return &connectorv1.RequestLinkResponse{Platform: code.Platform, Code: code.Code, Command: code.Command, ExpiresAt: stamp(code.Expires),
			BotUrl: code.Bot}, nil
	})
}

func (s *service) LinkState(ctx context.Context, request *connectorv1.LinkStateRequest) (*connectorv1.LinkStateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state, reason, err := s.verbs.apps.LinkState(ctx, cfg, request.GetCode())
	if err != nil {
		return nil, refused(err)
	}
	return &connectorv1.LinkStateResponse{State: state, Reason: reason}, nil
}

// refused maps an account link error to the Connect code a client branches on.
func refused(err error) error {
	var failed *wire.LinkError
	if !errors.As(err, &failed) {
		return server.Refuse(connect.CodeUnavailable, err)
	}
	code := connect.CodeFailedPrecondition
	switch failed.Code {
	case wire.LinkUnprovisioned, wire.LinkUnavailable, wire.LinkUnreachable:
		code = connect.CodeUnavailable
	case wire.LinkUnauthorized:
		code = connect.CodePermissionDenied
	case wire.LinkNotFronted:
		code = connect.CodeInvalidArgument
	}
	return server.Refuse(code, err)
}
