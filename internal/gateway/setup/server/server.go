package server

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/access"
	gatewaysetup "github.com/lotekrelay/icebath-server/v2/internal/gateway/setup"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/setup"
	setupv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

type service struct {
	config     *config.Config
	apps       *gatewaysetup.Apps
	extensions *extensions.Extensions
	gateway    *gateway.Gateway
	// Answers of the Install requests that carried a request ID
	installed server.Receipts[*setupv1.InstallAppResponse]
}

// Register serves chat app setup to clients and gives it a startup pass over every profile, which notices catalog chat apps whose
// credentials a profile sets but which are not installed. It returns chat app setup for /chatapps.
func Register(srv *server.Server, cfg *config.Config, st *setup.Setup, gw *gateway.Gateway, engine *access.Access,
	ex *extensions.Extensions, pk *packages.Packages) *gatewaysetup.Apps {
	apps := gatewaysetup.NewApps(gw, engine, ex, pk)
	st.Register(attending{apps: apps})
	srv.Register(&service{config: cfg, apps: apps, extensions: ex, gateway: gw})
	return apps
}

func (s *service) Mount(services *connect.Server) {
	setupv1connect.RegisterChatAppsServiceHandler(services, s)
}

// Guards restricts installing and enabling chat app extensions to user-authorized callers.
func (s *service) Guards() map[string]string {
	return map[string]string{
		setupv1connect.ChatAppsServiceInstallProcedure: server.CanLower,
	}
}

// attending gives chat app setup its startup turn for each profile.
type attending struct {
	apps *gatewaysetup.Apps
}

func (attending) Steps(*config.Config) []setup.Step { return nil }

func (a attending) Attend(ctx context.Context, cfg *config.Config) {
	a.apps.Attend(ctx, cfg)
}

func (s *service) List(ctx context.Context, request *setupv1.ChatAppsRequest) (*setupv1.ChatAppsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.list(ctx, cfg), nil
}

// list builds the chat apps response for cfg.
func (s *service) list(ctx context.Context, cfg *config.Config) *setupv1.ChatAppsResponse {
	apps, offers, notices := s.apps.List(cfg), s.apps.Offered(ctx, cfg), s.apps.Notices(ctx, cfg)
	response := &setupv1.ChatAppsResponse{Notices: notices, Signature: s.apps.Signature(cfg, apps, offers, notices)}
	for _, app := range apps {
		response.Apps = append(response.Apps, &setupv1.ChatApp{Name: app.Name, Title: app.Title, About: app.About, Status: app.Status,
			Enabled: app.Enabled, Ready: app.Ready, Missing: app.Missing, Links: app.Links, Material: app.Material, Home: app.Home,
			Settings: app.Settings, Connection: app.Connection, Problem: app.Problem})
	}
	for _, offer := range offers {
		response.Catalog = append(response.Catalog, &setupv1.CatalogApp{Name: offer.Name, Title: offer.Title, Badge: offer.Badge,
			Summary: offer.Summary, Disclosure: offer.Disclosure, Blocked: offer.Blocked, Install: offer.Install, Needs: offer.Needs,
			Docs: offer.Docs, Installed: offer.Installed})
	}
	return response
}

func (s *service) Install(ctx context.Context, request *setupv1.InstallAppRequest) (*setupv1.InstallAppResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	scope := cfg.Profile() + "\x00" + strings.TrimSpace(request.GetName())
	return s.installed.Once(ctx, scope, id, func() (*setupv1.InstallAppResponse, error) {
		ctx := ctx
		if id != "" {
			// The first request finishes the install it started when its caller goes away, so a repeat reads its answer.
			ctx = context.WithoutCancel(ctx)
		}
		installed, err := s.apps.Install(ctx, cfg, request.GetName())
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		said := installed.Extension + " is installed and turned on."
		if installed.Already {
			said = installed.Extension + " was already installed and is turned on."
		}
		if len(installed.Apps) > 0 {
			said += " It added " + strings.Join(installed.Apps, ", ") + ". Configure it with /settings gateway.<app>, then turn it on with " +
				"/chatapps on <app>."
		}
		return &setupv1.InstallAppResponse{Extension: installed.Extension, Apps: installed.Apps, Warnings: installed.Warnings,
			Already: installed.Already, Said: said}, nil
	})
}

// Material answers with the files, commands and steps for creating a chat app's bot at its vendor. It saves the files when asked.
func (s *service) Material(ctx context.Context, request *setupv1.MaterialRequest) (*setupv1.MaterialResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	made, err := s.apps.Material(ctx, cfg, request.GetApp(), request.GetOptions(), request.GetSave())
	if err != nil {
		code := connect.CodeUnavailable
		if refused, ok := errors.AsType[*gateway.MaterialError](err); ok {
			code = faults[refused.Fault]
		}
		return nil, server.Refuse(code, err)
	}
	response := &setupv1.MaterialResponse{App: made.Platform.Name, Steps: made.Steps}
	for _, option := range made.Options {
		sent := &setupv1.MaterialOption{Key: option.Key, Title: option.Title, About: option.About, DefaultValue: option.Default,
			Value: made.Values[option.Key], Least: int32(option.Least), Most: int32(option.Most)}
		for _, choice := range option.Choices {
			sent.Choices = append(sent.Choices, &setupv1.MaterialChoice{Value: choice.Value, Title: choice.Title, About: choice.About})
		}
		response.Options = append(response.Options, sent)
	}
	for _, file := range made.Files {
		sent := &setupv1.MaterialFile{Name: file.Name, About: file.About, ContentType: file.Type, Path: file.Path}
		if utf8.Valid(file.Data) {
			sent.Text = string(file.Data)
		} else {
			sent.Data = file.Data
		}
		response.Files = append(response.Files, sent)
	}
	for _, command := range made.Commands {
		response.Commands = append(response.Commands, &setupv1.MaterialCommand{Name: command.Name, Description: command.About,
			Usage: command.Usage})
	}
	for _, left := range made.LeftOut {
		response.LeftOut = append(response.LeftOut, &setupv1.MaterialLeftOut{Name: left.Name, Reason: left.Why})
	}
	return response, nil
}

// faults maps why setup material was refused to the code its call fails with.
var faults = map[gateway.MaterialFault]connect.Code{
	gateway.MaterialUnknown: connect.CodeNotFound,
	gateway.MaterialUnfit:   connect.CodeInvalidArgument,
	gateway.MaterialUnready: connect.CodeFailedPrecondition,
	gateway.MaterialUnsaved: connect.CodeInternal,
}

// Watch sends the chat apps list now, then again whenever what it shows changes: a setting or secret is written, an extension is
// installed, removed, or turned on or off, or a chat app connection changes state.
func (s *service) Watch(ctx context.Context, request *setupv1.ChatAppsRequest, out setupv1connect.ChatAppsServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	poke := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	defer cfg.Follow(poke)()
	defer s.extensions.Listen(func(profile string) {
		if profile == cfg.Profile() {
			poke()
		}
	})()
	// A chat app connection that connects, fails, or reconnects moves the list too.
	defer s.gateway.Listen(func(profile string) {
		if profile == cfg.Profile() {
			poke()
		}
	})()
	last := ""
	for {
		response := s.list(ctx, cfg)
		if response.GetSignature() != last {
			if err := out.Send(response); err != nil {
				return err
			}
			last = response.GetSignature()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
}
