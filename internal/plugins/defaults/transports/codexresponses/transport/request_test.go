package transport

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/models"
	codexconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/transports/codexresponses/config"
	promptconfig "github.com/lotekrelay/icebath-server/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath-server/v2/internal/provider/config"
	"github.com/lotekrelay/icebath-server/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath-server/v2/internal/transport/config"
)

// Verify that a request with no instructions gets icebath's persona, except on a route that goes without the identity part of the
// prompt, where the persona would be the very identity that route leaves out.
func TestARequestWithNoInstructionsGetsTheRoutesOwnFallback(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	own, other := provider.Route{Provider: "acme"}, provider.Route{Provider: "other"}
	refusing := provider.Route{Provider: "acme", Resolved: &provider.Spec{PromptRefused: []string{promptconfig.Identity}}}
	if got := unsaid(cfg, own); got != provider.Persona {
		t.Errorf("fallback before any setting = %q, want the persona", got)
	}
	if got := unsaid(cfg, refusing); got != provider.Plain {
		t.Errorf("fallback to a service refusing the identity part = %q, want %q", got, provider.Plain)
	}
	key := providerconfig.Key + ".acme." + providerconfig.PromptParts
	if err := cfg.Set(key, []string{promptconfig.Stable, promptconfig.Project, promptconfig.Turn}); err != nil {
		t.Fatal(err)
	}
	if got := unsaid(cfg, own); got != provider.Plain {
		t.Errorf("fallback without the identity part = %q, want %q", got, provider.Plain)
	}
	if got := unsaid(cfg, other); got != provider.Persona {
		t.Errorf("fallback of another provider = %q, want the persona", got)
	}
	// Naming the identity part sends it even to a service that refuses it, so the persona is the fallback again.
	if err := cfg.Set(key, []string{promptconfig.Identity}); err != nil {
		t.Fatal(err)
	}
	for name, route := range map[string]provider.Route{"the provider": own, "a refusing service": refusing} {
		if got := unsaid(cfg, route); got != provider.Persona {
			t.Errorf("fallback of %s with the identity part named = %q, want the persona", name, got)
		}
	}
}

// Verify that every Responses endpoint except xAI's declares a single-string tool as a custom tool whatever its provider is called, and that
// a model which refused custom tools gets the tool as a function and its custom calls replayed as function calls.
func TestSingleStringToolsAreCustomUntilTheModelRefusesThem(t *testing.T) {
	defs := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":        "patch",
			"description": "Apply a patch",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"patch": map[string]any{"type": "string", "description": "Raw diff"}},
				"required":   []string{"patch"},
			},
		},
	}}
	refused := &transport.Model{}
	refused.Facts.Refuse(fieldCustomTools, provider.RemedyDrop)
	c := &client{}
	for name, tc := range map[string]struct {
		p      *prepared
		custom bool
	}{
		"a hosted service": {&prepared{request: &provider.Request{}, spec: provider.Spec{Name: "acme"}, hosted: provider.Spec{Name: "acme"},
			knowledge: &transport.Model{}}, true},
		"a service at another kind's address": {&prepared{request: &provider.Request{}, spec: provider.Spec{Name: "acme"},
			hosted: provider.Spec{Name: "other"}}, true},
		"the codex backend": {&prepared{request: &provider.Request{}, codex: true, knowledge: &transport.Model{}}, true},
		"the xai issuer":    {&prepared{request: &provider.Request{}, xai: true, knowledge: &transport.Model{}}, false},
		"a refusing model":  {&prepared{request: &provider.Request{}, spec: provider.Spec{Name: "acme"}, knowledge: refused}, false},
	} {
		tools, _, err := c.tools(tc.p, defs)
		if err != nil {
			t.Fatalf("tools for %s: %v", name, err)
		}
		want := "function"
		if tc.custom {
			want = "custom"
		}
		if len(tools) != 1 || tools[0]["type"] != want {
			t.Errorf("tools for %s = %+v, want one tool of type %s", name, tools, want)
		}
		if got := tc.p.customParams["patch"] == "patch"; got != tc.custom {
			t.Errorf("custom parameters for %s = %+v, want custom %v", name, tc.p.customParams, tc.custom)
		}
		if got := allowsCustom(tc.p); got != tc.custom {
			t.Errorf("allowsCustom for %s = %v, want %v (it also decides whether custom calls replay as custom_tool_call items)", name, got,
				tc.custom)
		}
	}
}

