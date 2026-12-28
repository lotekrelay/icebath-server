package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	extensionsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

// activation converts an extension activation into its wire form, nil when there is none.
func activation(a *extensions.Activation) *extensionsv1.Activation {
	if a == nil {
		return nil
	}
	out := &extensionsv1.Activation{Name: a.Name, Commands: a.Commands, Hooks: a.Hooks, Apps: a.Apps, Locales: a.Locales, Skills: a.Skills,
		Tools: a.Tools, Prompts: a.Prompts, Failed: a.Failed, Notice: a.Notice}
	for _, server := range a.Servers {
		out.Servers = append(out.Servers, &extensionsv1.ActivatedServer{Name: server.Name, Connected: server.Connected, Tools: int32(server.Tools),
			Error: server.Error})
	}
	return out
}

func (s *service) UpdateAll(ctx context.Context, request *extensionsv1.UpdateAllRequest) (*extensionsv1.UpdateAllResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.moved.Once(ctx, whose(cfg), id, func() (*extensionsv1.UpdateAllResponse, error) {
		plan := s.host.UpdateAll(lasting(ctx, id), cfg, request.GetApply())
		out := &extensionsv1.UpdateAllResponse{Current: int32(plan.Current)}
		if plan.Err != nil {
			out.Error = plan.Err.Error()
		}
		for _, move := range plan.Movable {
			out.Movable = append(out.Movable, &extensionsv1.PlannedUpdate{Name: move.Name, From: move.From, To: move.To,
				Source: move.Source})
		}
		for _, skip := range plan.Skipped {
			out.Skipped = append(out.Skipped, &extensionsv1.SkippedUpdate{Name: skip.Name, Reason: skip.Reason})
		}
		for _, done := range plan.Outcomes {
			out.Outcomes = append(out.Outcomes, &extensionsv1.UpdateOutcome{Name: done.Name, Status: done.Status, Detail: done.Detail,
				Activation: activation(done.Activation)})
		}
		return out, nil
	})
}

// idleState converts an idle task state into its wire form.
func idleState(state extensions.IdleState) *extensionsv1.IdleTaskState {
	out := &extensionsv1.IdleTaskState{Extension: state.Extension, Task: state.Task, About: state.About, Registered: state.Registered,
		Paused: state.Paused, Runs: int32(state.Runs), Status: state.Status, Summary: state.Summary, Error: state.Error, Took: state.Took}
	if !state.Last.IsZero() {
		out.Last = timestamppb.New(state.Last)
	}
	if !state.Next.IsZero() {
		out.Next = timestamppb.New(state.Next)
	}
	return out
}

func (s *service) IdleTasks(ctx context.Context, request *extensionsv1.IdleTasksRequest) (*extensionsv1.IdleTasksResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &extensionsv1.IdleTasksResponse{}
	for _, state := range s.host.IdleTasks(cfg, request.GetExtension()) {
		out.Tasks = append(out.Tasks, idleState(state))
	}
	return out, nil
}

func (s *service) PauseIdleTask(ctx context.Context, request *extensionsv1.PauseIdleTaskRequest) (*extensionsv1.IdleTaskState, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state, err := s.host.PauseIdleTask(cfg, request.GetExtension(), request.GetTask(), request.GetPaused())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	return idleState(state), nil
}

func (s *service) Events(ctx context.Context, request *extensionsv1.EventsRequest, out extensionsv1connect.ExtensionServiceEventsServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	events, stop := s.host.Hear(cfg.Profile(), request.GetNames()...)
	defer stop()
	// After subscribing, send the sequence 0 ready sentinel so clients know when live delivery starts.
	if err := out.Send(&extensionsv1.ExtensionEvent{Sequence: 0, At: timestamppb.Now()}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case event := <-events:
			if err := out.Send(&extensionsv1.ExtensionEvent{Name: event.Name, Extension: event.Extension, Event: event.Event,
				Payload: event.Payload, At: timestamppb.New(event.At), Sequence: event.Sequence, Dropped: event.Dropped}); err != nil {
				return err
			}
		}
	}
}

// presence converts catalog presence states into their wire form.
func presence(states []extensions.PresenceState) *extensionsv1.PresenceResponse {
	out := &extensionsv1.PresenceResponse{}
	for _, state := range states {
		out.Entries = append(out.Entries, &extensionsv1.Presence{Name: state.Name, Title: state.Title, Description: state.Description,
			Tier: state.Tier, Platforms: state.Platforms, State: state.State, Sentence: state.Sentence, Disclosure: state.Disclosure})
	}
	return out
}

func (s *service) Presence(ctx context.Context, request *extensionsv1.PresenceRequest) (*extensionsv1.PresenceResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return presence(s.host.Presence(ctx, cfg, request.GetNames())), nil
}

func (s *service) Onboarding(ctx context.Context, request *extensionsv1.OnboardingRequest) (*extensionsv1.PresenceResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return presence(s.host.Onboarding(ctx, cfg)), nil
}
