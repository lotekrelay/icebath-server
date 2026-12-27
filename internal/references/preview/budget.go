package preview

import (
	"errors"
	"strconv"
	"sync"
	"time"
)

const (
	// CoolLeast and coolMost bound a rate-limit cooldown.
	CoolLeast = time.Minute
	coolMost  = time.Hour
	// ReserveShare is the share of a source's quota below which previews stop going upstream until it resets.
	ReserveShare = 0.10
)

// Upstream is a failed call to a source.
type Upstream struct {
	Status int
	// Limited marks a rate-limited answer, and Cool is how long to stay away (zero when an existing cooldown already covers it).
	Limited bool
	Cool    time.Duration
	// Reason refines the answer in the previewer's own words.
	Reason string
}

func (u *Upstream) Error() string { return "upstream answered " + strconv.Itoa(u.Status) }

// LimitedFor returns a rate-limited failure that cools down for cool.
func LimitedFor(status int, cool time.Duration) *Upstream {
	return &Upstream{Status: status, Limited: true, Cool: cool}
}

// bucket is a token bucket: tokens left and when it was last refilled.
type bucket struct {
	tokens float64
	at     time.Time
}

// Rate is what a source's previews may spend: Burst lookups at once, and Refill more per second.
type Rate struct {
	Burst, Refill float64
}

// Budget holds a previewer's buckets and cooldowns, keyed by the credentials a lookup signs in with and their profile.
type Budget struct {
	mu      sync.Mutex
	buckets map[string]bucket
	cool    map[string]time.Time
}

// NewBudget returns an unspent budget.
func NewBudget() *Budget {
	return &Budget{buckets: map[string]bucket{}, cool: map[string]time.Time{}}
}

// Admit charges one upstream lookup to key, refusing while it cools down or is over budget.
func (b *Budget) Admit(key string, r Rate) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.cool[key].After(now) {
		return false
	}
	held, ok := b.buckets[key]
	if !ok {
		held = bucket{tokens: r.Burst, at: now}
	}
	held.tokens = min(r.Burst, held.tokens+max(0, now.Sub(held.at).Seconds())*r.Refill)
	held.at = now
	if held.tokens < 1 {
		b.buckets[key] = held
		return false
	}
	held.tokens--
	b.buckets[key] = held
	return true
}

// Cooling reports whether key is cooling down.
func (b *Budget) Cooling(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cool[key].After(time.Now())
}

// CoolFor keeps lookups charged to key away from upstream for d, never shortening a longer cooldown.
func (b *Budget) CoolFor(key string, d time.Duration) {
	if d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if until := time.Now().Add(d); until.After(b.cool[key]) {
		b.cool[key] = until
	}
}

// Call runs call, starting key's cooldown when the answer was rate limited.
func (b *Budget) Call(key string, call func() error) error {
	err := call()
	if u, ok := errors.AsType[*Upstream](err); ok && u.Cool > 0 {
		b.CoolFor(key, u.Cool)
	}
	return err
}

// Clamp bounds a cooldown.
func Clamp(d time.Duration) time.Duration {
	return min(coolMost, max(CoolLeast, d))
}
