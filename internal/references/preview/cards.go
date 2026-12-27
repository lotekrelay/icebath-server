package preview

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	// cacheMost bounds each previewer's cache.
	cacheMost = 256
	// lanes is how many upstream lookups run at once per previewer. More wait for a free lane.
	lanes = 4
)

// entry is one cached answer: a record or a failure, good until until.
type entry[T any] struct {
	key    string
	until  time.Time
	record *T
	fail   *Failure
}

// flight is a lookup in progress. Later callers with the same key wait for it.
type flight[T any] struct {
	done   chan struct{}
	record *T
	fail   *Failure
}

// Records is one previewer's bounded cache, its lookups in flight and its lanes. A record is what the previewer keeps for an item, and the
// previewer makes everything it answers about that item from it, such as its card and its typed answer. Those answers then agree, and
// one lookup serves all of them.
type Records[T any] struct {
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
	flights map[string]*flight[T]
	lanes   chan struct{}
}

// NewRecords returns an empty cache.
func NewRecords[T any]() *Records[T] {
	return &Records[T]{order: list.New(), entries: map[string]*list.Element{}, flights: map[string]*flight[T]{},
		lanes: make(chan struct{}, lanes)}
}

// claim returns a fresh cached answer (hit true), or the expired record kept for rate-limited answers, the flight to wait on or lead,
// and whether the caller leads it.
func (r *Records[T]) claim(key string, now time.Time) (hit bool, record *T, fail *Failure, expired *T, f *flight[T], leader bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if element, ok := r.entries[key]; ok {
		e := element.Value.(*entry[T])
		if e.until.After(now) {
			r.order.MoveToFront(element)
			return true, e.record, e.fail, nil, nil, false
		}
		// An expired record stays cached: it answers while the source is out of budget or cooling down.
		expired = e.record
	}
	if f, ok := r.flights[key]; ok {
		return false, nil, nil, expired, f, false
	}
	f = &flight[T]{done: make(chan struct{})}
	r.flights[key] = f
	return false, nil, nil, expired, f, true
}

// store caches an answer for keep, evicting the least recently used answers past the bound.
func (r *Records[T]) store(key string, record *T, fail *Failure, keep time.Duration, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := &entry[T]{key: key, until: now.Add(keep), record: record, fail: fail}
	if element, ok := r.entries[key]; ok {
		element.Value = e
		r.order.MoveToFront(element)
	} else {
		r.entries[key] = r.order.PushFront(e)
	}
	for r.order.Len() > cacheMost {
		oldest := r.order.Back()
		r.order.Remove(oldest)
		delete(r.entries, oldest.Value.(*entry[T]).key)
	}
}

// land finishes a flight with its outcome and wakes every waiter.
func (r *Records[T]) land(key string, f *flight[T], record *T, fail *Failure) {
	r.mu.Lock()
	if r.flights[key] == f {
		delete(r.flights, key)
	}
	r.mu.Unlock()
	f.record, f.fail = record, fail
	close(f.done)
}

// Look answers key from the cache, a shared flight, or resolve. Cache hits and waiters never take a lane: only the leader's upstream
// lookup does. The leader resolves on its own goroutine with a context detached from its caller and bounded by wait, so a cancelled
// caller never poisons the answer the others wait for. resolve returns the record and how long to keep it, or a failure and how long to
// keep that (zero: never cached, the expired record answers instead when there is one).
func (r *Records[T]) Look(ctx context.Context, key string, wait time.Duration, down *Failure,
	resolve func(ctx context.Context, expired *T) (*T, *Failure, time.Duration)) (*T, error) {
	hit, record, fail, expired, f, leader := r.claim(key, time.Now())
	if hit {
		return answer(record, fail)
	}
	if leader {
		detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
		go func() {
			defer cancel()
			record, fail := r.lead(detached, key, down, expired, resolve)
			r.land(key, f, record, fail)
		}()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-f.done:
		return answer(f.record, f.fail)
	case <-timer.C:
		return nil, down
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// lead waits for a free lane and runs resolve, caching what it says to keep and turning a panic into a short-lived outage. A lookup
// that does not get a free lane before ctx ends answers down and is not cached.
func (r *Records[T]) lead(ctx context.Context, key string, down *Failure, expired *T,
	resolve func(ctx context.Context, expired *T) (*T, *Failure, time.Duration)) (record *T, fail *Failure) {
	select {
	case r.lanes <- struct{}{}:
		defer func() { <-r.lanes }()
	case <-ctx.Done():
		return nil, down
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Str("lookup", key).Interface("panic", recovered).Msg("A link preview lookup failed unexpectedly")
			record, fail = nil, down
			r.store(key, nil, down, ErrorKeep, time.Now())
		}
	}()
	record, fail, keep := resolve(ctx, expired)
	if keep > 0 {
		r.store(key, record, fail, keep, time.Now())
	}
	return record, fail
}

// ErrorKeep is how long a failure that is not a missing item is cached.
const ErrorKeep = time.Minute

// answer returns a copy of record, or fail as an error.
func answer[T any](record *T, fail *Failure) (*T, error) {
	if fail != nil {
		return nil, fail
	}
	copied := *record
	return &copied, nil
}
