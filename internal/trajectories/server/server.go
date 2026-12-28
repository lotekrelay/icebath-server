package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/trajectories"
	trajectoriesconfig "github.com/lotekrelay/icebath-server/v2/internal/trajectories/config"
	trajectoriesrunner "github.com/lotekrelay/icebath-server/v2/internal/trajectories/runner"
	trajectoriesv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/trajectories/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/trajectories/v1/trajectoriesv1connect"
)

type service struct {
	config       *config.Config
	trajectories *trajectories.Trajectories

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	uploads    server.Receipts[*trajectoriesv1.UploadResponse]
	compressed server.Receipts[*trajectoriesv1.CompressResponse]
}

// Register mounts the Trajectories Connect service and returns the /trajectory slash handler.
func Register(host *server.Server, cfg *config.Config, tj *trajectories.Trajectories) *Verbs {
	host.Register(&service{config: cfg, trajectories: tj})
	return &Verbs{trajectories: tj}
}

func (s *service) Mount(services *connect.Server) {
	trajectoriesv1connect.RegisterTrajectoriesServiceHandler(services, s)
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

func optionsOf(o *trajectoriesv1.CompressOptions) trajectories.Options {
	return trajectories.Options{Input: o.GetInput(), Output: o.GetOutput(), Tokenizer: o.GetTokenizer(), Target: int(o.GetTarget()),
		Summary: int(o.GetSummary()), Sample: o.GetSample(), Seed: o.GetSeed(), Dry: o.GetDry(), Model: o.GetModel()}
}

func (s *service) Files(ctx context.Context, request *trajectoriesv1.FilesRequest) (*trajectoriesv1.FilesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &trajectoriesv1.FilesResponse{Saving: trajectories.Saving(cfg), Folder: trajectories.Folder(cfg),
		Defaults: trajectoriesrunner.Options(trajectories.Defaults(cfg))}
	for _, file := range s.trajectories.Kept(cfg) {
		listed, ok := trajectories.List(file)
		if !ok {
			continue
		}
		response.Files = append(response.Files, &trajectoriesv1.File{Path: listed.Path, Title: listed.Title, Kind: listed.Kind, Size: listed.Size,
			Lines: listed.Lines, Modified: stamp(listed.Modified), Name: listed.Name})
	}
	return response, nil
}

func (s *service) Save(ctx context.Context, request *trajectoriesv1.SaveRequest) (*trajectoriesv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := save(cfg, request.GetOn())
	if err != nil {
		return nil, trajectoriesrunner.Refused(err)
	}
	return &trajectoriesv1.ChangeResponse{Message: said}, nil
}

// save enables or disables automatic trajectory saving and returns a status message.
func save(cfg *config.Config, on bool) (string, error) {
	if err := cfg.Change(trajectoriesconfig.Save, on); err != nil {
		return "", errors.New("Failed to update trajectory saving setting: " + err.Error())
	}
	if on {
		return "Trajectory saving enabled. Future replies will be saved in " + trajectories.Folder(cfg) + ".", nil
	}
	return "Trajectory saving disabled. Existing files remain in " + trajectories.Folder(cfg) + ".", nil
}

func (s *service) Upload(ctx context.Context, request *trajectoriesv1.UploadRequest) (*trajectoriesv1.UploadResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.uploads.Once(ctx, cfg.Profile()+"\x00"+request.GetPath(), key, func() (*trajectoriesv1.UploadResponse, error) {
		// An upload a request with a request ID started finishes when its caller leaves, so the request sent again gets its answer.
		ctx := ctx
		if key != "" {
			ctx = context.WithoutCancel(ctx)
		}
		said, sent, err := s.trajectories.Upload(ctx, cfg, request.GetPath(), request.GetDestination(), request.GetValues(),
			request.GetKeep())
		if err != nil {
			return nil, trajectoriesrunner.Refused(err)
		}
		return &trajectoriesv1.UploadResponse{Message: said, Sent: sent}, nil
	})
}

func (s *service) Compress(ctx context.Context, request *trajectoriesv1.CompressRequest) (*trajectoriesv1.CompressResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.compressed.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*trajectoriesv1.CompressResponse, error) {
		job, err := s.trajectories.Compress(cfg, optionsOf(request.GetOptions()))
		if err != nil {
			return nil, trajectoriesrunner.Refused(err)
		}
		task, record := trajectoriesrunner.Current(s.trajectories, cfg, job)
		return &trajectoriesv1.CompressResponse{Job: task.Message(), Compression: record}, nil
	})
}

// Job returns one of the profile's compression jobs in full.
func (s *service) Job(ctx context.Context, request *trajectoriesv1.JobRequest) (*trajectoriesv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.trajectories.Job(cfg, request.GetId())
	if err != nil {
		return nil, trajectoriesrunner.Refused(err)
	}
	_, record := trajectoriesrunner.Current(s.trajectories, cfg, job)
	return &trajectoriesv1.JobResponse{Job: record}, nil
}
