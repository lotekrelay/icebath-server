package server

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	spotifyv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/spotify/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/spotify/v1/spotifyv1connect"
)

type service struct {
	config   *config.Config
	accounts *account.Accounts
	verbs    *Verbs
	// First answers to Control requests with a request ID, so a request sent again gets the first answer
	controlled server.Receipts[*spotifyv1.ControlResponse]
}

// Registers the Spotify Connect service and returns the /spotify verb runner
func Register(registry *server.Registry, cfg *config.Config, accounts *account.Accounts, signIns *signin.SignIns) *Verbs {
	verbs := &Verbs{config: cfg, accounts: accounts, signIns: signIns}
	registry.Register(&service{config: cfg, accounts: accounts, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	spotifyv1connect.RegisterSpotifyServiceHandler(services, s)
}

// Converts an account device to its protobuf representation
func device(d account.Device) *spotifyv1.Device {
	volume := int32(-1)
	if d.Volume != nil {
		volume = int32(*d.Volume)
	}
	return &spotifyv1.Device{Id: d.ID, Name: d.Name, Type: d.Type, Active: d.Active, Restricted: d.Restricted, Private: d.Private, Volume: volume}
}

// Maps account errors to Connect status codes
func refused(err error) error {
	if failure, ok := errors.AsType[*account.Failure](err); ok {
		switch failure.Outcome {
		case account.Limited:
			return server.Refuse(connect.CodeResourceExhausted, err)
		case account.SignedOut:
			return server.Refuse(connect.CodeUnauthenticated, err)
		case account.Unreached:
			return server.Refuse(connect.CodeUnavailable, err)
		}
		return server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

func (s *service) Player(ctx context.Context, request *spotifyv1.PlayerRequest) (*spotifyv1.PlayerResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	player, err := s.accounts.Player(ctx, cfg)
	if err != nil {
		return nil, refused(err)
	}
	response := &spotifyv1.PlayerResponse{Active: player.Active, Playing: player.Playing, ProgressMs: int64(player.Progress), Shuffle: player.Shuffle,
		Repeat: player.Repeat}
	if player.Active {
		response.Device = device(player.Device)
	}
	if player.Context != nil {
		response.Context = player.Context.URI
	}
	if item := player.Item; item != nil {
		response.Item = &spotifyv1.Item{Kind: item.Kind, Name: item.Name, By: item.By(), Uri: item.URI, DurationMs: int64(item.Duration)}
		if item.Album != nil {
			response.Item.Album = item.Album.Name
		}
	}
	return response, nil
}

func (s *service) Devices(ctx context.Context, request *spotifyv1.DevicesRequest) (*spotifyv1.DevicesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	devices, err := s.accounts.Devices(ctx, cfg)
	if err != nil {
		return nil, refused(err)
	}
	response := &spotifyv1.DevicesResponse{}
	for _, d := range devices {
		response.Devices = append(response.Devices, device(d))
	}
	return response, nil
}

// Supported playback control verbs for the Control RPC
var controls = []string{"play", "pause", "toggle", "next", "previous", "volume", "shuffle", "repeat", "seek", "transfer"}

func (s *service) Control(ctx context.Context, request *spotifyv1.ControlRequest) (*spotifyv1.ControlResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !slices.Contains(controls, request.GetVerb()) {
		return nil, server.Refuse(connect.CodeInvalidArgument, errors.New("Unsupported Spotify control: "+request.GetVerb()+"."))
	}
	return s.controlled.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*spotifyv1.ControlResponse, error) {
		// The action goes on when its caller goes away, so the same request sent again reads its answer instead of acting twice.
		said, err := s.verbs.Control(context.WithoutCancel(ctx), cfg, request.GetVerb(), request.GetValue(), request.GetDevice())
		if err != nil {
			return nil, refused(err)
		}
		return &spotifyv1.ControlResponse{Said: said}, nil
	})
}
