package models

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
)

// items returns the items of a router models reply fixture.
func items(t *testing.T, raw string) []any {
	t.Helper()
	var reply struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		t.Fatal(err)
	}
	return reply.Data
}

// fixture includes a model served by two live providers with differing limits and structured-output support, plus a model with no live providers.
const fixture = `{"object": "list", "data": [
	{"id": "vendor/model-a", "object": "model", "created": 1767225600, "owned_by": "vendor",
	 "architecture": {"input_modalities": ["text", "image"], "output_modalities": ["text"]},
	 "reasoning": {"mandatory": false, "default_enabled": true, "supported_efforts": ["none", "low", "high"], "default_effort": "high"},
	 "providers": [
	  {"provider": "host-one", "status": "live", "context_length": 262144, "max_completion_tokens": 65536, "supports_tools": true,
	   "supports_structured_output": true, "quantization": "fp8", "first_token_latency_ms": 500, "is_model_author": false,
	   "supported_parameters": ["temperature", "tools", "reasoning_effort"], "pricing": {"input": 0.5, "output": 1.5}},
	  {"provider": "host-two", "status": "live", "context_length": 131072, "max_completion_tokens": 32768, "supports_tools": true,
	   "supports_structured_output": false, "supported_parameters": ["temperature", "tools"], "pricing": {"input": 0.5, "output": 1.5}},
	  {"provider": "host-three", "status": "staging", "context_length": 8192}]},
	{"id": "vendor/model-b", "object": "model", "providers": [{"provider": "host-one", "status": "error"}]}
]}`

// TestRowsAggregateProviders verifies provider aggregation on the main model row and per-provider hidden rows.
func TestRowsAggregateProviders(t *testing.T) {
	rows := Rows(items(t, fixture))
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	if !slices.Equal(ids, []string{"vendor/model-a", "vendor/model-a:host-one", "vendor/model-a:host-two", "vendor/model-b"}) {
		t.Fatalf("ids = %v", ids)
	}
	a := rows[0]
	if a.Repo != "vendor/model-a" || a.Hidden || a.Window != 131072 || a.MaxOutput != 32768 || a.Tools != provider.Yes ||
		a.Structured != provider.Unknown || a.Temperature != provider.Yes || !a.Takes("image") {
		t.Fatalf("model-a = %+v", a)
	}
	if a.Price == nil || a.Price.Input != "0.5" || a.Price.Output != "1.5" {
		t.Fatalf("model-a price = %+v", a.Price)
	}
	if !a.Reasoning.Takes || !a.Reasoning.Toggle || a.Reasoning.Default != "high" || a.Extra[ExtraReasoningOn] != true {
		t.Fatalf("model-a reasoning = %+v, extra %v", a.Reasoning, a.Extra)
	}
	if !slices.Equal(a.Extra[ExtraProviders].([]string), []string{"host-one", "host-two"}) {
		t.Fatalf("model-a providers = %v", a.Extra[ExtraProviders])
	}
	one := rows[1]
	if !one.Hidden || one.Canonical != "vendor/model-a" || one.Repo != "vendor/model-a" || one.Window != 262144 || one.MaxOutput != 65536 ||
		one.Structured != provider.Yes || !one.Reasoning.Takes || one.Extra[ExtraQuantization] != "fp8" || one.Extra[ExtraLatency] != 500.0 {
		t.Fatalf("model-a:host-one = %+v", one)
	}
	if two := rows[2]; two.Structured != provider.No || two.Reasoning.Takes || two.Window != 131072 {
		t.Fatalf("model-a:host-two = %+v", two)
	}
	if b := rows[3]; !b.Hidden || b.Window != 0 {
		t.Fatalf("model-b = %+v", b)
	}
}

// hubToken is the synthetic Hugging Face token used across tests.
const hubToken = "hf-token-0001"

type hubVisit struct {
	method, path, authorization string
}

// hubDesk is a loopback HTTP server emulating Hugging Face LFS upload/verify/commit flows.
type hubDesk struct {
	server *httptest.Server

	mu             sync.Mutex
	upload, verify string
	visits         []hubVisit
}

