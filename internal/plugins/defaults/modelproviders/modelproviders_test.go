package modelproviders

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/doctor"
	"github.com/lotekrelay/icebath-server/v2/internal/models"
	"github.com/lotekrelay/icebath-server/v2/internal/monitoring"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins"
	actualprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/actual/provider"
	alibabaconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	alibabacredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/alibaba/credentials"
	alibabaprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/alibaba/provider"
	anthropiccredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/anthropic/credentials"
	anthropicprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/anthropic/provider"
	azurefoundrycredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/azurefoundry/credentials"
	bedrockcredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	githubcopilotcredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	githubcopilotprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/githubcopilot/provider"
	googlecredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/google/credentials"
	googleprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/google/provider"
	kimicodingprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/kimicoding/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio"
	lmstudioconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	lmstudiomodels "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/models"
	metaaiprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/metaai/provider"
	minimaxcredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/minimax/credentials"
	ollamacloudmodels "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/ollamacloud/models"
	openaicredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/openai/credentials"
	openaiprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/openai/provider"
	openroutercredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/openrouter/credentials"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/router"
	xaicredentials "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/xai/credentials"
	xaiprovider "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/xai/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/status"
	providerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/provider/v1"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
)

// TestDeclaredFormats verifies the request format the provider plugins declare for their addresses, folded in registration order,
// including spoofed lookalike hosts and paths that no plugin claims.
func TestDeclaredFormats(t *testing.T) {
	registry, reversed := declaring(false), declaring(true)
	for address, want := range map[string]provider.APIMode{
		"https://api.openai.com/v1":                           provider.ModeCodexResponses,
		"https://us.api.openai.com/v1":                        provider.ModeCodexResponses,
		"https://eu.api.openai.com/v1":                        provider.ModeCodexResponses,
		"api.openai.com/v1":                                   provider.ModeCodexResponses,
		"https://API.OpenAI.com./v1":                          provider.ModeCodexResponses,
		"https://api.x.ai/v1":                                 provider.ModeCodexResponses,
		"https://api.x.ai/anthropic":                          provider.ModeCodexResponses,
		"https://api.meta.ai/v1":                              provider.ModeCodexResponses,
		"https://api.router.com/v1":                           provider.ModeCodexResponses,
		"https://api.actual.inc/v1":                           provider.ModeChatCompletions,
		"https://api.anthropic.com":                           provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic":              provider.ModeAnthropicMessages,
		"https://gateway.example.test/Anthropic/v1/":          provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic;v=1":          provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic?x=1/":         provider.ModeAnthropicMessages,
		"https://api.kimi.com/coding/v1":                      provider.ModeAnthropicMessages,
		"https://generativelanguage.googleapis.com/v1":        provider.ModeGeminiNative,
		"https://generativelanguage.googleapis.com/anthropic": provider.ModeAnthropicMessages,
		"https://aiplatform.googleapis.com":                   provider.ModeGeminiNative,
		// Ports, case, user info and trailing slashes and dots do not change the host.
		"https://api.x.ai:443/v1":        provider.ModeCodexResponses,
		"https://API.ANTHROPIC.COM./v1/": provider.ModeAnthropicMessages,
		"https://user@api.meta.ai/v1":    provider.ModeCodexResponses,
		"api.actual.inc:8443":            provider.ModeChatCompletions,
		"https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google": provider.ModeGeminiNative,
		// A host outranks a domain, a domain outranks a path ending, and a path ending outranks a bare match.
		"https://api.actual.inc/anthropic":                   provider.ModeChatCompletions,
		"https://api.openai.com/anthropic/v1":                provider.ModeCodexResponses,
		"https://api.kimi.com/coding/anthropic":              provider.ModeAnthropicMessages,
		"https://api.kimi.com/v1?next=/coding":               provider.ModeAnthropicMessages,
		"https://api.x.ai/generativelanguage.googleapis.com": provider.ModeCodexResponses,
		"https://aiplatform.googleapis.com/v1/anthropic":     provider.ModeAnthropicMessages,
		// The native Gemini hosts match anywhere in the address, as they always have, so a proxy that names one in its path is native.
		"https://proxy.example.test/generativelanguage.googleapis.com/v1beta": provider.ModeGeminiNative,
	} {
		for _, folded := range []*provider.Registry{registry, reversed} {
			if claim := folded.Claim(address); !claim.Claimed || claim.Mode != want {
				t.Errorf("Claim(%q) = %q (claimed %v), want %q", address, claim.Mode, claim.Claimed, want)
			}
		}
	}
	for address, want := range map[string]string{"https://api.openai.com/v1": "openai", "https://api.x.ai/anthropic": "xai",
		"https://gateway.example.test/anthropic": "anthropic", "https://api.kimi.com/coding/v1": "kimi-coding",
		"https://generativelanguage.googleapis.com/v1beta": "google", "https://aiplatform.googleapis.com/v1beta1": "google"} {
		for _, folded := range []*provider.Registry{registry, reversed} {
			if kind := folded.Claim(address).Kind.Name; kind != want {
				t.Errorf("Claim(%q) names kind %q, want %q", address, kind, want)
			}
		}
	}
	for _, address := range []string{"https://api.anthropic.com.attacker.test/v1", "https://api.openai.com.attacker.test/v1",
		"https://proxy.example.test/api.anthropic.com/v1", "https://proxy.example.test/api.openai.com/v1",
		"https://gateway.example.test/anthropic-compat/v1", "https://gateway.example.test/anthrop\u0130c", "https://api.kimi.com/v1",
		"https://other.example.test/coding", "https://generativelanguage.googleapis.com/v1beta/openai",
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi", "https://chatgpt.com/backend-api/codex",
		"http://localhost:11434/v1", "https://my-openai-proxy.example.test/v1", "https://openai.example.test/v1", "https://x.ai/v1",
		"https://api.anthropic.com.example.test/v1", "https://kimi.example.test/coding", "https://api.kimi.com.example.test/coding", ""} {
		for _, folded := range []*provider.Registry{registry, reversed} {
			if claim := folded.Claim(address); claim.Claimed || claim.Mode != provider.ModeChatCompletions {
				t.Errorf("Claim(%q) = %q (claimed %v), want the unclaimed chat completions answer", address, claim.Mode, claim.Claimed)
			}
		}
	}
	if !registry.Claim("https://chatgpt.com/backend-api/codex").SignIn || registry.Claim("https://api.openai.com/v1").SignIn {
		t.Error("Claim reports the Codex backend wrongly")
	}
	for address, want := range map[string]string{
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
		"https://aiplatform.googleapis.com/v1beta1":                                     "https://aiplatform.googleapis.com/v1beta1/publishers/google",
	} {
		if base := registry.Claim(address).Base; base == nil || base(address) != want {
			t.Errorf("Claim(%q) does not rewrite the address to %q", address, want)
		}
	}
	if registry.Claim("https://generativelanguage.googleapis.com/v1beta").Base != nil {
		t.Error("Claim rewrites an AI Studio address")
	}
}

