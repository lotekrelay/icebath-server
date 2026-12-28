package provider

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	lmstudioconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
)

type specs struct {
	loader *loader.Loader
}

// Register registers the LM Studio provider spec. Its loader loads the model in LM Studio before sending requests.
func Register(registry *provider.Registry, l *loader.Loader) {
	registry.Register(specs{loader: l})
}

// Loads reports whether instance is an LM Studio server.
func (s specs) Loads(instance provider.Instance) bool {
	return instance.Spec.Name == lmstudioconfig.Name
}

// Load starts a job that loads model in the LM Studio server route reaches.
func (s specs) Load(_ context.Context, cfg *config.Config, route provider.Route, model string) (*runnerv1.Job, error) {
	return s.loader.Start(cfg, route, model).Message(), nil
}

// Unload unloads model from the LM Studio server route reaches.
func (s specs) Unload(ctx context.Context, cfg *config.Config, route provider.Route, model string) (string, error) {
	return s.loader.Unload(ctx, cfg, route, model)
}

func (s specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Prepare:            s.loader.Prepare,
		Name:               lmstudioconfig.Name,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning"},
		DisplayName:        lmstudioconfig.Title,
		Description:        "Models LM Studio runs on your own hardware",
		BaseURL:            lmstudioconfig.BaseURL,
		BaseURLEnv:         lmstudioconfig.BaseURLEnv,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{lmstudioconfig.APIKeyEnv},
		Aliases:            []string{"lm-studio", "lm_studio"},
		Local:              true,
		VisionToolMessages: true,
		Settings:           lmstudioconfig.Settings(),
	}}
}