func (d *hubDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	d.mu.Lock()
	d.visits = append(d.visits, hubVisit{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization")})
	upload, verify := d.upload, d.verify
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/whoami-v2":
		io.WriteString(w, `{"name":"user-a"}`)
	case strings.HasSuffix(r.URL.Path, "/preupload/main"):
		io.WriteString(w, `{"files":[{"path":"sessions/s.jsonl","uploadMode":"lfs","oid":""}]}`)
	case strings.HasSuffix(r.URL.Path, "/info/lfs/objects/batch"):
		json.NewEncoder(w).Encode(map[string]any{"objects": []any{map[string]any{"actions": map[string]any{"upload": map[string]any{"href": upload},
			"verify": map[string]any{"href": verify}}}}})
	case strings.HasSuffix(r.URL.Path, "/commit/main"):
		io.WriteString(w, `{"commitUrl":"https://hub.example.test/commit/c","commitOid":"c"}`)
	default:
		io.WriteString(w, `{}`)
	}
}

// aim configures the upload and verify URLs returned by the next LFS batch response.
func (d *hubDesk) aim(upload, verify string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upload, d.verify = upload, verify
}

// took drains and returns recorded requests since the previous call.
func (d *hubDesk) took() []hubVisit {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.visits
	d.visits = nil
	return out
}

// hubDesks starts a test hub server and registers its cleanup.
func hubDesks(t *testing.T) *hubDesk {
	t.Helper()
	d := &hubDesk{}
	d.server = httptest.NewServer(d)
	t.Cleanup(d.server.Close)
	return d
}

// visited returns the matching request from visits, if present.
func visited(visits []hubVisit, method, path string) (hubVisit, bool) {
	for _, v := range visits {
		if v.method == method && v.path == path {
			return v, true
		}
	}
	return hubVisit{}, false
}

// Verify that LFS verify requests only send the bearer token to the configured endpoint origin
// (or rewritten hub origins) and reject cross-origin, cross-port, cross-scheme, userinfo, or hostless URLs.
func TestVerifyGoesOnlyToTheEndpoint(t *testing.T) {
	home, other := hubDesks(t), hubDesks(t)
	port := home.server.URL[strings.LastIndexByte(home.server.URL, ':')+1:]
	client := httpx.PlainClient(func(string) string { return "" }, time.Minute)
	send := func() (string, error) {
		sent, err := newHub(client, home.server.URL+"/", hubToken).send(context.Background(), traceDataset, sessions.Sending{
			Kind: sessions.KindTrace, Path: "sessions/s.jsonl", Summary: "add s", Data: []byte(`{"type":"user"}` + "\n")})
		return sent.Said, err
	}
	for _, c := range []struct{ name, upload, verify string }{
		{"the endpoint", home.server.URL + "/lfs/upload", home.server.URL + "/lfs/verify"},
		{"the hub", "https://huggingface.co/lfs/upload", "https://huggingface.co/lfs/verify"},
		{"the staging hub", "https://hub-ci.huggingface.co/lfs/upload", "https://hub-ci.huggingface.co/lfs/verify"},
	} {
		home.aim(c.upload, c.verify)
		if said, err := send(); err != nil || !strings.Contains(said, "Uploaded to "+home.server.URL+"/datasets/user-a/"+traceDataset) {
			t.Errorf("%s: upload = (%q, %v)", c.name, said, err)
		}
		visits := home.took()
		if put, ok := visited(visits, http.MethodPut, "/lfs/upload"); !ok || put.authorization != "" {
			t.Errorf("%s: upload visits = %+v", c.name, visits)
		}
		if v, ok := visited(visits, http.MethodPost, "/lfs/verify"); !ok || v.authorization != "Bearer "+hubToken {
			t.Errorf("%s: verify visits = %+v", c.name, visits)
		}
		if _, ok := visited(visits, http.MethodPost, "/api/datasets/user-a/"+traceDataset+"/commit/main"); !ok {
			t.Errorf("%s: commit missing from visits %+v", c.name, visits)
		}
		if got := other.took(); len(got) != 0 {
			t.Errorf("%s: unexpected requests to other host: %+v", c.name, got)
		}
	}
	for _, c := range []struct{ name, verify, shown string }{
		{"another port", other.server.URL + "/lfs/verify", other.server.URL},
		{"another host on the same port", "http://[::ffff:127.0.0.1]:" + port + "/lfs/verify", "http://[::ffff:127.0.0.1]:" + port},
		{"another scheme", "https://127.0.0.1:" + port + "/lfs/verify", "https://127.0.0.1:" + port},
		{"behind a user name", "http://127.0.0.1:" + port + "@" + strings.TrimPrefix(other.server.URL, "http://") + "/lfs/verify?token=" + hubToken,
			other.server.URL},
		{"no host", "/lfs/verify", "an address without a host"},
	} {
		home.aim(home.server.URL+"/lfs/upload", c.verify)
		_, err := send()
		if err == nil || !strings.Contains(err.Error(), "verify URL on "+c.shown+", outside "+home.server.URL+"; refused to send token.") ||
			strings.Contains(err.Error(), hubToken) {
			t.Errorf("%s: err = %v", c.name, err)
		}
		visits := home.took()
		if _, ok := visited(visits, http.MethodPost, "/lfs/verify"); ok {
			t.Errorf("%s: verify request should not have been sent: %+v", c.name, visits)
		}
		if _, ok := visited(visits, http.MethodPost, "/api/datasets/user-a/"+traceDataset+"/commit/main"); ok {
			t.Errorf("%s: commit request should not have been sent: %+v", c.name, visits)
		}
		if got := other.took(); len(got) != 0 {
			t.Errorf("%s: unexpected requests to other host: %+v", c.name, got)
		}
	}
}

// Verify that onHub rewrites default hub origins only when the client uses a custom endpoint.
func TestOnHub(t *testing.T) {
	proxy := &hfClient{endpoint: "https://hub.example.test"}
	for address, want := range map[string]string{
		"https://huggingface.co/lfs/verify":                      "https://hub.example.test/lfs/verify",
		"https://hub-ci.huggingface.co/lfs/verify":               "https://hub.example.test/lfs/verify",
		"https://huggingface.co/a?next=https://huggingface.co/b": "https://hub.example.test/a?next=https://hub.example.test/b",
		"https://cdn.example.test/lfs/upload":                    "https://cdn.example.test/lfs/upload",
	} {
		if got := proxy.onHub(address); got != want {
			t.Errorf("onHub(%s) = %s, want %s", address, got, want)
		}
	}
	for _, endpoint := range defaultHubs {
		hub := &hfClient{endpoint: endpoint}
		for _, address := range []string{"https://huggingface.co/lfs/verify", "https://hub-ci.huggingface.co/lfs/verify"} {
			if got := hub.onHub(address); got != address {
				t.Errorf("onHub(%s) on %s = %s, want unchanged", address, endpoint, got)
			}
		}
	}
}
