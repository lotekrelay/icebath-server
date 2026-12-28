package transport

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/models"
	anthropicconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/anthropicmessages/config"
	promptcacheconfig "github.com/lotekrelay/icebath-server/v2/internal/promptcache/config"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/sessions/v1"
)

// messagesClient returns a test Anthropic Messages client with prompt caching disabled.
func messagesClient(t *testing.T, spec provider.Spec) *client {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	wires := transport.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	anthropicconfig.Register(cfg)
	promptcacheconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(promptcacheconfig.TTL, promptcacheconfig.Off); err != nil {
		t.Fatal(err)
	}
	r := &registrant{config: cfg, providers: &providers.Registry, models: catalog, registry: &wires.Registry,
		rejected: &rejections{dir: filepath.Join(dir, "cache"), sessions: map[string]map[string]bool{}}}
	route := provider.Route{Provider: "provider-a", Spec: spec.Name, Model: "model-a", BaseURL: "http://127.0.0.1:9", APIKey: "key-a",
		Mode: provider.ModeAnthropicMessages, Resolved: &spec}
	return &client{r: r, route: route}
}

// bodyOf builds a request body using explicit facts.
func (c *client) bodyOf(t *testing.T, request *provider.Request, facts provider.Facts) map[string]any {
	t.Helper()
	known := transport.Know(t.Context(), nil, c.r.config, c.route, request.Model)
	known.Facts = facts
	known.Facts.ID = request.Model
	p, err := c.prepare(t.Context(), request, known)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}
	return p.body
}

// sameJSON compares value against the expected JSON string.
func sameJSON(t *testing.T, what string, value any, want string) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got, expected any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("invalid expected JSON for %s: %v", what, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("%s mismatch:\n%s\nwant\n%s", what, data, want)
	}
}

// lookup is a sample tool definition.
var lookup = []map[string]any{{"type": "function", "function": map[string]any{"name": "lookup", "description": "Looks a word up",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"word": map[string]any{"type": "string"}},
		"required": []any{"word"}}}}}

// toolHistory returns a conversation containing a tool call and result.
func toolHistory() []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Answer briefly."},
		{Role: sessionsv1.Role_ROLE_USER, Text: "Define ice."},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Looking it up.", ToolCalls: []*sessionsv1.ToolCall{{Id: "call_1", Name: "lookup",
			Arguments: `{"word":"ice"}`}}},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call_1", Text: "Frozen water."},
	}
}

// historyBlocks is the expected block-encoded tool history.
const historyBlocks = `[
	{"role": "user", "content": "Define ice."},
	{"role": "assistant", "content": [{"type": "text", "text": "Looking it up."},
		{"type": "tool_use", "id": "call_1", "name": "lookup", "input": {"word": "ice"}}]},
	{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "call_1", "content": "Frozen water."}]}
]`

// historyText is the expected text-encoded tool history with a trailing empty user turn.
const historyText = `[
	{"role": "user", "content": "Define ice."},
	{"role": "assistant", "content": [{"type": "text", "text": "Looking it up.\n[Tool calls:\n  lookup({\"word\":\"ice\"})\n]"},
		{"type": "text", "text": "[Tool result call_1]: Frozen water."}]},
	{"role": "user", "content": "(empty message)"}
]`

// TestNoneKeepsTheToolsAndTheirHistory verifies that tool_choice="none" keeps tools and block-encoded tool history.
func TestNoneKeepsTheToolsAndTheirHistory(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	for _, given := range []any{"none", map[string]any{"type": "none"}} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup,
			Extra: map[string]any{"tool_choice": given}}, provider.Facts{})
		sameJSON(t, "tool choice", body["tool_choice"], `{"type": "none"}`)
		sameJSON(t, "messages", body["messages"], historyBlocks)
		sameJSON(t, "system", body["system"], `"Answer briefly."`)
		if tools, _ := body["tools"].([]any); len(tools) != 1 || tools[0].(map[string]any)["name"] != "lookup" {
			t.Errorf("unexpected tools: %v", body["tools"])
		}
	}
}