// Verify that a refusal of custom tools or replayed custom tool call items teaches the model to drop them, whether the provider names the
// custom type or only locates the error at a custom entry, and that failures about something else teach nothing.
func TestCustomToolRefusalsAreToldApartFromOtherFailures(t *testing.T) {
	both := map[string]any{
		"tools": []map[string]any{{"type": "function", "name": "read"}, {"type": "custom", "name": "patch", "format": map[string]any{"type": "text"}}},
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "hi"},
			map[string]any{"type": "custom_tool_call", "call_id": "call_1", "name": "patch", "input": "diff"},
			map[string]any{"type": "custom_tool_call_output", "call_id": "call_1", "output": "ok"},
		},
	}
	replayed := map[string]any{
		"tools": []any{map[string]any{"type": "function", "name": "read"}},
		"input": both["input"],
	}
	plain := map[string]any{
		"tools": []map[string]any{{"type": "function", "name": "read"}},
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}},
	}
	for name, tc := range map[string]struct {
		sent    map[string]any
		failure *provider.APIError
		drops   bool
	}{
		"a discriminated union naming the custom tag": {both, &provider.APIError{StatusCode: http.StatusUnprocessableEntity,
			Message: "Request validation failed.",
			Body: map[string]any{"detail": []any{map[string]any{"type": "union_tag_invalid", "loc": []any{"body", "tools", 1},
				"msg":   "Input tag 'custom' found using 'type' does not match any of the expected tags: 'function', 'file_search'",
				"input": map[string]any{"type": "custom", "name": "patch"},
				"ctx":   map[string]any{"discriminator": "'type'", "tag": "custom", "expected_tags": "'function', 'file_search'"}}}}}, true},
		"an invalid value at a custom tool type": {both, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "Invalid value: 'custom'. Supported values are: 'function' and 'file_search'.",
			Body: map[string]any{"error": map[string]any{"message": "Invalid value: 'custom'. Supported values are: 'function' and 'file_search'.",
				"type": "invalid_request_error", "param": "tools[1].type", "code": "invalid_value"}}}, true},
		"schema issues serialized into the message": {both, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: `[{"code":"invalid_union_discriminator","options":["function"],"path":["tools",1,"type"],"message":"Invalid discriminator value. Expected 'function'"}]`,
			Body: map[string]any{"error": map[string]any{
				"message": `[{"code":"invalid_union_discriminator","options":["function"],"path":["tools",1,"type"],"message":"Invalid discriminator value. Expected 'function'"}]`}}},
			true},
		"an untagged union located at a custom tool type": {both, &provider.APIError{StatusCode: http.StatusUnprocessableEntity,
			Message: "Request validation failed.",
			Body: map[string]any{"detail": []any{map[string]any{"type": "literal_error", "loc": []any{"body", "tools", 1, "FunctionTool", "type"},
				"msg": "Input should be 'function'", "input": "custom", "ctx": map[string]any{"expected": "'function'"}}}}}, true},
		"custom tools refused in words": {both, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "Custom tools are not supported with this model."}, true},
		"a replayed custom tool call item type": {replayed, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "Unknown input item type: custom_tool_call"}, true},
		"a replayed item located by its type": {replayed, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "Invalid discriminator value. Expected 'message' | 'function_call'",
			Body: map[string]any{"error": map[string]any{"message": "Invalid discriminator value. Expected 'message' | 'function_call'",
				"path": []any{"input", float64(2), "type"}}}}, true},
		"a missing output for a custom tool call": {both, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "No tool output found for custom tool call call_1.",
			Body: map[string]any{"error": map[string]any{"message": "No tool output found for custom tool call call_1.",
				"type": "invalid_request_error", "param": "input", "code": nil}}}, false},
		"an invalid name on a custom tool": {both, &provider.APIError{StatusCode: http.StatusUnprocessableEntity,
			Message: "Request validation failed.",
			Body: map[string]any{"detail": []any{map[string]any{"type": "value_error", "loc": []any{"body", "tools", 1, "name"},
				"msg": "Value error, invalid tool name", "input": "patch"}}}}, false},
		"an invalid function tool schema": {both, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "Invalid schema for function 'read': 'type' is required.",
			Body: map[string]any{"error": map[string]any{"message": "Invalid schema for function 'read': 'type' is required.",
				"type": "invalid_request_error", "param": "tools[0].parameters", "code": "invalid_function_parameters"}}}, false},
		"a model name holding the word": {both, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "Invalid model 'vendor/my-custom-model'."}, false},
		"a request without custom entries": {plain, &provider.APIError{StatusCode: http.StatusBadRequest,
			Message: "Unsupported tool type: custom"}, false},
	} {
		lessons := customTools(tc.failure, tc.sent, provider.Facts{})
		taught := len(lessons) == 1 && lessons[0].Field == fieldCustomTools && lessons[0].Remedy == provider.RemedyDrop
		if taught != tc.drops || len(lessons) > 1 {
			t.Errorf("customTools for %s = %+v, want drop %v", name, lessons, tc.drops)
		}
	}
}

