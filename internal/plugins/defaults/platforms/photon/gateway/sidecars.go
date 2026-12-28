package gateway

import (
	"context"
	"sync"

	photonconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/photon/config"
)

// Sidecars are the connections that can run the managed sidecar, so it can be stopped while its files are replaced.
type Sidecars struct {
	mu   sync.Mutex
	live map[*bridge]bool
	// Replacements in progress, and the channel that closes once the last one is over
	held int
	over chan struct{}
	// Replacements begun so far
	round int
	// Managed sidecar starts in progress
	starts map[*start]bool
}

// start is a start of the managed sidecar that a replacement can end.
type start struct {
	stop context.CancelFunc
	// Closed once the start ended or its sidecar is known to its connection
	over chan struct{}
}

// add keeps b until its connection closes.
func (s *Sidecars) add(b *bridge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live = map[*bridge]bool{}
	}
	s.live[b] = true
}

// drop forgets b.
func (s *Sidecars) drop(b *bridge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, b)
}

// await waits until every replacement is over or ctx ends, and returns the round, which every replacement changes.
func (s *Sidecars) await(ctx context.Context) (int, error) {
	for {
		s.mu.Lock()
		held, over, round := s.held, s.over, s.round
		s.mu.Unlock()
		if held == 0 {
			return round, nil
		}
		select {
		case <-over:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// begin registers a start of the program found in round, and returns the context a replacement ends it with and the function that says it
// is over. It returns nil when a replacement began since that round.
func (s *Sidecars) begin(ctx context.Context, round int) (context.Context, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.round != round {
		return nil, nil
	}
	starting, stop := context.WithCancel(ctx)
	one := &start{stop: stop, over: make(chan struct{})}
	if s.starts == nil {
		s.starts = map[*start]bool{}
	}
	s.starts[one] = true
	return starting, func() {
		stop()
		s.mu.Lock()
		delete(s.starts, one)
		s.mu.Unlock()
		close(one.over)
	}
}

// Pause stops every connection's managed sidecar, even one that is still starting, while the program name is replaced. It returns a
// function that lets each connection start its sidecar again, or nil for another program.
func (s *Sidecars) Pause(name string) func() {
	if name != photonconfig.Program {
		return nil
	}
	s.mu.Lock()
	if s.held++; s.held == 1 {
		s.over = make(chan struct{})
	}
	s.round++
	starts := make([]*start, 0, len(s.starts))
	for one := range s.starts {
		one.stop()
		starts = append(starts, one)
	}
	live := make([]*bridge, 0, len(s.live))
	for b := range s.live {
		live = append(live, b)
	}
	s.mu.Unlock()
	for _, one := range starts {
		<-one.over
	}
	for _, b := range live {
		if program := b.current(); program != nil && program.managed {
			b.end(program)
		}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.held--; s.held == 0 {
			close(s.over)
		}
	}
}
