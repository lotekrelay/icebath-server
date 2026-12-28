package slash

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/slash/views"
	"github.com/lotekrelay/icebath-server/v2/internal/status"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// runsUsage is what /runs takes after its name.
const runsUsage = "[@profile] [list | stop <run> [<reason>] | jobs [<service>] | pause <job> | resume <job> | remove <job> | " +
	"deliveries [<run>] | resend <delivery> | drop <delivery> | gone | revive <destination>]"

// changing lists the /runs verbs that change something. A chat sender limited to some commands may run none of them.
var changing = []string{"stop", "cancel", "pause", "resume", "remove", "resend", "drop", "revive"}

// shownDeliveries caps the deliveries /runs deliveries lists.
const shownDeliveries = 50

// runs answers /runs for one runner.
type runs struct {
	runner *runner.Runner
	// told answers a bare /runs with the runner's own status
	told views.Said
}

// Viewing adds /runs to host. A bare /runs answers with told, which is the runner's own status. The verbs act on the profile's runs and
// deliveries like RunnerService does.
func Viewing(host *slash.Slash, rn *runner.Runner, told status.Registrant) {
	r := runs{runner: rn, told: views.Told("Nothing runs unattended in this profile.", told)}
	host.Register(slash.Commands{views.Of("runs", runsUsage, "Monitor and stop unattended runs and background jobs, and resend or drop deliveries",
		r.said, "stop ...", "cancel ...", "pause ...", "resume ...", "remove ...", "resend ...", "drop ...", "revive ...")})
}

// said runs the /runs verb in rest for cfg's profile. When rest has no verb, it answers with the runner's status.
func (r runs) said(ctx context.Context, cfg *config.Config, call *slash.Call, rest string) (string, error) {
	words, err := strs.Chat(rest)
	if err != nil {
		return "", err
	}
	verb := "list"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return "Usage: /runs " + runsUsage + "\nWith no arguments, /runs shows what runs unattended in the profile. stop asks an active " +
			"run to stop, with an optional reason. jobs lists background jobs such as downloads and compressions, for every service or " +
			"a single service, and says what a removal deletes. pause stops a job, which keeps what it did when it can, resume runs a " +
			"stopped, failed or cut off job again, and remove takes a job off the list, stopping it first when it runs. deliveries " +
			"lists the deliveries that wait, failed or may not have arrived, with their IDs. resend sends a failed or unconfirmed " +
			"delivery again, and drop discards one that waits. gone lists the destinations deliveries skip because they are gone for " +
			"good, and revive lets deliveries use a destination again. From a chat app, /runs shows and changes only the chat's own " +
			"profile, and only command admins may change anything.", nil
	}
	var args []string
	for _, word := range words[min(1, len(words)):] {
		args = append(args, word.Text)
	}
	if err := kept(ctx, cfg, call, verb); err != nil {
		return "", err
	}
	return slash.Answered(r.verb(ctx, cfg, call, verb, args))
}

// kept returns an error when a chat sender may not run verb for cfg's profile. A chat may use only its own profile, since no ticket holds a
// chat to its profile. A sender may change nothing when the chat limits that sender to some commands. The command's own rules (slash.Who)
// check neither the profile nor such a limit. An icebath client reaches what its connection reaches.
func kept(ctx context.Context, cfg *config.Config, call *slash.Call, verb string) error {
	if call.From(ctx).Kind()&slash.Clients != 0 {
		return nil
	}
	if own := call.Config.Profile(); cfg.Profile() != own {
		return errors.New("From a chat, /runs shows and changes only the chat's own profile, " + own + ". Use an icebath client for profile " +
			cfg.Profile() + ".")
	}
	if call.Commands != nil && slices.Contains(changing, verb) {
		return errors.New("Only command admins can run /runs " + verb + " here.")
	}
	return nil
}

// verb runs one /runs verb with its arguments.
func (r runs) verb(ctx context.Context, cfg *config.Config, call *slash.Call, verb string, args []string) (string, error) {
	switch verb {
	case "list", "ls", "show", "status":
		if len(args) > 0 {
			return "", slash.Wrong("runs", runsUsage, verb+" takes no arguments.")
		}
		return r.told(ctx, cfg, call, "")
	case "stop", "cancel":
		if len(args) == 0 {
			return "", slash.Wrong("runs", runsUsage, "stop takes an active run ID and an optional reason.")
		}
		record, err := r.runner.StopRun(cfg.Profile(), args[0], strings.Join(args[1:], " "))
		if err != nil {
			return "", err
		}
		return runner.Stopping(record), nil
	case "jobs":
		if len(args) > 1 {
			return "", slash.Wrong("runs", runsUsage, "jobs takes at most one service name from the /services list.")
		}
		return r.jobs(cfg, strings.Join(args, ""))
	case "pause", "resume", "remove":
		if len(args) != 1 {
			return "", slash.Wrong("runs", runsUsage, verb+" takes one background job ID from the /runs jobs list.")
		}
		return r.act(ctx, cfg, verb, args[0])
	case "deliveries":
		if len(args) > 1 {
			return "", slash.Wrong("runs", runsUsage, "deliveries takes at most one run ID.")
		}
		return r.deliveries(cfg, strings.Join(args, ""))
	case "resend":
		if len(args) != 1 {
			return "", slash.Wrong("runs", runsUsage, "resend takes one delivery ID from the /runs deliveries list.")
		}
		return r.runner.Resend(cfg, args[0])
	case "drop":
		if len(args) != 1 {
			return "", slash.Wrong("runs", runsUsage, "drop takes one delivery ID from the /runs deliveries list.")
		}
		return r.runner.Drop(cfg, args[0])
	case "gone", "dead":
		if len(args) > 0 {
			return "", slash.Wrong("runs", runsUsage, "gone takes no arguments.")
		}
		return r.gone(cfg), nil
	case "revive":
		if len(args) != 1 {
			return "", slash.Wrong("runs", runsUsage, "revive takes one destination from the /runs gone list, or a delivery address.")
		}
		return r.runner.Revive(cfg, args[0])
	}
	return "", slash.Wrong("runs", runsUsage, "Unknown /runs command: "+verb+".")
}