// TestNoneWhereTheEndpointRefusedItGoesWithoutTools verifies that once "none" is refused, tools and tool_choice are omitted and tool history becomes text.
func TestNoneWhereTheEndpointRefusedItGoesWithoutTools(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	request := &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: map[string]any{"tool_choice": "none"}}
	for _, lesson := range [][2]string{{"tool_choice.type", provider.RemedyDrop}, {"tool_choice", provider.RemedyDrop},
		{"tool_choice.type", provider.OneOf("auto", "any", "tool")}} {
		facts := provider.Facts{}
		facts.Refuse(lesson[0], lesson[1])
		body := c.bodyOf(t, request, facts)
		if _, sent := body["tools"]; sent {
			t.Errorf("lesson %v unexpectedly kept tools: %v", lesson, body["tools"])
		}
		if _, sent := body["tool_choice"]; sent {
			t.Errorf("lesson %v unexpectedly kept tool_choice: %v", lesson, body["tool_choice"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
	facts := provider.Facts{}
	facts.Refuse("tool_choice.type", provider.OneOf("auto", "none"))
	body := c.bodyOf(t, request, facts)
	sameJSON(t, "tool choice", body["tool_choice"], `{"type": "none"}`)
	sameJSON(t, "messages", body["messages"], historyBlocks)
}

// TestToollessRequestsSendHistoryAsText verifies that requests without tools encode tool history as text and omit tool_choice.
func TestToollessRequestsSendHistoryAsText(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	cases := []struct {
		tools []map[string]any
		facts provider.Facts
	}{{nil, provider.Facts{}}, {lookup, provider.Facts{Tools: provider.No}}}
	for _, given := range cases {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: given.tools,
			Extra: map[string]any{"tool_choice": "required"}}, given.facts)
		_, tools := body["tools"]
		_, chosen := body["tool_choice"]
		if tools || chosen {
			t.Errorf("toolless request unexpectedly sent tools=%v tool_choice=%v", body["tools"], body["tool_choice"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
	plain := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Define ice."},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Frozen water."}, {Role: sessionsv1.Role_ROLE_USER, Text: "And snow?"}}
	body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: plain}, provider.Facts{})
	sameJSON(t, "messages", body["messages"], `[{"role": "user", "content": "Define ice."},
		{"role": "assistant", "content": [{"type": "text", "text": "Frozen water."}]}, {"role": "user", "content": "And snow?"}]`)
}

// TestToolChoicesGoInTheAPIsShape verifies OpenAI and Anthropic tool_choice conversion and reserved tool aliasing.
func TestToolChoicesGoInTheAPIsShape(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a", ReservedTools: []string{"lookup"}})
	for _, check := range []struct {
		extra map[string]any
		want  string
	}{
		{nil, `{"type": "auto"}`},
		{map[string]any{"tool_choice": "auto"}, `{"type": "auto"}`},
		{map[string]any{"tool_choice": "required"}, `{"type": "any"}`},
		{map[string]any{"tool_choice": map[string]any{"type": "any", "disable_parallel_tool_use": true}},
			`{"type": "any", "disable_parallel_tool_use": true}`},
		{map[string]any{"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}},
			`{"type": "tool", "name": "icebath_lookup"}`},
		{map[string]any{"tool_choice": map[string]any{"type": "tool", "name": "lookup"}}, `{"type": "tool", "name": "icebath_lookup"}`},
		{map[string]any{"tool_choice": "lookup"}, `{"type": "tool", "name": "icebath_lookup"}`},
		{map[string]any{"extra_body": map[string]any{"tool_choice": "required"}}, `{"type": "any"}`},
		{map[string]any{"tool_choice": "required", "extra_body": map[string]any{"tool_choice": "none"}}, `{"type": "any"}`},
	} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: check.extra},
			provider.Facts{})
		sameJSON(t, "tool choice", body["tool_choice"], check.want)
		if tools, _ := body["tools"].([]any); len(tools) != 1 || tools[0].(map[string]any)["name"] != "icebath_lookup" {
			t.Errorf("extra=%v sent unexpected tools: %v", check.extra, body["tools"])
		}
		sameJSON(t, "messages", body["messages"], historyBlocks)
	}
}

