package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	pipelineconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
)

// TestTurningSummariesOnNeedsCanLower verifies that the meeting summaries switch declares only turning them off as free, so a ConfigService
// write that turns them on needs CanLower, and that a write to the switch says what it did.
func TestTurningSummariesOnNeedsCanLower(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	pipelineconfig.Register(cfg)
	// The pipeline is nil, because turning summaries off does not read it.
	Register(&server.Registry{}, cfg, nil)
	profile := cfg.In("default")
	_, setting, ok := profile.Setting(pipelineconfig.Enabled)
	if !ok || !profile.Frees(setting, false) || profile.Frees(setting, true) {
		t.Errorf("free changes for %s: off %v, on %v, want only turning summaries off", pipelineconfig.Enabled, profile.Frees(setting, false),
			profile.Frees(setting, true))
	}
	if err := profile.Set(pipelineconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	said := ""
	if err := profile.Noting(func(note string) { said = note }).Change(pipelineconfig.Enabled, false); err != nil {
		t.Fatal(err)
	}
	if profile.GetBool(pipelineconfig.Enabled) || !strings.HasPrefix(said, "Teams meeting summaries disabled.") {
		t.Errorf("turning summaries off says %q and leaves them on %v, want them off with a sentence", said,
			profile.GetBool(pipelineconfig.Enabled))
	}
}