// Verify that 400, 404 and 422 responses and failures without a status count as refusals of the request's shape, which the transport
// answers with replay recovery and learned lessons, and that other statuses do not.
func TestShapedFailuresAreRequestRefusals(t *testing.T) {
	for status, want := range map[int]bool{0: true, http.StatusBadRequest: true, http.StatusNotFound: true, http.StatusUnprocessableEntity: true,
		http.StatusUnauthorized: false, http.StatusForbidden: false, http.StatusTooManyRequests: false, http.StatusInternalServerError: false} {
		if got := shaped(&provider.APIError{StatusCode: status}); got != want {
			t.Errorf("shaped(%d) = %v, want %v", status, got, want)
		}
	}
}

// compacting returns the transport and the settings of a fresh folder with the transport's own settings registered.
func compacting(t *testing.T) (*registrant, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	providers := provider.New(cfg)
	// The transport's section sits under the core section of the transports.
	transportconfig.Register(cfg)
	codexconfig.Register(cfg)
	catalog := models.New(cfg, &providers.Registry)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &registrant{config: cfg, providers: &providers.Registry, models: catalog}, cfg
}

// Verify that the provider is asked to summarize shortly before icebath would, or at the size the model or its window gives when icebath's
// own trigger is unknown, that a size set in the settings counts only below icebath's trigger, that no threshold falls under the least
// one, and that nothing is asked while no size is known.
func TestTheProviderSummarizesBeforeIcebathDoes(t *testing.T) {
	r, cfg := compacting(t)
	if err := cfg.Set(codexconfig.Compaction, true); err != nil {
		t.Fatal(err)
	}
	route := provider.Route{Provider: "acme", Spec: "acme", Model: "model-a", BaseURL: "https://acme.test/v1", Resolved: &provider.Spec{Name: "acme"}}
	for _, c := range []struct {
		what                               string
		set, trigger, window, listed, want int
	}{
		{"icebath's trigger", 0, 100000, 200000, 150000, 91808},
		{"a small trigger", 0, 4000, 8000, 0, 3200},
		{"a tiny trigger", 0, 1000, 2000, 0, 1024},
		{"the size the model lists", 0, 0, 200000, 150000, 150000},
		{"the window alone", 0, 0, 200000, 0, 191808},
		{"a set size below the trigger", 50000, 100000, 200000, 150000, 50000},
		{"a set size above the trigger", 95000, 100000, 200000, 150000, 91808},
		{"a set size with no trigger", 95000, 0, 0, 0, 95000},
		{"a tiny set size", 10, 100000, 200000, 0, 1024},
		{"nothing known", 0, 0, 0, 0, 0},
	} {
		if err := cfg.Set(codexconfig.CompactThreshold, c.set); err != nil {
			t.Fatal(err)
		}
		facts := provider.Facts{ID: "model-a", Compacts: provider.Yes, CompactAt: c.listed}
		var want map[string]any
		if c.want > 0 {
			want = map[string]any{"context_management": []map[string]any{{"type": "compaction", "compact_threshold": c.want}}}
		}
		if got := r.Compacts(cfg, route, facts, c.trigger, c.window); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Compacts = %v, want %v", c.what, got, want)
		}
	}
}

