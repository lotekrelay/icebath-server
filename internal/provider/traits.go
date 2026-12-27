package provider

import (
	"cmp"
	"slices"
	"strings"
)

// Traits are the facts about an API format that code below the transports uses. The transport that serves the format states them.
type Traits struct {
	// The provider kind alone decides the format, so no provider setting offers it and neither settings nor model listings change it
	Fixed bool
	// The provider is another agent that runs as a program, and picks its own model unless a session sets the model
	Agent bool
	// Model listings never mention the format, so a provider set to it keeps it even when its models list other formats
	Unlisted bool
	// Requests take model aliases that the provider's list leaves out, which are often shorter than the listed ID
	Aliases bool
	// Lowercase endings for the request paths that serve the format, without a leading slash
	Paths []string
	// AI SDK packages that speak the format, by the lowercase name models.dev lists them under
	Packages []string
	// Lowercase names for the format in other programs' settings
	Names []string
	// Request fields that carry reasoning, ChatFields when empty
	Reasoning ReasoningFields
	// Request fields that ask for a service tier, or nil when the format uses the service_tier field. The function returns nil when
	// requests cannot ask for the tier.
	Tier func(tier string) map[string]any
}

// ReasoningFields returns the request fields that carry reasoning.
func (t Traits) ReasoningFields() ReasoningFields {
	return cmp.Or(t.Reasoning, ChatFields)
}

// tierFields returns the request fields that ask for tier, or nil when requests cannot ask for it.
func (t Traits) tierFields(tier string) map[string]any {
	if t.Tier != nil {
		return t.Tier(tier)
	}
	return map[string]any{"service_tier": tier}
}

// Describe sets the traits for the API formats that the registered transports serve.
func (r *Registry) Describe(traits func() map[APIMode]Traits) {
	r.traits = traits
}

// described returns the traits for every API format that a registered transport describes, or nil before Describe.
func (r *Registry) described() map[APIMode]Traits {
	if r == nil || r.traits == nil {
		return nil
	}
	return r.traits()
}

// Traits returns the traits of mode, or zero Traits when no registered transport describes it.
func (r *Registry) Traits(mode APIMode) Traits {
	return r.described()[mode]
}

// KnownMode reports whether mode is an API format that a provider setting may choose. A registered transport describes such a format and
// leaves it to the settings, or a registered provider kind declares it. Requests to a provider are refused when its format is missing a
// transport, and the refusal gives that reason, so a declared format still counts here when its transport is missing.
func (r *Registry) KnownMode(mode string) bool {
	if r == nil || mode == "" {
		return false
	}
	if traits, ok := r.described()[APIMode(mode)]; ok {
		return !traits.Fixed
	}
	for _, registrant := range r.leaves() {
		for _, spec := range registrant.Specs() {
			if spec.Mode == APIMode(mode) || slices.ContainsFunc(spec.Endpoints, func(endpoint Endpoint) bool { return endpoint.Mode == APIMode(mode) }) {
				return true
			}
		}
	}
	return false
}

// API selects the APIMode for a model with facts, given the mode from its provider's settings and its route's mode. A fixed mode
// stays, and so does one that model listings never name.
func (r *Registry) API(facts Facts, configured, current APIMode) APIMode {
	traits := r.described()
	switch {
	case traits[current].Fixed:
		return current
	case traits[current].Unlisted || traits[configured].Unlisted:
		return cmp.Or(configured, current)
	}
	if configured != "" && (len(facts.APIs) == 0 || slices.Contains(facts.APIs, configured)) {
		return configured
	}
	if len(facts.APIs) > 0 && !slices.Contains(facts.APIs, current) {
		return facts.APIs[0]
	}
	return current
}

// APIOfEndpoint returns the APIMode served at an endpoint path (such as /chat/completions or /v1/responses), or empty when no registered
// transport lists the path.
func (r *Registry) APIOfEndpoint(path string) APIMode {
	path = strings.ToLower(strings.TrimRight(strings.TrimSpace(path), "/"))
	return r.matching(func(traits Traits) int {
		longest := 0
		for _, ending := range traits.Paths {
			if strings.HasSuffix(path, ending) {
				longest = max(longest, len(ending))
			}
		}
		return longest
	})
}

// APIOfPackage returns the APIMode for an AI SDK package, or empty when no registered transport lists the package.
func (r *Registry) APIOfPackage(name string) APIMode {
	name = strings.ToLower(strings.TrimSpace(name))
	return r.matching(func(traits Traits) int { return btoi(slices.Contains(traits.Packages, name)) })
}

// APINamed returns the APIMode that another program's settings call name, or empty when no registered transport lists that name.
func (r *Registry) APINamed(name string) APIMode {
	name = strings.ToLower(name)
	return r.matching(func(traits Traits) int { return btoi(slices.Contains(traits.Names, name)) })
}

// matching returns the described mode that fits ranks highest, or empty when it ranks every mode 0. When ranks are equal, the mode with
// the name that sorts first wins.
func (r *Registry) matching(fits func(traits Traits) int) APIMode {
	var found APIMode
	best := 0
	for mode, traits := range r.described() {
		if rank := fits(traits); rank > best || rank == best && rank > 0 && mode < found {
			found, best = mode, rank
		}
	}
	return found
}
