package server

import (
	"context"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/install"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	updatev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/update/v1"
)

// appliedMost is how many updates started with a request ID applying holds, the oldest forgotten first.
const appliedMost = 16

// lasting returns the context the work of a request runs under: ctx, or for a request that carries the request ID id, ctx without its
// cancellation, so the first request finishes what it started after its connection dropped and the request sent again reads its answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// asker names whose request it is and what it acts on, for the request IDs of UpdateService: the window of the request, its profile and
// this installation.
func asker(ctx context.Context) string {
	return server.WindowID(ctx) + "\x00" + server.Window(ctx) + "\x00" + install.ID()
}

// applying holds the updates Apply started for a request ID while they run and for a while after, so an Apply stream sent again with the
// same ID follows the update the first one started, from its first event, instead of starting another. The zero value is ready to use.
type applying struct {
	mu    sync.Mutex
	taken map[string]*applied
	// Keys of taken in the order their first request arrived, the oldest first
	order []string
}

// applied is one update Apply started for a request ID: the events it sent so far and how it ended.
type applied struct {
	mu     sync.Mutex
	events []*updatev1.ApplyResponse
	// changed closes when an event is added or the update ends, and a new one takes its place
	changed chan struct{}
	ended   bool
	failed  error
}

// hold returns the update held under key, or holds a new one and reports that the caller's request is the first under key.
func (a *applying) hold(key string) (*applied, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if held := a.taken[key]; held != nil {
		return held, false
	}
	if a.taken == nil {
		a.taken = map[string]*applied{}
	}
	held := &applied{changed: make(chan struct{})}
	a.taken[key] = held
	a.order = append(a.order, key)
	if over := len(a.order) - appliedMost; over > 0 {
		for _, old := range a.order[:over] {
			delete(a.taken, old)
		}
		a.order = slices.Delete(a.order, 0, over)
	}
	return held, true
}

// drop forgets held, the update held under key, so a request sent again with its ID starts an update again.
func (a *applying) drop(key string, held *applied) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.taken[key] != held {
		return
	}
	delete(a.taken, key)
	if at := slices.Index(a.order, key); at >= 0 {
		a.order = slices.Delete(a.order, at, at+1)
	}
}

// add records event and wakes the streams that follow the update.
func (r *applied) add(event *updatev1.ApplyResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	close(r.changed)
	r.changed = make(chan struct{})
}

// end records how the update ended, err nil for an update that gave its last event, and wakes the streams that follow it.
func (r *applied) end(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended, r.failed = true, err
	close(r.changed)
	r.changed = make(chan struct{})
}

// last returns the last event of the update, nil before the first.
func (r *applied) last() *updatev1.ApplyResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.events) == 0 {
		return nil
	}
	return r.events[len(r.events)-1]
}

// follow sends the events of the update to send from the first on, as they come, and once the update ended and its last event was sent
// returns how it ended. It returns early with the error of send, or of ctx when the stream ends first.
func (r *applied) follow(ctx context.Context, send func(*updatev1.ApplyResponse) error) error {
	sent := 0
	for {
		r.mu.Lock()
		events, ended, failed, changed := r.events[sent:], r.ended, r.failed, r.changed
		r.mu.Unlock()
		for _, event := range events {
			if err := send(event); err != nil {
				return err
			}
		}
		sent += len(events)
		if ended {
			return failed
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