// declaring registers the provider plugins that declare endpoints, in the order the defaults register them or in reverse.
func declaring(reverse bool) *provider.Registry {
	registry := &provider.Registry{}
	steps := []func(){
		func() { openaiprovider.Register(registry) },
		func() { xaiprovider.Register(registry) },
		func() { googleprovider.Register(registry) },
		func() { kimicodingprovider.Register(registry) },
		func() { actualprovider.Register(registry) },
		func() { anthropicprovider.Register(registry) },
		func() {
			router.Register(&plugins.Registries{Provider: registry, Credentials: &credentials.Registry{}, Models: &models.Registry{}})
		},
		func() { metaaiprovider.Register(registry) },
	}
	if reverse {
		slices.Reverse(steps)
	}
	for _, step := range steps {
		step()
	}
	return registry
}

// TestEverySignInSaysWhatItNeeds verifies what every sign-in of the provider plugins says it needs of the computer icebath runs on:
// Local when it signs in with what that computer has (another program's sign-in, a program it runs there, credentials it finds there),
// Loopback when it may end with the browser coming back to a loopback listener it opens, File when it asks for a file, Key when it asks
// for a key the user types, and Attended when a person answers it. A sign-in the table leaves out fails, so a new one says what it
// needs, and no two sign-ins of one kind share the name a client starts them by.
func TestEverySignInSaysWhatItNeeds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	registry := &credentials.Registry{}
	alibabacredentials.Register(registry)
	anthropiccredentials.Register(registry)
	azurefoundrycredentials.Register(registry, cfg, &packages.Registry{})
	bedrockcredentials.Register(registry)
	githubcopilotcredentials.Register(registry, cfg)
	googlecredentials.Register(registry)
	minimaxcredentials.Register(registry)
	openaicredentials.Register(registry)
	openroutercredentials.Register(registry)
	xaicredentials.Register(registry)
	type needs struct{ local, loopback, file, key, attended bool }
	want := map[string]needs{
		"alibaba/coding-plan":                               {key: true, attended: true},
		"alibaba/token-plan":                                {key: true, attended: true},
		"alibaba/qwen-oauth":                                {},
		"alibaba/" + alibabaconfig.TypeQwenCLI:              {local: true},
		"anthropic/oauth":                                   {attended: true},
		"anthropic/setup-token":                             {local: true, attended: true},
		"anthropic/setup-token-paste":                       {attended: true},
		"anthropic/" + anthropiccredentials.ClaudeCode.Type: {local: true},
		"azure-foundry/oauth":                               {local: true, loopback: true, file: true, attended: true},
		"bedrock/" + bedrockcredentials.ScanAWSType:         {local: true, attended: true},
		"bedrock/credentials-file":                          {file: true, attended: true},
		"copilot/oauth":                                     {attended: true},
		"copilot/program":                                   {local: true},
		"google/codeassist":                                 {loopback: true, attended: true},
		"google/antigravity":                                {loopback: true, attended: true},
		"google/antigravity-local":                          {local: true},
		"google/service-account":                            {file: true, attended: true},
		"google/vertex-iam":                                 {local: true, attended: true},
		"minimax-oauth/oauth":                               {},
		"minimax-oauth/oauth-cn":                            {},
		"openai/oauth":                                      {loopback: true},
		"openai/codex-cli":                                  {local: true},
		"openrouter/oauth":                                  {loopback: true, attended: true},
		"xai/oauth":                                         {},
	}
	seen := map[string]bool{}
	for _, way := range registry.SignIns() {
		name := strings.ToLower(way.Spec + "/" + cmp.Or(strings.TrimSpace(way.Name), strings.TrimSpace(way.Type), strings.TrimSpace(way.Title)))
		if seen[name] {
			t.Errorf("two sign-ins are started as %s", name)
		}
		seen[name] = true
		need, ok := want[name]
		switch {
		case !ok:
			t.Errorf("sign-in %s (%q) is missing from the table of what each sign-in needs", name, way.Title)
		case way.Local != need.local || way.Loopback != need.loopback || way.File != need.file || way.Key != need.key ||
			way.Attended != need.attended:
			t.Errorf("sign-in %s has Local %t, Loopback %t, File %t, Key %t, Attended %t, want %t, %t, %t, %t, %t", name, way.Local,
				way.Loopback, way.File, way.Key, way.Attended, need.local, need.loopback, need.file, need.key, need.attended)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("no plugin registers the sign-in %s", name)
		}
	}
}