// TestToolHistoryAsTextReadsEveryPart verifies text serialization for multipart tool results, unnamed calls, and trailing assistant turns.
func TestToolHistoryAsTextReadsEveryPart(t *testing.T) {
	given := []map[string]any{
		{"role": "user", "content": "Show the chart."},
		{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "call_2", "type": "function",
			"function": map[string]any{}}}, "anthropic_content_blocks": []any{map[string]any{"type": "tool_use", "id": "call_2"}}},
		{"role": "tool", "tool_call_id": "call_2", "content": []any{map[string]any{"type": "text", "text": "Drawn."},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}}}},
		{"role": "assistant", "content": "Here it is."},
	}
	sameJSON(t, "messages", toolless(given), `[
		{"role": "user", "content": "Show the chart."},
		{"role": "assistant", "content": "[Tool calls:\n  tool()\n]"},
		{"role": "assistant", "content": "[Tool result call_2]: Drawn.\n[non-text content]"},
		{"role": "assistant", "content": "Here it is."}
	]`)
	if _, kept := given[1]["tool_calls"]; !kept {
		t.Error("toolless mutated input messages")
	}
	plain := []map[string]any{{"role": "user", "content": "Hi."}}
	if out := toolless(plain); len(out) != 1 || out[0]["content"] != "Hi." {
		t.Errorf("unexpected output for messages without tool history: %v", out)
	}
}

// cloudBase is the default address of the claimant kind.
const cloudBase = "https://api.cloud-a.test/v1"

// claimant is a mock registrant whose kind claims the hosts under cloud-a.test and, resolved for any address but its default one,
// declares Vertex AI's variant of the Messages format.
type claimant struct{}

func (claimant) Specs() []provider.Spec {
	return []provider.Spec{{Name: "cloud-a", BaseURL: cloudBase, Hostnames: []string{"cloud-a.test"},
		Resolve: func(spec provider.Spec, _ config.View) provider.Spec {
			if spec.BaseURL != cloudBase {
				spec.MessagesPlatform = provider.PlatformVertex
			}
			return spec
		}}}
}

// TestAClaimingKindIsResolvedForTheRoutesAddress verifies that the kind claiming the address of another kind's route is resolved for
// that address, so a Messages platform it declares only there applies to the route, and that it declares none at its default address.
func TestAClaimingKindIsResolvedForTheRoutesAddress(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "custom-b", Mode: provider.ModeAnthropicMessages})
	c.r.providers.Register(claimant{})
	for address, want := range map[string]string{
		"https://region-a.cloud-a.test/v1/projects/p/locations/region-a": onVertex,
		cloudBase: direct,
	} {
		c.route.BaseURL = address
		spec, hosted := c.kinds(c.r.config)
		if hosted.Name != "cloud-a" || hosted.BaseURL != address {
			t.Fatalf("the kind claiming %s is %q at %q, want cloud-a resolved there", address, hosted.Name, hosted.BaseURL)
		}
		if got := platform(c.route, spec, hosted); got != want {
			t.Errorf("a route to %s goes to platform %q, want %q", address, got, want)
		}
	}
}

