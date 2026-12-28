package transport

import (
	"cmp"
	"slices"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
)

// Format describes one API format: its name for a person choosing a provider's request format, and the facts about its requests and
// replies that the rest of icebath uses. The transport that serves the format states them.
type Format struct {
	Mode         provider.APIMode
	Title, About string
	// Place in the list a client is offered, lowest first
	Order int
	// Requests go out over HTTP through Send
	Exchanges bool
	// Body field that can hold the whole request, or empty when the body always is the request
	Envelope string
	Marks    Marks
	// Every request carries an output limit
	Capped bool
	// Setting key that limits reply length on this format, or empty when the format does not have such a setting
	OutputLimit string
	// Replies may announce an action and end without taking it
	Announces bool
	// A request for a closing summary leaves out tool definitions
	SummaryWithoutTools bool
	// Providers may report a reply cut at the output limit as finished
	CutAsStop bool
	// Local servers may put the answer in the reasoning field
	AnswersInReasoning bool
	// Requests carry the reasoning from every earlier reply, not only from the newest one
	ReplaysReasoning bool
	// The extra_body fields a chat completions request carries to an address that serves only this format, or nil when it carries all of them
	Carried []string
	// Content type of a streamed reply, text/event-stream when empty
	StreamType string
	// Event stream frames carry each reply event base64-encoded under "bytes"
	Wrapped bool
	// Facts that code below the transports reads through the provider registry
	provider.Traits
}

// Marks describes an API format's prompt cache markers.
type Marks struct {
	// Request field that marks text to cache, cache_control when empty
	Field string
	// Request field with the object that contains the tool list, or empty when the list is in the request itself
	Tools string
	// Requests take the markers that Caching.Plan places
	Planned bool
	// The format itself defines the markers, so requests include them until the model is known to refuse them
	Native bool
	// Providers cache only marked text
	Only bool
}

// Describer is implemented by registrants that describe the API formats they serve.
type Describer interface {
	Formats() []Format
}

// Formats returns the API formats the registered transports describe, in the order a client lists them. The last registered description
// of a format wins, just like the last registered factory.
func (r *Registry) Formats() []Format {
	var out []Format
	for _, registrant := range r.wires() {
		described, ok := registrant.(Describer)
		if !ok {
			continue
		}
		for _, format := range described.Formats() {
			if at := slices.IndexFunc(out, func(known Format) bool { return known.Mode == format.Mode }); at >= 0 {
				out[at] = format
				continue
			}
			out = append(out, format)
		}
	}
	slices.SortStableFunc(out, func(a, b Format) int { return cmp.Or(cmp.Compare(a.Order, b.Order), cmp.Compare(a.Title, b.Title)) })
	return out
}

// Described returns the description of mode, or a zero Format when no registered transport describes it.
func (r *Registry) Described(mode provider.APIMode) Format {
	for _, format := range r.Formats() {
		if format.Mode == mode {
			return format
		}
	}
	return Format{}
}

// Format returns the description of the API format that requests on route use, or a zero Format when no registered transport describes it.
func (r *Registry) Format(route provider.Route) Format {
	return r.Described(wired(route, r.addressed(route)...).Mode)
}

// Traits returns what every described API format states for code below the transports, which cannot ask this registry.
func (r *Registry) Traits() map[provider.APIMode]provider.Traits {
	out := map[provider.APIMode]provider.Traits{}
	for _, format := range r.Formats() {
		out[format.Mode] = format.Traits
	}
	return out
}

// Choices returns the request formats a provider's settings offer.
func (r *Registry) Choices() []config.Option {
	var out []config.Option
	for _, format := range r.Formats() {
		if !format.Fixed {
			out = append(out, config.Option{Value: string(format.Mode), Title: format.Title, About: format.About})
		}
	}
	return out
}