// TestOneProviderPerMergedVendor verifies Alibaba, Copilot, and Google each register exactly one provider type.
func TestOneProviderPerMergedVendor(t *testing.T) {
	registry := &provider.Registry{}
	alibabaprovider.Register(registry)
	githubcopilotprovider.Register(registry)
	googleprovider.Register(registry)

	specs := registry.Specs()
	got := make([]string, 0, len(specs))
	for _, spec := range specs {
		got = append(got, spec.Name)
	}
	slices.Sort(got)
	want := []string{"alibaba", "copilot", "google"}
	if !slices.Equal(got, want) {
		t.Fatalf("merged provider specs = %v, want %v", got, want)
	}
	for _, retired := range []string{
		"alibaba-cn", "alibaba-coding-plan", "alibaba-coding-plan-cn", "alibaba-token-plan", "alibaba-token-plan-cn",
		"qwen-oauth", "copilot-acp", "gemini", "codeassist", "antigravity", "vertex",
	} {
		if _, ok := registry.Spec(retired); ok {
			t.Errorf("retired provider type %q is still registered", retired)
		}
	}
}

// TestAnOpenAIListingOnAnyPathIsNotTakenForLMStudio verifies that a local OpenAI-compatible server returning its model list on every
// path (including /api/v1/models) is discovered via /models rather than treated as an empty LM Studio server.
func TestAnOpenAIListingOnAnyPathIsNotTakenForLMStudio(t *testing.T) {
	const listing = `{"object": "list", "data": [{"id": "model-a", "object": "model", "owned_by": "test", "context_length": 200000}, ` +
		`{"id": "model-b", "object": "model", "owned_by": "test"}]}`
	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, listing)
	}))
	t.Cleanup(served.Close)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	catalog := models.New(cfg, &provider.New(cfg).Registry)
	ollamacloudmodels.Register(&catalog.Registry)
	lmstudiomodels.Register(&catalog.Registry)
	route := provider.Route{Spec: "custom", BaseURL: served.URL + "/v1", Mode: provider.ModeChatCompletions}
	rows, ok := catalog.Endpoint(t.Context(), cfg, route)
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if !ok || !slices.Equal(ids, []string{"model-a", "model-b"}) {
		t.Fatalf("Endpoint(an OpenAI-compatible server) = %v, %v, want model-a and model-b", ids, ok)
	}
	if kind := catalog.ServerType(t.Context(), cfg, served.URL+"/v1", nil); kind != "" {
		t.Errorf("ServerType(an OpenAI-compatible server) = %q, want no server kind", kind)
	}
}

