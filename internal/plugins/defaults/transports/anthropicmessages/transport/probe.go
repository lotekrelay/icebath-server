package transport

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/provider"
)

// probe is the smallest Messages request: one user message and a single output token.
type probe struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens"`
	Messages  []probePrompt `json:"messages"`
}

type probePrompt struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Probe returns the address and body for the smallest Messages request to route. The address is where a request sent straight to its base
// URL goes. Probe also sets the Messages version in header unless header already has it.
func (r *registrant) Probe(route provider.Route, spec provider.Spec, header http.Header) (string, []byte) {
	if header.Get("anthropic-version") == "" {
		header.Set("anthropic-version", provider.AnthropicVersion)
	}
	address, err := messagesAddress(route.BaseURL, spec.MessagesAPIVersion)
	if err != nil {
		// A request to the address as written fails with the reason it cannot be reached.
		address = route.BaseURL
	}
	body, _ := json.Marshal(probe{Model: strings.TrimSpace(route.Model), MaxTokens: 1, Messages: []probePrompt{{Role: "user", Content: "ping"}}})
	return address, body
}

// Accepted reports whether an answer to the probe is a reply or a refusal by the Messages API itself, either of which takes a working key.
func (r *registrant) Accepted(status int, answer []byte) bool {
	return status == http.StatusOK || status == http.StatusBadRequest && protocolRefusal(answer)
}

// protocolRefusal reports whether body is the Messages protocol's own error object ({"type": "error", "error": {...}}), which a proxy's
// HTML error page is not.
func protocolRefusal(body []byte) bool {
	var answer struct {
		Type  string         `json:"type"`
		Error map[string]any `json:"error"`
	}
	return json.Unmarshal(body, &answer) == nil && answer.Type == "error" && answer.Error != nil
}
