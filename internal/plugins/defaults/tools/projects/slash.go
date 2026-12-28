package projects

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/projects/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/surface"
)

type commands struct {
	verbs *server.Verbs
}

func registerSlash(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "projects", UiAction: slash.OpenView("projects"), Usage: "[list|show|create|switch|use|rename|describe|add|remove|main|label|bind|unbind|archive|restore|" +
			"delete] ...", Help: "Manage named project workspace groups", Sessionless: true, Run: c.projects, Shows: []string{"list", "show"}},
		{Name: "cd", Usage: "[folder]", Help: "Change the working directory for this session", Run: c.cd},
	}
}

// cd changes or prints the session's working directory, restricting non-local surfaces to existing subdirectories or project folders.
func (c commands) cd(ctx context.Context, call *slash.Call) (string, error) {
	asked := from(ctx, call)
	// Any command on one of icebath's own surfaces moves the session anywhere, whoever sent it.
	asked.Chat = !surface.IsLocal(call.Platform)
	return slash.Answered(c.verbs.Cd(ctx, asked, call.Argument))
}

// projects runs /projects subcommands for the call's profile, returning usage errors as plain command output.
func (c commands) projects(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, from(ctx, call), call.Argument))
}

// from tells the verbs who sent the call. A person in an icebath client reaches the folders ProjectService reaches.
func from(ctx context.Context, call *slash.Call) server.From {
	return server.From{Profile: call.Config.Profile(), Session: call.SessionID, Cwd: call.Cwd, Limited: call.Commands != nil,
		Chat: !call.Direct(ctx)}
}