// studio is an LM Studio server with two models, neither loaded. A load waits for a reply, which is the server's error message or empty
// to load the model, or for its caller to leave.
type studio struct {
	asked, reply chan string

	mu     sync.Mutex
	loaded map[string]bool
}

func (s *studio) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}
	var body struct {
		Model    string `json:"model"`
		Instance string `json:"instance_id"`
	}
	if r.Method == http.MethodPost {
		json.NewDecoder(r.Body).Decode(&body)
	}
	switch r.URL.Path {
	case "/api/v1/models":
		s.mu.Lock()
		defer s.mu.Unlock()
		listed := []any{}
		for _, name := range []string{"model-a", "model-b"} {
			instances := []any{}
			if s.loaded[name] {
				instances = append(instances, map[string]any{"id": "of-" + name, "config": map[string]any{"context_length": 4096}})
			}
			listed = append(listed, map[string]any{"key": name, "display_name": strings.ToUpper(name), "size_bytes": 5000000000,
				"max_context_length": 8192, "loaded_instances": instances})
		}
		answer(http.StatusOK, map[string]any{"models": listed})
	case "/api/v1/models/load":
		s.asked <- body.Model
		select {
		case <-r.Context().Done():
		case said := <-s.reply:
			if said != "" {
				answer(http.StatusInternalServerError, map[string]any{"error": map[string]any{"message": said}})
				return
			}
			s.mu.Lock()
			s.loaded[body.Model] = true
			s.mu.Unlock()
			answer(http.StatusOK, map[string]any{"instance_id": "of-" + body.Model, "load_config": map[string]any{"context_length": 4096}})
		}
	case "/api/v1/models/unload":
		s.mu.Lock()
		delete(s.loaded, strings.TrimPrefix(body.Instance, "of-"))
		s.mu.Unlock()
		answer(http.StatusOK, map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

// TestLMStudioLoadsModelsAsBackgroundJobs verifies the loads and unloads a person asks LM Studio for: a load runs as a job of the lmstudio
// service whose phase says what is loaded, ends done, or failed with the server's own words, can be stopped while it runs and run again
// after it failed or stopped, and is removed even while it runs. A model that is loaded is unloaded when asked, one that is not is
// refused, and another profile sees none of the jobs.
func TestLMStudioLoadsModelsAsBackgroundJobs(t *testing.T) {
	api := &studio{asked: make(chan string, 8), reply: make(chan string, 1), loaded: map[string]bool{}}
	served := httptest.NewServer(api)
	t.Cleanup(served.Close)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(lmstudioconfig.BaseURLEnv, "")
	t.Setenv(lmstudioconfig.APIKeyEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers, keys := provider.New(cfg), credentials.New()
	keys.Keep(cfg)
	catalog := models.New(cfg, &providers.Registry)
	services := runner.New(cfg, nil, &sessions.Registry{}, nil)
	lmstudio.Register(&plugins.Registries{Config: cfg, Provider: &providers.Registry, Credentials: &keys.Registry, Models: &catalog.Registry,
		Runner: &services.Registry, Doctor: &doctor.Registry{}, Status: &status.Registry{}, Monitoring: &monitoring.Registry{}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		services.Close()
		cfg.Close()
	})
	instance, err := providers.Add(cfg, lmstudioconfig.Name, "", "", served.URL+"/v1")
	if err != nil {
		t.Fatal(err)
	}
	loader, ok := providers.Loader(instance)
	if !ok {
		t.Fatal("LM Studio does not load models when asked")
	}
	route, err := keys.Route(t.Context(), instance, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	const owner = lmstudioconfig.Service
	// about verifies that job carries its model and the provider that loads it, both as its record and as its facts.
	about := func(job *runnerv1.Job) {
		t.Helper()
		record, ok := client.RecordOf[providerv1.ModelJob](job)
		if !ok || record.GetModel() != job.GetTitle() || record.GetProvider() != route.Provider {
			t.Errorf("record of job %v = %v, want its model and the provider %s", job, record, route.Provider)
		}
		facts := map[string]string{}
		for _, fact := range job.GetFacts() {
			facts[fact.GetKey()] = fact.GetValue()
		}
		if facts["model"] != record.GetModel() || facts["provider"] != record.GetProvider() {
			t.Errorf("facts of job %v, want the ones in its record %v", job, record)
		}
	}
	load := func(model string) string {
		t.Helper()
		job, err := loader.Load(t.Context(), cfg, route, model)
		if err != nil {
			t.Fatal(err)
		}
		if job.GetState() != runner.TaskRunning || job.GetTitle() != model || job.GetOwner() != owner || job.GetKind() != "load" ||
			!job.GetStoppable() || !job.GetRemovable() || job.GetResumable() || job.GetPhase() == "" || job.GetStarted() == nil {
			t.Fatalf("Load answered %v, want a running job that can be stopped", job)
		}
		about(job)
		return job.GetId()
	}
	begun := func(model string) {
		t.Helper()
		select {
		case got := <-api.asked:
			if got != model {
				t.Fatalf("LM Studio was asked to load %s, want %s", got, model)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("LM Studio was never asked to load %s", model)
		}
	}
	// end follows the job until it no longer runs and returns it with the phases it went through.
	end := func(id string, at func(phase string)) (last runner.Task, phases []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := services.FollowTask(ctx, cfg, owner, id, false, func(now runner.Task) error {
			last = now
			about(now.Message())
			phases = append(phases, now.Phase)
			if at != nil {
				at(now.Phase)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if last.State == runner.TaskRunning || last.Ended.IsZero() || last.Stoppable || !last.Removable {
			t.Fatalf("job %s = %+v, want it ended", id, last)
		}
		return last, phases
	}

	first := load("model-a")
	begun("model-a")
	replied := false
	done, phases := end(first, func(phase string) {
		// The load is answered once a watcher saw what is loaded.
		if strings.HasPrefix(phase, "Loading MODEL-A, ") && strings.Contains(phase, " in LM Studio") && !replied {
			replied = true
			api.reply <- ""
		}
	})
	if done.State != runner.TaskDone || done.Phase != "Loaded" || done.Detail != "model-a is loaded in LM Studio." || done.Error != "" ||
		done.Resumable || !replied {
		t.Errorf("job of a load that went through = %+v after %q, want it done", done, phases)
	}
	if _, _, err := services.StopTask(cfg, owner, first); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("stopping a job that ended = %v, want failed_precondition", err)
	}
	if _, _, err := services.ResumeTask(cfg, owner, first); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("running a job that is done again = %v, want failed_precondition", err)
	}

	if said, err := loader.Unload(t.Context(), cfg, route, "model-a"); err != nil || said != "Unloaded model-a from LM Studio." {
		t.Errorf("Unload = %q, %v, want it unloaded", said, err)
	}
	api.mu.Lock()
	if api.loaded["model-a"] {
		t.Error("model-a is still loaded after Unload")
	}
	api.mu.Unlock()
	if said, err := loader.Unload(t.Context(), cfg, route, "model-a"); err == nil || err.Error() != "model-a is not loaded in LM Studio." {
		t.Errorf("Unload of a model that is not loaded = %q, %v, want it refused", said, err)
	}
	if said, err := loader.Unload(t.Context(), cfg, route, "model-c"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Unload of an unknown model = %q, %v, want not_found", said, err)
	}

	second := load("model-b")
	begun("model-b")
	api.reply <- "Not enough memory"
	failed, _ := end(second, nil)
	if failed.State != runner.TaskFailed || !strings.Contains(failed.Error, "LM Studio failed to load model-b: Not enough memory.") ||
		!failed.Resumable {
		t.Errorf("job of a load LM Studio refused = %+v, want it failed with the server's words", failed)
	}
	if _, again, err := services.ResumeTask(cfg, owner, second); err != nil || again.ID != second || again.State != runner.TaskRunning ||
		again.Error != "" || !again.Ended.IsZero() {
		t.Fatalf("running the failed job again = %+v, %v, want the same job running", again, err)
	}
	begun("model-b")
	if said, stopping, err := services.StopTask(cfg, owner, second); err != nil || !strings.HasPrefix(said, "Stopping job "+second+".") ||
		stopping.Stoppable {
		t.Errorf("StopTask = %q, %+v, %v, want the job stopping", said, stopping, err)
	}
	if stopped, _ := end(second, nil); stopped.State != runner.TaskStopped || stopped.Detail != "Stopped before model-b was loaded." ||
		stopped.Error != "" || !stopped.Resumable {
		t.Errorf("job that was stopped = %+v, want it stopped and able to run again", stopped)
	}

	third := load("model-b")
	begun("model-b")
	if said, err := services.RemoveTask(t.Context(), cfg, owner, third); err != nil || said != "Removed job "+third+"." {
		t.Errorf("RemoveTask of a running job = %q, %v, want it stopped and removed", said, err)
	}
	if _, err := services.Task(cfg, owner, third); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Task after the job was removed = %v, want not_found", err)
	}
	var listed []string
	tasks, err := services.Tasks(cfg, owner, false)
	for _, task := range tasks {
		listed = append(listed, task.ID)
		about(task.Message())
	}
	if err != nil || !slices.Equal(listed, []string{second, first}) {
		t.Errorf("jobs = %q, %v, want %q and %q", listed, err, second, first)
	}
	if elsewhere, err := services.Tasks(cfg.In("other"), owner, false); err != nil || len(elsewhere) > 0 {
		t.Errorf("jobs of another profile = %+v, %v, want none", elsewhere, err)
	}
	if _, err := services.Tasks(cfg, owner, true); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("jobs read by a process the agent started = %v, want permission_denied", err)
	}
}
