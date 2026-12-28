package googlemeet

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/googlemeet/words"
	"github.com/lotekrelay/icebath-server/v2/internal/signin"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
)

type commands struct {
	config *config.Config
	calls  *meet.Meet
	// Runs the sign-ins the way SignInService does.
	signIns *signin.SignIns
}

func registerSlash(registry *slash.Registry, cfg *config.Config, calls *meet.Meet, signIns *signin.SignIns) {
	registry.Register(commands{config: cfg, calls: calls, signIns: signIns})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "meet", UiAction: slash.OpenView("meet"), Usage: strings.TrimPrefix(words.Usage, "/meet "),
		Help: "Join a Google Meet call, transcribe captions, speak, and leave", Run: c.run, Sessionless: true,
		Shows: []string{"status", "transcript", "calls", "signed"}}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return words.Run(ctx, c.calls, c.signIns, c.config.In(call.Config.Profile()), call.Argument, call.Platform, call.SessionID)
}
