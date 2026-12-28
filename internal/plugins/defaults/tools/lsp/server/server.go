// Package server implements the Connect RPC service for managing language servers.
package server

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	lsppackages "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/packages"
	lsptools "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	lspv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
)

type service struct {
	config  *config.Config
	manager *lsptools.Servers
	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	installed server.Receipts[*lspv1.Outcome]
	stopped   server.Receipts[*lspv1.StopResponse]
	added     server.Receipts[*lspv1.AddResponse]
	removed   server.Receipts[*lspv1.RemoveResponse]
	trusted   server.Receipts[*lspv1.TrustResponse]
}

func Register(registry *server.Registry, cfg *config.Config, manager *lsptools.Servers) {
	registry.Register(&service{config: cfg, manager: manager})
}

func (s *service) Mount(services *connect.Server) {
	lspv1connect.RegisterLspServiceHandler(services, s)
}

// Guards restricts trusting a project folder (which enables its toolchain), adding or installing language servers, and turning one on or
// off, which writes the switch ConfigService.Set guards the same way and lets a server's program run, to authorized users.
func (s *service) Guards() map[string]string {
	return map[string]string{
		lspv1connect.LspServiceTrustProcedure:   server.CanLower,
		lspv1connect.LspServiceAddProcedure:     server.CanLower,
		lspv1connect.LspServiceInstallProcedure: server.CanLower,
		lspv1connect.LspServiceTurnProcedure:    server.CanLower,
	}
}

// Close stops all running language servers during shutdown.
func (s *service) Close() error {
	return s.manager.Close()
}

func pairs(in [][2]string) []*lspv1.Pair {
	out := make([]*lspv1.Pair, len(in))
	for i, p := range in {
		out[i] = &lspv1.Pair{Server: p[0], Root: p[1]}
	}
	return out
}

func (s *service) Status(ctx context.Context, request *lspv1.StatusRequest) (*lspv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	report := s.manager.Report(cfg)
	response := &lspv1.StatusResponse{Checking: report.Checking, InstallWhenNeeded: report.Auto, WaitMode: report.WaitMode, WaitTimeout: report.WaitTimeout,
		WarmupTimeout: report.WarmupTimeout, BrokenRetrySeconds: report.RetrySeconds, Skipped: report.Skipped, ExcludeRoots: report.Excludes,
		ExcludeRootsInvalid: report.ExcludesInvalid, TrustedWorkspaces: report.Trusted, Broken: pairs(report.Broken),
		UntrustedSkipped: pairs(report.Untrusted), Disabled: report.Disabled, Warnings: report.Warnings}
	for _, c := range report.Clients {
		response.Clients = append(response.Clients, &lspv1.Client{Server: c.Server, Root: c.Root, Folders: c.Folders, State: c.State, Running: c.Running})
	}
	for _, srv := range report.Servers {
		response.Servers = append(response.Servers, &lspv1.Server{Id: srv.ID, Description: srv.Description, Extensions: srv.Extensions, State: srv.State,
			Path: srv.Path, Program: srv.Program, Install: srv.Install, Installable: srv.Installable, Added: srv.Added, Command: srv.Command, UntrustedSafe: srv.UntrustedSafe,
			Running: srv.Running, Failed: srv.Failed, Skipped: srv.Skipped, Retry: srv.Retry, StandsInFor: srv.StandsInFor, Declined: srv.Declined})
	}
	return response, nil
}

