package gateway

import (
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/speech"
)

// registerService exposes messaging platforms with their preferred voice-note formats and audio upload limits to the speech registry.
func registerService(registry *speech.Registry, host *gateway.Gateway) {
	registry.Register(chats{gateway: host})
}

// chats adapts gateway.Gateway to the speech service platform interface.
type chats struct {
	gateway *gateway.Gateway
}

// Platforms do not provide TTS voices, STT recognizers, or wake engines.
func (chats) Voices(*config.Config) []speech.Voice           { return nil }
func (chats) Recognizers(*config.Config) []speech.Recognizer { return nil }
func (chats) Engines(*config.Config) []speech.Engine         { return nil }

// ChatApps returns config options for all registered messaging platforms.
func (c chats) ChatApps(cfg *config.Config) []config.Option {
	return c.gateway.Options(cfg)()
}

// VoiceFormat returns the voice-note container format preferred by app.
func (c chats) VoiceFormat(cfg *config.Config, app string) string {
	platform, _ := c.gateway.Platform(cfg, app)
	return platform.VoiceFormat
}

// AudioLimit returns app's size limit for an audio file in bytes, or 0 when app does not state a limit.
func (c chats) AudioLimit(cfg *config.Config, app string) int {
	platform, _ := c.gateway.Platform(cfg, app)
	return platform.AudioLimit
}
