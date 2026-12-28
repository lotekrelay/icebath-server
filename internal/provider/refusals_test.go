package provider_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/provider"
)

// TestRemedyText verifies round-trip parsing of remedy strings and rejection of invalid syntax.
func TestRemedyText(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, text := range []string{provider.RemedyDrop, provider.RemedyOn, provider.RemedyOff, provider.Rename("max_completion_tokens"),
		provider.UseValue(1.0), provider.UseValue("auto"), provider.OneOf("low", "high"), provider.Until(at)} {
		remedy := provider.RemedyOf("field", text)
		if remedy.Kind == "" || remedy.String() != text {
			t.Errorf("%q reads back as %+v, written %q", text, remedy, remedy.String())
		}
	}
	for _, text := range []string{"", "rewrite", "rename:", "value:{not json", "oneof:", "until:soon"} {
		if remedy := provider.RemedyOf("field", text); remedy.Kind != "" {
			t.Errorf("%q unexpectedly parsed as %+v", text, remedy)
		}
	}
}

// TestRemediesApplied checks that each remedy kind transforms nested request body fields consistently.
func TestRemediesApplied(t *testing.T) {
	cases := []struct {
		name          string
		field, remedy string
		body, want    map[string]any
	}{
		{"drop", "temperature", provider.RemedyDrop, map[string]any{"temperature": 0.5, "model": "model-a"}, map[string]any{"model": "model-a"}},
		{"rename", "max_tokens", provider.Rename("max_completion_tokens"), map[string]any{"max_tokens": 100},
			map[string]any{"max_completion_tokens": 100}},
		{"nested rename", "max_tokens", provider.Rename("generationConfig.maxOutputTokens"), map[string]any{"max_tokens": 100},
			map[string]any{"generationConfig": map[string]any{"maxOutputTokens": 100}}},
		{"value", "reasoning.effort", provider.UseValue("low"), map[string]any{"reasoning": map[string]any{"effort": "minimal"}},
			map[string]any{"reasoning": map[string]any{"effort": "low"}}},
		{"oneof clamp", "reasoning_effort", provider.OneOf("low", "medium", "high"), map[string]any{"reasoning_effort": "max"},
			map[string]any{"reasoning_effort": "high"}},
		{"oneof without match", "service_tier", provider.OneOf("auto", "default"), map[string]any{"service_tier": "flex"},
			map[string]any{}},
		{"on drops disabled form", "thinking", provider.RemedyOn, map[string]any{"thinking": map[string]any{"type": "disabled"}}, map[string]any{}},
		{"on keeps enabled form", "thinking", provider.RemedyOn, map[string]any{"thinking": map[string]any{"type": "adaptive"}},
			map[string]any{"thinking": map[string]any{"type": "adaptive"}}},
		{"off", "thinking", provider.RemedyOff, map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 4000}},
			map[string]any{"thinking": map[string]any{"type": "disabled"}}},
		{"until future timestamp", "service_tier", provider.Until(time.Now().Add(time.Hour)), map[string]any{"service_tier": "priority"}, map[string]any{}},
		{"until expired timestamp", "service_tier", provider.Until(time.Now().Add(-time.Hour)), map[string]any{"service_tier": "priority"},
			map[string]any{"service_tier": "priority"}},
		{"absent field", "top_k", provider.RemedyDrop, map[string]any{"top_p": 1}, map[string]any{"top_p": 1}},
	}
	for _, c := range cases {
		facts := provider.Facts{ID: "model-a"}
		facts.Refuse(c.field, c.remedy)
		if got := facts.ApplyRefused(c.body); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	facts := provider.Facts{ID: "model-a", Refused: map[string]string{"preserve_thinking": provider.RemedyDrop}}
	if facts.Sends("preserve_thinking") || !facts.Sends("clear_thinking") {
		t.Fatal("Sends did not reflect dropped field")
	}
}