// jobs lists the background jobs that cfg's profile sees, newest first, and says which verbs each job accepts. When owner is not empty, it
// lists only the jobs from the service named owner.
func (r runs) jobs(cfg *config.Config, owner string) (string, error) {
	tasks, err := r.runner.Tasks(cfg, owner, false)
	if err != nil {
		return "", err
	}
	if len(tasks) == 0 {
		return "No background jobs.", nil
	}
	lines := make([]string, 0, len(tasks))
	for _, t := range tasks {
		line := t.ID + ": " + t.OwnerTitle + ", " + t.Kind + " " + strs.Line(t.Title) + ", " + strs.Lower(strs.Filled(t.Phase, t.State))
		if t.State == runner.TaskRunning && t.Total > 0 {
			line += ", " + strconv.Itoa(int(float64(t.Done)*100/float64(t.Total))) + "%"
		}
		line += "."
		if why := strs.Line(strs.Filled(t.Error, t.Detail)); why != "" {
			line += " " + strs.Full(why)
		}
		switch {
		case t.Stoppable:
			line += " Stop it with /runs pause " + t.ID + "."
		case t.Resumable:
			line += " Run it again with /runs resume " + t.ID + "."
		}
		if t.Removable && t.Deletes != "" {
			line += " /runs remove " + t.ID + " deletes " + t.Deletes + "."
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

// act stops, resumes or removes the background job id. It makes the same permission check as RunnerService.
func (r runs) act(ctx context.Context, cfg *config.Config, verb, id string) (string, error) {
	action := map[string]runner.TaskAction{"pause": runner.StopsTask, "resume": runner.ResumesTask, "remove": runner.RemovesTask}[verb]
	if r.runner.HoldsTask(cfg, "", id, action) {
		if why := slash.Guard(ctx); why != "" {
			return "", errors.New("/runs " + verb + " of this job lowers a protection, so it was not run. " + why)
		}
		if err := server.Demand(ctx, server.CanLower, "/runs "+verb); err != nil {
			return "", err
		}
	}
	switch action {
	case runner.StopsTask:
		said, _, err := r.runner.StopTask(cfg, "", id)
		return said, err
	case runner.ResumesTask:
		said, _, err := r.runner.ResumeTask(cfg, "", id)
		return said, err
	}
	return r.runner.RemoveTask(ctx, cfg, "", id)
}

// deliveries lists the deliveries in cfg's profile that wait, are being sent, failed or may not have arrived, newest first. It says whether
// Resend or Drop accepts each delivery. When run is not empty, it lists only the deliveries from that run.
func (r runs) deliveries(cfg *config.Config, run string) (string, error) {
	queued, err := r.runner.Deliveries(cfg, run, shownDeliveries, runner.DeliveryWaiting, runner.DeliverySending, runner.DeliveryFailed,
		runner.DeliveryUnknown)
	if err != nil {
		return "", err
	}
	if len(queued) == 0 {
		return "No delivery waits, failed or may not have arrived.", nil
	}
	lines := make([]string, 0, len(queued))
	for _, q := range queued {
		line := q.ID + ": " + strs.Line(strs.Filled(q.Title, q.Source, "a run")) + " to " + r.runner.Said(cfg, q.Address) + ", " +
			q.State
		if q.Tries > 0 {
			line += " after " + strs.Count(q.Tries, "try")
		}
		if !q.Next.IsZero() {
			line += ", next try at " + q.Next.Local().Format(time.DateTime)
		}
		line += "."
		if why := strs.Line(strs.Filled(q.Held, q.Err)); why != "" {
			line += " " + strs.Full(why)
		}
		switch q.State {
		case runner.DeliveryFailed, runner.DeliveryUnknown:
			line += " Send it again with /runs resend " + q.ID + "."
		case runner.DeliveryWaiting:
			line += " Discard it with /runs drop " + q.ID + "."
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

// gone lists the destinations of cfg's profile that deliveries skip because they are gone for good, most recently marked first.
func (r runs) gone(cfg *config.Config) string {
	dead := r.runner.DeadTargets(cfg)
	if len(dead) == 0 {
		return "No delivery destination is marked gone."
	}
	lines := make([]string, 0, len(dead))
	for _, target := range dead {
		line := target.Key + " (" + r.runner.Said(cfg, target.Address) + "), marked gone " + target.Marked.Local().Format(time.DateTime) +
			". Deliveries try it again after " + target.Expires().Local().Format(time.DateTime) + ", or once you run /runs revive " +
			target.Key + "."
		if why := strs.Line(target.Why); why != "" {
			line += " " + strs.Full(why)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
