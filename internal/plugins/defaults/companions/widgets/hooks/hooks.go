package hooks

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/mood"
)

// follower tells the pet's moods what each profile's agent is doing.
type follower struct {
	moods *mood.Moods
}

func Register(registry *hooks.Registry, moods *mood.Moods) {
	registry.Register(follower{moods: moods})
}

// Hooks returns observers that never block: a reply begins with its message and shows it still runs with each tool call it finished,
// a question opens and closes, and a reply ends finished, failed or stopped.
func (f follower) Hooks(cfg *config.Config) []hooks.Hook {
	profile := cfg.Profile()
	watch := func(point string, note func(event hooks.Event)) hooks.Hook {
		return hooks.Hook{Point: point, Name: "pet_mood[" + point + "]", Owner: "widgets",
			Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
				note(event)
				return nil, nil
			}}
	}
	return []hooks.Hook{
		watch(hooks.PreLLMCall, func(event hooks.Event) {
			if e, ok := event.(hooks.Prompt); ok {
				f.moods.Began(profile, e.Turn)
			}
		}),
		// A reply can start without its own message, such as when it continues after a restart. Its first tool call shows that it runs.
		watch(hooks.PostToolCall, func(event hooks.Event) {
			if e, ok := event.(hooks.ToolDone); ok {
				f.moods.Began(profile, e.Turn)
			}
		}),
		watch(hooks.HumanInputRequest, func(event hooks.Event) {
			if e, ok := event.(hooks.HumanInput); ok {
				f.moods.Asked(profile, e.ID, e.Turn)
			}
		}),
		watch(hooks.HumanInputResolved, func(event hooks.Event) {
			if e, ok := event.(hooks.HumanAnswered); ok {
				f.moods.Answered(profile, e.ID)
			}
		}),
		watch(hooks.SessionEnd, func(event hooks.Event) {
			e, ok := event.(hooks.TurnEnded)
			if !ok {
				return
			}
			outcome := mood.Failed
			switch {
			case e.Interrupted:
				outcome = mood.Idle
			case e.Completed:
				outcome = mood.Done
			}
			f.moods.Ended(profile, e.Turn, outcome)
		}),
	}
}
