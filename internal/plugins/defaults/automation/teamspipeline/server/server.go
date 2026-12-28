package server

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	pipelineconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/teamspipeline/words"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	teamspipelinev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/teamspipeline/v1/teamspipelinev1connect"
)

type service struct {
	config *config.Config
	teams  *pipeline.Pipeline
	// Answers to the Run requests that carried a request ID
	ran server.Receipts[*teamspipelinev1.JobResponse]
}

// lasting returns ctx without its cancellation when the request carries a request ID, so a request whose caller went away still
// finishes what it started and a repeat of it reads the answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register mounts TeamsPipelineService and says what turning meeting summaries on or off does wherever the setting is written.
func Register(registry *server.Registry, cfg *config.Config, teams *pipeline.Pipeline) {
	registry.Register(&service{config: cfg, teams: teams})
	cfg.Guard(pipelineconfig.Enabled, config.Guard{Noted: func(cfg *config.Config, key string, value any) (string, bool, error) {
		if err := cfg.Set(key, value); err != nil {
			return "", true, err
		}
		return words.Switched(teams, cfg), true, nil
	}})
}

func (s *service) Mount(services *connect.Server) {
	teamspipelinev1connect.RegisterTeamsPipelineServiceHandler(services, s)
}

// Reads lists the calls that only read the pipeline, which an agent process may make.
func (s *service) Reads() []string {
	return []string{teamspipelinev1connect.TeamsPipelineServiceStatusProcedure, teamspipelinev1connect.TeamsPipelineServiceJobsProcedure,
		teamspipelinev1connect.TeamsPipelineServiceJobProcedure, teamspipelinev1connect.TeamsPipelineServiceWatchProcedure}
}

// stamp converts t to a protobuf Timestamp, returning nil for zero times.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Job converts a pipeline Job to its protobuf representation.
func Job(job pipeline.Job) *teamspipelinev1.Job {
	out := &teamspipelinev1.Job{Id: job.ID, Status: job.Status, MeetingId: job.Meeting.ID, Title: job.Meeting.Subject, JoinUrl: job.Meeting.JoinURL,
		Tries: int32(job.Tries), Next: stamp(job.Next), Created: stamp(job.Created), Updated: stamp(job.Updated), Strategy: job.Strategy,
		Error: job.Error, Start: stamp(job.Meeting.Start), End: stamp(job.Meeting.End), Participants: job.Meeting.Participants}
	if job.Summary != nil {
		out.Title, out.Summary = job.Summary.Title, job.Summary.Markdown(job.Meeting.ID)
	}
	places := make([]string, 0, len(job.Delivered))
	for place, said := range job.Delivered {
		places = append(places, place+": "+said)
	}
	slices.Sort(places)
	out.Delivered = places
	return out
}

// Standing converts a pipeline Standing to its protobuf representation.
func Standing(standing pipeline.Standing) *teamspipelinev1.Standing {
	out := &teamspipelinev1.Standing{Enabled: standing.Enabled, From: standing.Creds.From, Tenant: standing.Creds.Tenant,
		Client: standing.Creds.Client, Missing: standing.Missing, Notify: standing.Notify, Secret: standing.Secret, Resources: standing.Resources,
		Deliver: standing.Deliver, Jobs: map[string]int32{}, Problems: standing.Problems, Warnings: standing.Warnings, Running: standing.Running}
	for status, n := range standing.Jobs {
		out.Jobs[status] = int32(n)
	}
	for _, sub := range standing.Subscriptions {
		out.Subscriptions = append(out.Subscriptions, &teamspipelinev1.Subscription{Id: sub.ID, Resource: sub.Resource, Change: sub.Change,
			Status: sub.Status, Expires: stamp(sub.Expires), Renewed: stamp(sub.Renewed), LastNotice: stamp(sub.LastNotice)})
	}
	if standing.Newest != nil {
		out.Newest = Job(*standing.Newest)
	}
	return out
}

func (s *service) Status(ctx context.Context, request *teamspipelinev1.ProfileRequest) (*teamspipelinev1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	standing := s.teams.Standing(cfg)
	return &teamspipelinev1.StatusResponse{Standing: Standing(standing), Said: words.Said(standing)}, nil
}

func (s *service) Jobs(ctx context.Context, request *teamspipelinev1.JobsRequest) (*teamspipelinev1.JobsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	jobs, err := jobsOf(cfg, request)
	if err != nil {
		return nil, err
	}
	return &teamspipelinev1.JobsResponse{Jobs: jobs}, nil
}

// jobsOf reads the jobs request asks for, refusing a status no job can have with InvalidArgument.
func jobsOf(cfg *config.Config, request *teamspipelinev1.JobsRequest) ([]*teamspipelinev1.Job, error) {
	if err := pipeline.CheckStatuses(request.GetStatuses()); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	jobs, err := pipeline.Jobs(cfg, request.GetStatuses(), int(request.GetLimit()))
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	out := make([]*teamspipelinev1.Job, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, Job(job))
	}
	return out, nil
}

func (s *service) Job(ctx context.Context, request *teamspipelinev1.JobRequest) (*teamspipelinev1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := pipeline.Summarized(cfg, request.GetId())
	if err != nil {
		return nil, server.Refuse(connect.CodeNotFound, err)
	}
	return &teamspipelinev1.JobResponse{Job: Job(job)}, nil
}

func (s *service) Run(ctx context.Context, request *teamspipelinev1.RunRequest) (*teamspipelinev1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.ran.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), id, func() (*teamspipelinev1.JobResponse, error) {
		job, err := pipeline.Retried(cfg, request.GetId())
		if err != nil {
			return nil, server.Refuse(connect.CodeNotFound, err)
		}
		ctx, cancel := context.WithTimeout(lasting(ctx, id), pipeline.RunLimit)
		defer cancel()
		ran, err := s.teams.Run(ctx, cfg, job.ID, request.GetForce())
		if err != nil && ran.ID == "" {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		msg := "Meeting summarized."
		if err != nil {
			msg = err.Error()
		}
		return &teamspipelinev1.JobResponse{Job: Job(ran), Said: msg}, nil
	})
}
