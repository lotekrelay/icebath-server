package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/pkg/lang"
)

// free reports whether every write changes a setting in a direction the setting declares free (config.Setting.Free). A write to an entry,
// or to a field in an entry, is never free. A request that writes nothing is not free either.
func (g *writing) free(writes []*write) bool {
	return len(writes) > 0 && !slices.ContainsFunc(writes, func(w *write) bool {
		return w.inside != "" || !w.changes || !g.cfg.Frees(w.whole, w.checked)
	})
}

// cleared returns the writes that stage resolves, once the caller may make them. When each write is free, that is at once. Otherwise the
// caller is first held to server.CanLower. Waiting for the user's /confirm can take minutes, so stage then resolves the writes again from
// the profile's current state.
func (g *writing) cleared(ctx context.Context, stage func() ([]*write, error)) ([]*write, error) {
	writes, err := stage()
	if err != nil || g.free(writes) {
		return writes, err
	}
	if err := server.Demand(ctx, server.CanLower, ""); err != nil {
		return nil, err
	}
	return stage()
}

// clearUnset holds the caller to what taking key out of cfg's settings needs: a setting that reaches the whole server is refused to a
// connection held to one profile, and a removal that is not free needs server.CanLower.
func (s *service) clearUnset(ctx context.Context, cfg *config.Config, key string) error {
	if !s.envKey(cfg, key) {
		g := s.writes(ctx, cfg, "", false)
		_, setting, known := cfg.Setting(key)
		if known {
			if err := g.reaches(setting); err != nil {
				return err
			}
			if cfg.Frees(setting, nil) {
				return nil
			}
		} else if err := g.reaches(settingsAt(cfg, key)...); err != nil {
			return err
		}
	}
	return server.Demand(ctx, server.CanLower, "")
}

// settingsAt returns the settings that key touches when key is not a setting itself. For an entry in a table it returns the table. For a
// section it returns the settings in that section and in the sections below it.
func settingsAt(cfg *config.Config, key string) []config.Setting {
	if table, _, under := cfg.Under(key); under {
		return []config.Setting{table}
	}
	below := strings.ToLower(cfg.Key(key)) + "."
	var out []config.Setting
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if strings.HasPrefix(strings.ToLower(setting.Key), below) {
				out = append(out, setting)
			}
		}
	}
	return out
}

// reaches refuses to change settings for a connection held to one profile when one of them reaches the whole server (config.Setting.Wide).
func (g *writing) reaches(settings ...config.Setting) error {
	if !g.scoped {
		return nil
	}
	for _, setting := range settings {
		if setting.Wide {
			return connect.NewError(connect.CodePermissionDenied, fmt.Sprintf(g.l.Copy("refusal:config_wide:text", "%s reaches the whole "+
				"server, and this connection is held to one profile. Change it from a client connected for every profile."),
				setting.Key)).WithDetail(&connect.ErrorDetail{Type: WideRefusal})
		}
	}
	return nil
}

// reachesText refuses text, the new text of the settings file at path, for a connection held to one profile when it changes a setting that
// reaches the whole server.
func (s *service) reachesText(ctx context.Context, cfg *config.Config, path string, text []byte) error {
	g := s.writes(ctx, cfg, "", false)
	if !g.scoped {
		return nil
	}
	var tree any
	if yaml.Unmarshal(text, &tree) != nil {
		tree = nil
	}
	before, after := cfg.Spelled(parsedFile(path)), cfg.Spelled(tree)
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Wide && !config.Equal(config.Dig(before, setting.Key), config.Dig(after, setting.Key)) {
				return g.reaches(setting)
			}
		}
	}
	return nil
}

// writes starts a request that writes cfg's settings, said in the language of ctx.
func (s *service) writes(ctx context.Context, cfg *config.Config, tag string, consented bool) *writing {
	_, scoped := server.Scoped(ctx)
	return &writing{s: s, cfg: cfg, l: lang.Of(ctx), tag: strings.TrimSpace(tag), consented: consented, scoped: scoped}
}