// Verify that the provider is not asked to summarize while the setting is off, which it is by default, for a model that does not compact
// or is not known to, after the provider refused the field, or at a service that does not take it.
func TestTheProviderIsAskedToSummarizeOnlyWhereItMay(t *testing.T) {
	r, cfg := compacting(t)
	route := provider.Route{Provider: "acme", Spec: "acme", Model: "model-a", BaseURL: "https://acme.test/v1", Resolved: &provider.Spec{Name: "acme"}}
	facts := provider.Facts{ID: "model-a", Compacts: provider.Yes}
	asks := func(route provider.Route, facts provider.Facts) bool {
		return r.Compacts(cfg, route, facts, 100000, 200000) != nil
	}
	if asks(route, facts) {
		t.Error("the provider is asked to summarize before the setting is on")
	}
	if err := cfg.Set(codexconfig.Compaction, true); err != nil {
		t.Fatal(err)
	}
	if !asks(route, facts) {
		t.Fatal("the provider is not asked to summarize though the setting is on")
	}
	refusing := provider.Facts{ID: "model-a", Compacts: provider.Yes}
	refusing.Refuse(fieldCompaction, provider.RemedyDrop)
	elsewhere := route
	elsewhere.Resolved = &provider.Spec{Name: "acme", ResponsesNoNativeCompaction: true}
	for what, asked := range map[string]bool{
		"a model that does not compact":     asks(route, provider.Facts{ID: "model-a", Compacts: provider.No}),
		"a model nothing is known of":       asks(route, provider.Facts{ID: "model-a"}),
		"a provider that refused the field": asks(route, refusing),
		"a service without the field":       asks(elsewhere, facts),
	} {
		if asked {
			t.Errorf("%s is asked to summarize", what)
		}
	}
}

// Verify that a bad request which refuses the compaction field or its threshold by name is told apart from a failure that only mentions
// them, a refusal of another field, another status and an error that is not the provider's.
func TestTheRefusalOfCompactionIsToldApart(t *testing.T) {
	r := &registrant{}
	failed := func(status int, message string) error {
		return &provider.APIError{StatusCode: status, Message: message}
	}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{failed(400, "Unknown parameter: 'context_management'."), true},
		{failed(400, "Unsupported value for Context_Management.compact_threshold"), true},
		{failed(0, "compact_threshold is not allowed for this model"), true},
		{fmt.Errorf("sending the request: %w", failed(400, "context_management: extra field")), true},
		{failed(400, "context_management summarized 12 items"), false},
		{failed(400, "Unknown parameter: 'reasoning'."), false},
		{failed(500, "Unknown parameter: 'context_management'."), false},
		{failed(429, "context_management is not supported right now"), false},
		{errors.New("unknown context_management"), false},
		{nil, false},
	} {
		field, refused := r.Refused(c.err)
		if refused != c.want || (field == fieldCompaction) != c.want {
			t.Errorf("Refused(%v) = %q, %v, want %v", c.err, field, refused, c.want)
		}
	}
}