// TestTheProbeGoesWhereRequestsGo verifies that the probe goes to the same address as a normal request to the same base URL, whether that
// base ends in /v1, in a slash or in its own query. The provider kind's declared api-version is added only when the base does not include
// an api-version. A base that a request cannot reach is left as written.
func TestTheProbeGoesWhereRequestsGo(t *testing.T) {
	r := &registrant{}
	const dated = "?api-version=2025-04-15"
	for _, c := range []struct{ base, version, want string }{
		{"https://proxy.example.com/anthropic", "", "https://proxy.example.com/anthropic/v1/messages"},
		{"https://proxy.example.com/anthropic/v1", "", "https://proxy.example.com/anthropic/v1/messages"},
		{"https://proxy.example.com/anthropic/v1/", "", "https://proxy.example.com/anthropic/v1/messages"},
		{"https://proxy.example.com", "2025-04-15", "https://proxy.example.com/v1/messages" + dated},
		{"https://proxy.example.com/v1?tenant=a", "", "https://proxy.example.com/v1/messages?tenant=a"},
		{"https://proxy.example.com/anthropic?api-version=2024-01-01", "2025-04-15",
			"https://proxy.example.com/anthropic/v1/messages?api-version=2024-01-01"},
		{"https://proxy.example.com/anthropic/v1/?api-version=2024-01-01", "",
			"https://proxy.example.com/anthropic/v1/messages?api-version=2024-01-01"},
	} {
		route, spec := provider.Route{BaseURL: c.base, Model: "model-a"}, provider.Spec{MessagesAPIVersion: c.version}
		if got, _ := r.Probe(route, spec, http.Header{}); got != c.want {
			t.Errorf("Probe of %s with version %q goes to %s, want %s", c.base, c.version, got, c.want)
		}
		if got, _, err := (&prepared{where: direct, route: route, spec: spec, hosted: spec}).target(false); err != nil || got != c.want {
			t.Errorf("a request to %s with version %q goes to %s, %v, want %s", c.base, c.version, got, err, c.want)
		}
	}
	if got, _ := r.Probe(provider.Route{BaseURL: "proxy.example.com"}, provider.Spec{}, http.Header{}); got != "proxy.example.com" {
		t.Errorf("Probe of a base without a scheme goes to %s, want the base as it is written", got)
	}
}

// TestTheProbeAsksForOneToken verifies that the smallest request is one user message to the route's model with a single output token, that
// it sets the Messages version unless the headers already do, and that it does not change any other header.
func TestTheProbeAsksForOneToken(t *testing.T) {
	r := &registrant{}
	route := provider.Route{BaseURL: "https://proxy.example.com", Model: " vendor/model-b "}
	header := http.Header{"X-Api-Key": {"key-a"}}
	_, body := r.Probe(route, provider.Spec{}, header)
	sameJSON(t, "probe", json.RawMessage(body), `{"model": "vendor/model-b", "max_tokens": 1, "messages": [{"role": "user", "content": "ping"}]}`)
	if want := (http.Header{"X-Api-Key": {"key-a"}, "Anthropic-Version": {provider.AnthropicVersion}}); !reflect.DeepEqual(header, want) {
		t.Errorf("headers of the probe = %v, want %v", header, want)
	}
	header.Set("anthropic-version", "2030-01-01")
	r.Probe(route, provider.Spec{}, header)
	if got := header.Get("anthropic-version"); got != "2030-01-01" {
		t.Errorf("the probe changed the Messages version the headers name to %q", got)
	}
}

// TestOnlyTheMessagesAPIAcceptsTheProbe verifies that a reply and a refusal in the protocol's own error object prove a working key, and that
// a refused key, a failing service, and an error page or an error object of something else on the way prove nothing.
func TestOnlyTheMessagesAPIAcceptsTheProbe(t *testing.T) {
	r := &registrant{}
	const refusal = `{"type": "error", "error": {"type": "invalid_request_error", "message": "model: model-a"}}`
	for _, c := range []struct {
		status int
		answer string
		want   bool
	}{
		{http.StatusOK, `{"type": "message"}`, true},
		{http.StatusOK, "", true},
		{http.StatusBadRequest, refusal, true},
		{http.StatusBadRequest, `{"error": {"message": "Bad gateway request."}}`, false},
		{http.StatusBadRequest, `{"type": "error"}`, false},
		{http.StatusBadRequest, "<html>400 Bad Request</html>", false},
		{http.StatusUnauthorized, refusal, false},
		{http.StatusForbidden, refusal, false},
		{http.StatusInternalServerError, refusal, false},
	} {
		if got := r.Accepted(c.status, []byte(c.answer)); got != c.want {
			t.Errorf("Accepted(%d, %s) = %v, want %v", c.status, c.answer, got, c.want)
		}
	}
}