// TestFactsOfTheRoute checks APIMode selection, compaction thresholds, and endpoint path mapping.
func TestFactsOfTheRoute(t *testing.T) {
	registry := &provider.Registry{}
	registry.Describe(func() map[provider.APIMode]provider.Traits {
		return map[provider.APIMode]provider.Traits{provider.ModeChatCompletions: {Paths: []string{"chat/completions"}},
			provider.ModeCodexResponses: {Paths: []string{"responses"}}, provider.ModeAnthropicMessages: {Paths: []string{"messages"}},
			provider.ModeACP: {Fixed: true}}
	})
	responses := provider.Facts{ID: "model-a", APIs: []provider.APIMode{provider.ModeCodexResponses}}
	cases := []struct {
		name                string
		facts               provider.Facts
		configured, current provider.APIMode
		want                provider.APIMode
	}{
		{"configured mode when unknown", provider.Facts{ID: "model-b"}, provider.ModeCodexResponses, provider.ModeChatCompletions,
			provider.ModeCodexResponses},
		{"current mode when unset", provider.Facts{ID: "model-b"}, "", provider.ModeChatCompletions, provider.ModeChatCompletions},
		{"listed mode over unsupported setting", responses, provider.ModeChatCompletions, provider.ModeChatCompletions, provider.ModeCodexResponses},
		{"listed mode over route mode", responses, "", provider.ModeChatCompletions, provider.ModeCodexResponses},
		{"ACP keeps route mode", responses, provider.ModeChatCompletions, provider.ModeACP, provider.ModeACP},
	}
	for _, c := range cases {
		if got := registry.API(c.facts, c.configured, c.current); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	compacting := provider.Facts{ID: "model-a", Window: 1000, CompactAt: 800}
	if got := compacting.StartAt(0.9); got != 0.8 {
		t.Errorf("StartAt(0.9) = %v, want 0.8", got)
	}
	if got := compacting.StartAt(0.5); got != 0.5 {
		t.Errorf("StartAt(0.5) = %v, want 0.5", got)
	}
	if got := (provider.Facts{ID: "model-b"}).StartAt(0.7); got != 0.7 {
		t.Errorf("StartAt(0.7) without provider threshold = %v, want 0.7", got)
	}
	for path, want := range map[string]provider.APIMode{"/v1/chat/completions": provider.ModeChatCompletions, "/responses": provider.ModeCodexResponses,
		"/v1/messages": provider.ModeAnthropicMessages, "/embeddings": ""} {
		if got := registry.APIOfEndpoint(path); got != want {
			t.Errorf("APIOfEndpoint(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestKnownModesAreTheOnesASettingMayChoose verifies that a provider setting may choose a format that a transport describes and leaves
// to the settings. It may also choose a format that a provider kind declares for itself or for one of its addresses while the transport is
// missing. A format that only its provider kind decides, an unknown format and an empty format are not known, and neither is any format
// without a registry.
func TestKnownModesAreTheOnesASettingMayChoose(t *testing.T) {
	registry := &provider.Registry{}
	registry.Register(kinds{{Name: "kind-a", Mode: "declared"}, {Name: "kind-b", Mode: provider.ModeACP,
		Endpoints: []provider.Endpoint{{Mode: "addressed"}}}})
	known := func(when string, want map[string]bool) {
		t.Helper()
		for mode, each := range want {
			if got := registry.KnownMode(mode); got != each {
				t.Errorf("%s: KnownMode(%q) = %v, want %v", when, mode, got, each)
			}
		}
	}
	known("before a transport is described", map[string]bool{"declared": true, "addressed": true, string(provider.ModeACP): true,
		string(provider.ModeChatCompletions): false, "": false})
	registry.Describe(func() map[provider.APIMode]provider.Traits {
		return map[provider.APIMode]provider.Traits{provider.ModeChatCompletions: {}, provider.ModeACP: {Fixed: true}}
	})
	known("with transports", map[string]bool{"declared": true, "addressed": true, string(provider.ModeACP): false,
		string(provider.ModeChatCompletions): true, "nothing": false, "": false})
	if (*provider.Registry)(nil).KnownMode("declared") {
		t.Error("KnownMode without a registry = true, want false")
	}
}

// TestFormatsAreFoundByWhatOtherProgramsCallThem verifies that a format is found by any name that another program's settings use for it, in
// any letter case. When two formats share a name, the format with the API mode that sorts first wins. An unused name does not find a
// format. A format without its own reasoning fields uses the chat completions fields.
func TestFormatsAreFoundByWhatOtherProgramsCallThem(t *testing.T) {
	registry := &provider.Registry{}
	if got := registry.APINamed("messages"); got != "" {
		t.Errorf("APINamed before a transport is described = %q, want an empty mode", got)
	}
	registry.Describe(func() map[provider.APIMode]provider.Traits {
		return map[provider.APIMode]provider.Traits{"format-b": {Names: []string{"shared", "responses"}, Reasoning: provider.ResponsesFields},
			"format-a": {Names: []string{"shared", "messages"}}}
	})
	for name, want := range map[string]provider.APIMode{"messages": "format-a", "Responses": "format-b", "SHARED": "format-a", "other": "",
		"": ""} {
		if got := registry.APINamed(name); got != want {
			t.Errorf("APINamed(%q) = %q, want %q", name, got, want)
		}
	}
	for mode, want := range map[provider.APIMode]provider.ReasoningFields{"format-a": provider.ChatFields, "format-b": provider.ResponsesFields,
		"format-c": provider.ChatFields} {
		if got := registry.Traits(mode).ReasoningFields(); got != want {
			t.Errorf("reasoning fields of %s = %+v, want %+v", mode, got, want)
		}
	}
}
