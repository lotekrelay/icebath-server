package server

import "github.com/lotekrelay/icebath-server/v2/internal/slash"

// Outcomes of a slash command run for a client.
const (
	commandRan     = "ran"
	commandMisused = "misused"
	commandFailed  = "failed"
	commandBlocked = "blocked"
	commandUnknown = "unknown"
)

// commandOutcome collects what a slash command came to when its caller wants the answer returned instead of posted to the session.
type commandOutcome struct {
	outcome, command, argument, output string
	// lasting says a command that may stop or restart this server ran, so the answer is kept on disk (slash.Command.Lasting).
	lasting bool
}

// ran records that command ran with argument and said note, that it did nothing because argument broke its usage, which note then shows,
// or that it failed with note as the explanation.
func (o *commandOutcome) ran(command, argument, note string, failed bool) {
	o.outcome, o.command, o.argument, o.output = commandRan, command, argument, note
	switch {
	case slash.Misused(note):
		o.outcome = commandMisused
	case failed:
		o.outcome = commandFailed
	}
}

// blocked records that a pre_command hook stopped or handled command, with the hook's note.
func (o *commandOutcome) blocked(command, argument, note string) {
	o.outcome, o.command, o.argument, o.output = commandBlocked, command, argument, note
}

// unknown records that the line named no command, with the suggestion of the nearest ones.
func (o *commandOutcome) unknown(note string) {
	o.outcome, o.output = commandUnknown, note
}
