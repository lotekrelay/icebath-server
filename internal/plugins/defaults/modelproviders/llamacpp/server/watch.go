package server

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	llamacppv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
)

// WatchOverview streams the overview at once and again each time it changes. A change of jobs alone puts the jobs as they are into the
// overview last sent, and any other change reads the whole overview again.
func (s *service) WatchOverview(ctx context.Context, request *llamacppv1.OverviewRequest,
	stream llamacppv1connect.LocalModelsServiceWatchOverviewServerStream) error {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	configured, stop := settled(cfg)
	defer stop()
	var last *llamacppv1.OverviewResponse
	whole := true
	for {
		jobs, shifted := s.engine.JobsChanged(), s.engine.OverviewChanged()
		var message *llamacppv1.OverviewResponse
		if whole {
			message = Overview(s.verbs.Overview(ctx, cfg), s.engine)
		} else {
			message = proto.CloneOf(last)
			message.Jobs = Jobs(s.verbs.Jobs())
		}
		if ctx.Err() != nil {
			return nil
		}
		if last == nil || !proto.Equal(message, last) {
			if err := stream.Send(message); err != nil {
				return err
			}
		}
		last = message
		whole = false
		select {
		case <-ctx.Done():
			return nil
		case <-jobs:
		case <-shifted:
			whole = true
		case <-configured:
			whole = true
		}
		// Changes that came together are all read, whichever of them woke the wait.
		whole = whole || fired(shifted) || fired(configured)
	}
}

// WatchCatalog streams the catalog at once and again each time it changes.
func (s *service) WatchCatalog(ctx context.Context, request *llamacppv1.CatalogRequest,
	stream llamacppv1connect.LocalModelsServiceWatchCatalogServerStream) error {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	configured, stop := settled(cfg)
	defer stop()
	var last *llamacppv1.CatalogResponse
	for {
		restocked := s.engine.CatalogChanged()
		message := Catalog(s.verbs.Catalog(ctx, cfg))
		if ctx.Err() != nil {
			return nil
		}
		if last == nil || !proto.Equal(message, last) {
			if err := stream.Send(message); err != nil {
				return err
			}
			last = message
		}
		select {
		case <-ctx.Done():
			return nil
		case <-restocked:
		case <-configured:
		}
	}
}

// settled returns a channel that holds a value after any setting or environment file of cfg changed, and the function that stops
// following them. The settings follower calls back on its own goroutine, which must not block, so a change that finds the channel
// full is already told.
func settled(cfg *config.Config) (<-chan struct{}, func()) {
	changed := make(chan struct{}, 1)
	stop := cfg.Follow(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	return changed, stop
}

// fired reports whether signal closed or holds a value, taking the value.
func fired(signal <-chan struct{}) bool {
	select {
	case <-signal:
		return true
	default:
		return false
	}
}
