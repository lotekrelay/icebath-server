package server

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/hooksig"
)

// Signed is the default webhook kind for signed HTTP POST events.
const Signed = "signed"

// Kind defines how a webhook receives and verifies events.
type Kind struct {
	// Lowercase identifier stored on the hook and reported to clients (for example, signed or graph).
	Name string
	// Display title and short description.
	Title, About string
	// Posted is true when external senders POST directly to the listener using the hook secret.
	Posted bool
	// Changes lists the change types a hook of this kind may limit itself to (Hook.Changes), nil when the kind takes none.
	Changes []string
	// Check validates a hook before saving and populates derived fields, nil if no extra validation is needed.
	Check func(ctx context.Context, cfg *config.Config, hook *Hook) error
	// Address returns the display URL for the webhook, nil to use the default listener URL.
	Address func(cfg *config.Config, hook *Hook) string
	// Changed syncs external state when a hook is created, updated, or removed, nil if unused.
	Changed func(ctx context.Context, cfg *config.Config, name string)
	// Prompt builds the agent prompt for an event, nil to use the default template rendering.
	Prompt func(hook *Hook, payload any, event string) string
	// Detail returns extra status lines of the webhook (Hook.details), nil if none.
	Detail func(cfg *config.Config, hook *Hook) []string
	// Watched returns the files whose changes move the Detail lines of cfg's webhooks of this kind, so a watch of the webhook list hears
	// them. Nil when the details come from nothing on disk.
	Watched func(cfg *config.Config) []string
	// Renewal renews the external subscriptions this kind's hooks keep. It is nil when they do not keep any.
	Renewal Renewal
}

// Owner is something with external subscriptions, such as a webhook.
type Owner struct {
	// Key identifies the owner in a renewal, and Title is its display name.
	Key, Title string
}

// Renewed is what a renewal of external subscriptions did.
type Renewed struct {
	// Subscriptions renewed, made again, removed because nothing wants them, and found missing at the service
	Renewed, Made, Removed, Lost []string
	// What went wrong with single subscriptions, in sentences
	Problems []string
	// Said sums the renewal up in sentences.
	Said string
}

// Renewal keeps subscriptions with an external service. When other features keep subscriptions there too, it renews those as well.
type Renewal interface {
	// Owners returns what the service keeps subscriptions for in cfg's profile: hooks, and whatever other features keep them for.
	Owners(cfg *config.Config) []Owner
	// OwnerOf returns the key for hook's subscriptions.
	OwnerOf(hook *Hook) string
	// Renew renews the subscriptions kept for owner, or for every owner when it is empty. It makes missing subscriptions again and removes
	// unwanted subscriptions.
	Renew(ctx context.Context, cfg *config.Config, owner string) (Renewed, error)
}

// Registrant supplies webhook kinds to the registry.
type Registrant interface {
	Kinds() []Kind
}

type Registry struct {
	registrants []Registrant
	// Enclosing service, nil on the top-level registry.
	host *Service
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Kinds returns all registered webhook kinds in registration order.
func (r *Registry) Kinds() []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		kinds = append(kinds, registrant.Kinds()...)
	}
	return kinds
}

// Host returns the enclosing webhook service.
func (r *Registry) Host() *Service {
	return r.host
}

// renewal returns the Renewal for owner's subscriptions in cfg's profile, and the webhook in hooks that owns them. The hook is nil when
// another feature owns them. The Renewal is nil when nothing keeps subscriptions for owner.
func (r *Registry) renewal(cfg *config.Config, hooks map[string]*Hook, owner string) (Renewal, *Hook) {
	for _, hook := range hooks {
		if kind := r.of(hook); kind.Renewal != nil && kind.Renewal.OwnerOf(hook) == owner {
			return kind.Renewal, hook
		}
	}
	for _, kind := range r.Kinds() {
		if kind.Renewal != nil && slices.ContainsFunc(kind.Renewal.Owners(cfg), func(known Owner) bool { return known.Key == owner }) {
			return kind.Renewal, nil
		}
	}
	return nil, nil
}

// kind looks up a registered kind by name, defaulting empty names to Signed.
func (r *Registry) kind(name string) (Kind, bool) {
	if name == "" {
		name = Signed
	}
	kinds := r.Kinds()
	if i := slices.IndexFunc(kinds, func(k Kind) bool { return k.Name == name }); i >= 0 {
		return kinds[i], true
	}
	return Kind{Name: name, Title: name, Posted: true}, false
}

// of returns the kind for hook, falling back to Signed if unregistered.
func (r *Registry) of(hook *Hook) Kind {
	kind, _ := r.kind(hook.Kind)
	return kind
}

// Fill expands template placeholders ({dotted.field}, {event_type}, {__raw__}) from payload.
func Fill(template string, payload any, event string) string {
	return fill(template, payload, event, "null")
}

// Shown formats value as indented JSON within the webhook event context budget.
func Shown(value any) string {
	return dumped(value, eventBudget)
}

// Load returns all webhooks for the profile, including declared routes.
func (s *Service) Load(cfg *config.Config) (map[string]*Hook, error) {
	return s.routes(context.Background(), cfg)
}

// Carry signs and routes an internal event to the named webhook through the active runner for the profile.
func (s *Service) Carry(ctx context.Context, cfg *config.Config, name, event, id string, body []byte) (int, map[string]any) {
	hooks, err := s.routes(ctx, cfg)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": "Failed to load webhooks."}
	}
	hook := hooks[normalName(name)]
	if hook == nil {
		return http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "Webhook " + name + " was not found."}
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("User-Agent", "icebath")
	header.Set(icebathEvent, event)
	header.Set(icebathDelivery, id)
	hooksig.Sign(hooksig.Icebath, header, body, hook.Secret, time.Now())
	return s.route(ctx, cfg, hook.Name, header, body, true)
}