// localProfile resolves the target profile after verifying the caller is local and the profile is not hosted.
func (s *service) localProfile(ctx context.Context, name string) (*config.Config, error) {
	if !server.Local(ctx) {
		return nil, lsppackages.Managing(ctx, nil)
	}
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	if err := lsppackages.Managing(ctx, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Install installs language servers through the packages host. A request sent again with the request ID of an earlier one that asked for the
// same waits for that one and gets its outcome and exit code alone. An install with a request ID ends even when its client went away.
func (s *service) Install(ctx context.Context, request *lspv1.InstallRequest, out lspv1connect.LspServiceInstallServerStream) error {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	// Serialize stream sends and retain the first send error.
	var mu sync.Mutex
	var sendErr error
	send := func(event *lspv1.InstallEvent) {
		mu.Lock()
		defer mu.Unlock()
		if sendErr == nil {
			sendErr = out.Send(event)
		}
	}
	stdout := func(text string) { send(&lspv1.InstallEvent{Kind: &lspv1.InstallEvent_Out{Out: text}}) }
	id := request.GetRequestId()
	running := ctx
	if id != "" {
		running = context.WithoutCancel(ctx)
	}
	scope := cfg.Profile() + "\x00" + strconv.FormatBool(request.GetAll())
	if !request.GetAll() {
		scope += "\x00" + request.GetServer()
	}
	var unknown error
	told, err := s.installed.Once(ctx, scope, id, func() (*lspv1.Outcome, error) {
		if request.GetAll() {
			return outcomeOf(s.manager.InstallAll(running, cfg, stdout)), nil
		}
		outcome, err := s.manager.Install(running, cfg, request.GetServer(), stdout)
		if err != nil {
			unknown = err
			return nil, err
		}
		return outcomeOf(outcome), nil
	})
	if unknown != nil {
		send(&lspv1.InstallEvent{Kind: &lspv1.InstallEvent_Err{Err: unknown.Error()}})
		send(&lspv1.InstallEvent{Kind: &lspv1.InstallEvent_ExitCode{ExitCode: 2}})
		return sendErr
	}
	if err != nil {
		return err
	}
	send(&lspv1.InstallEvent{Kind: &lspv1.InstallEvent_Outcome{Outcome: told}})
	code := 0
	if len(told.GetNeeds()) > 0 {
		code = 1
	}
	send(&lspv1.InstallEvent{Kind: &lspv1.InstallEvent_ExitCode{ExitCode: int32(code)}})
	return sendErr
}

// outcomeOf converts the outcome of an install to its protobuf message.
func outcomeOf(outcome lsptools.Outcome) *lspv1.Outcome {
	told := &lspv1.Outcome{Done: outcome.Done}
	for _, done := range outcome.Installed {
		told.Installed = append(told.Installed, &lspv1.Installed{Server: done.Server, Path: done.Path, Already: done.Already})
	}
	for _, need := range outcome.Needs {
		told.Needs = append(told.Needs, &lspv1.Need{Servers: need.Servers, Text: need.Text, Setting: need.Setting, Value: need.Value,
			ByHand: need.ByHand})
	}
	return told
}

// Which returns where a language server is found: the command set for it, a copy on PATH, or the program the packages host installed.
func (s *service) Which(ctx context.Context, request *lspv1.WhichRequest) (*lspv1.WhichResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	path, err := s.manager.Which(cfg, request.GetServer())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	return &lspv1.WhichResponse{Path: path}, nil
}

func (s *service) Stop(ctx context.Context, request *lspv1.StopRequest) (*lspv1.StopResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.stopped.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*lspv1.StopResponse, error) {
		return &lspv1.StopResponse{Stopped: int32(s.manager.StopRunning(cfg))}, nil
	})
}

func (s *service) Add(ctx context.Context, request *lspv1.AddRequest) (*lspv1.AddResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.added.Once(ctx, cfg.Profile()+"\x00"+request.GetName(), request.GetRequestId(), func() (*lspv1.AddResponse, error) {
		if err := s.manager.Add(cfg, request.GetName(), request.GetCommand(), request.GetTypes()); err != nil {
			return nil, refusal(err)
		}
		return &lspv1.AddResponse{}, nil
	})
}

func (s *service) Turn(ctx context.Context, request *lspv1.TurnRequest) (*lspv1.TurnResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.manager.Turn(cfg, request.GetServer(), request.GetOn()); err != nil {
		return nil, refusal(err)
	}
	return &lspv1.TurnResponse{}, nil
}

func (s *service) Remove(ctx context.Context, request *lspv1.RemoveRequest) (*lspv1.RemoveResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetServer()
	return s.removed.Once(ctx, scope, request.GetRequestId(), func() (*lspv1.RemoveResponse, error) {
		if err := s.manager.Remove(cfg, request.GetServer()); err != nil {
			return nil, refusal(err)
		}
		return &lspv1.RemoveResponse{}, nil
	})
}

func (s *service) Trust(ctx context.Context, request *lspv1.TrustRequest) (*lspv1.TrustResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.trusted.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*lspv1.TrustResponse, error) {
		folders, err := s.manager.Trust(cfg)
		if err != nil {
			return nil, refusal(err)
		}
		return &lspv1.TrustResponse{Folders: folders}, nil
	})
}

// Maps configuration errors to Connect permission-denied or invalid-argument errors.
func refusal(err error) error {
	if locked, ok := errors.AsType[*config.LockedError](err); ok {
		return connect.NewError(connect.CodePermissionDenied, locked.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}
