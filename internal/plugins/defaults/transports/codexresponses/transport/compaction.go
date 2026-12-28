package transport

import (
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	codexconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/codexresponses/config"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
)

const (
	// fieldCompaction is the request field that turns provider compaction on.
	fieldCompaction = "context_management"
	// fieldThreshold is the token count inside fieldCompaction at which the provider summarizes.
	fieldThreshold = "compact_threshold"
	// compactMargin and compactShare reserve headroom below the local compaction trigger.
	compactMargin = 8192
	compactShare  = 0.8
	// leastThreshold is the smallest threshold derived from a token limit.
	leastThreshold = 1024
)

// refusedWords lists the wordings providers use to refuse a request field.
var refusedWords = []string{"unknown", "unsupported", "invalid", "unexpected", "not permitted", "not allowed", "unrecognized", "extra field",
	"no such", "bad request", "not supported"}

// Compacts returns the field that asks the provider to summarize the session, or nil when the setting is off, the model does not compact,
// the provider refused the field, the service at route's address does not take it, or neither the settings nor any known limit say at which
// size to summarize.
func (r *registrant) Compacts(settings *config.Config, route provider.Route, facts provider.Facts, trigger, window int) map[string]any {
	if facts.Compacts != provider.Yes || !settings.GetBool(codexconfig.Compaction) || !facts.Sends(fieldCompaction) {
		return nil
	}
	if _, hosted := (&client{r: r, route: route}).kinds(settings); hosted.ResponsesNoNativeCompaction {
		return nil
	}
	fallback := facts.CompactAt
	if fallback <= 0 {
		fallback = below(window)
	}
	threshold := compactThreshold(settings.GetInt(codexconfig.CompactThreshold), trigger, fallback)
	if threshold <= 0 {
		return nil
	}
	return map[string]any{fieldCompaction: []map[string]any{{"type": "compaction", fieldThreshold: threshold}}}
}

// Refused reports whether err says the provider refused the compaction field.
func (r *registrant) Refused(err error) (field string, refused bool) {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.StatusCode != 0 && failure.StatusCode != 400 {
		return "", false
	}
	text := strings.ToLower(failure.Message)
	if !strings.Contains(text, fieldCompaction) && !strings.Contains(text, fieldThreshold) {
		return "", false
	}
	if !slices.ContainsFunc(refusedWords, func(word string) bool { return strings.Contains(text, word) }) {
		return "", false
	}
	return fieldCompaction, true
}

// below returns a threshold with headroom below limit, or 0 if limit is unknown.
func below(limit int) int {
	switch {
	case limit <= 0:
		return 0
	case limit > compactMargin:
		return max(leastThreshold, limit-compactMargin)
	}
	return max(leastThreshold, int(float64(limit)*compactShare))
}

// compactThreshold returns the configured threshold capped below the local trigger, or fallback when neither is known.
func compactThreshold(set, trigger, fallback int) int {
	upper := below(trigger)
	switch {
	case set <= 0 && upper > 0:
		return upper
	case set <= 0:
		return fallback
	case upper == 0:
		return set
	}
	return max(leastThreshold, min(set, upper))
}
