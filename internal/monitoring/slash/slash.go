package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath-server/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/surface"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// usage is the argument syntax for /monitoring.
const usage = "[status | measures [<word>] | events | test [<export>] | flush [<export>] | token]"

// eventsSaid caps the recent events shown by /monitoring events.
const eventsSaid = 20

// pointsSaid caps the metric points shown by /monitoring measures.
const pointsSaid = 200

type commands struct {
	monitoring *monitoring.Monitoring
}

func Register(registry *slash.Slash, mo *monitoring.Monitoring) {
	registry.Register(commands{monitoring: mo})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "monitoring", UiAction: slash.OpenView("monitoring"), Usage: usage,
		Help: "Show every telemetry export and how its delivery goes",
		Run:  c.run, Shows: []string{"status", "measures", "events"}}}
}

// run handles the /monitoring verbs. Callers outside icebath's own clients see hashed opaque IDs and cannot run /monitoring
// token, and test and flush only the collector export, since the exports plugins bring carry sessions.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("monitoring", usage, strs.Sentence(err.Error())))
	}
	if slash.Asked(words, 0) {
		return help(), nil
	}
	given, err := slash.Parse("monitoring", "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb := strings.ToLower(strs.First(given.Words))
	// One of icebath's own client programs shows the answer to the person on their own device, where raw local names are safe to show.
	local := surface.IsInteractive(call.Platform)
	switch {
	case slash.Helping(verb):
		return help(), nil
	case verb == "" || verb == "status":
		return c.status(c.scope(call), local), nil
	case verb == "measures":
		return c.measures(ctx, strings.ToLower(strings.Join(given.Words[1:], " ")), local), nil
	case verb == "events" && len(given.Words) == 1:
		return c.events(local), nil
	case (verb == "test" || verb == "flush") && len(given.Words) <= 2:
		if call.Commands != nil {
			return "", fmt.Errorf("/monitoring %s sends telemetry off this computer and is restricted in this chat. Run it from your icebath "+
				"client or a chat with full command access.", verb)
		}
		name := ""
		if len(given.Words) == 2 {
			name = strings.ToLower(given.Words[1])
		}
		// An export from a plugin may carry a profile's sessions, so only a person at one of icebath's own clients sends through it. The
		// plugin's own command has the same rule.
		if !surface.IsDirect(call.Platform) {
			if name != "" && name != monitoringconfig.CollectorExport && name != monitoringconfig.PrometheusExport {
				return "", fmt.Errorf("Only a person at an icebath client can send through an export other than the collector, so /monitoring %s "+
					"%s was not run here.", verb, name)
			}
			name = cmp.Or(name, monitoringconfig.CollectorExport)
		}
		if verb == "test" {
			return c.test(ctx, c.scope(call), name)
		}
		return c.flush(ctx, c.scope(call), name)
	case verb == "token" && len(given.Words) == 1:
		return c.token(ctx, call)
	}
	return slash.Answered("", given.Wrong(strs.Typed(verb)+" is not a /monitoring verb. /monitoring help lists them."))
}

// help returns usage instructions for /monitoring.
func help() string {
	return "/monitoring " + usage + "\n" +
		"Shows every telemetry export: the OpenTelemetry collector, the /metrics route, and exports from plugins.\n" +
		"  measures [word]: current metrics, filtered to names containing the word\n" +
		"  events: recent events\n" +
		"  test [export]: sends a test through one export or all of them now, even if export is disabled\n" +
		"  flush [export]: sends what one export or all of them hold queued now\n" +
		"  token: the token a Prometheus scraper sends to /metrics, made on first use, in one of icebath's own clients on this " +
		"computer\n" +
		"Turn the export on and set where it goes in /settings monitoring."
}

// token answers with the token a scraper sends to /metrics, making it on first use, and the variable that stores it. The token opens
// the metrics of every profile, so only one of icebath's own clients on this computer, connected for every profile, gets it, never a
// chat app whose history would keep it, and making it needs the user's word as MonitoringService.Token does.
func (c commands) token(ctx context.Context, call *slash.Call) (string, error) {
	if !surface.IsOwn(call.Platform) || !server.Here(ctx) {
		return "", errors.New("The /metrics token opens the metrics of every profile on this server, so /monitoring token works only " +
			"in one of icebath's own clients on this computer, connected for every profile. Nothing was made.")
	}
	if err := server.Demand(ctx, server.CanLower, "/monitoring token"); err != nil {
		return "", err
	}
	token, err := c.monitoring.Token()
	if err != nil {
		return "", fmt.Errorf("The /metrics token could not be saved: %s", strs.Sentence(err.Error()))
	}
	return "The /metrics token is " + token + "\n\n" +
		"It is stored as " + monitoringconfig.TokenVariable + " in the .env file of the server's profile. A Prometheus scraper sends it " +
		"in the header Authorization: Bearer <token>. Choose who must send it with the access setting in /settings monitoring.", nil
}

// scope returns the settings for call's profile.
func (c commands) scope(call *slash.Call) *config.Config {
	return c.monitoring.Config().In(call.Config.Profile())
}

// status lists every export's state. It also lists the IDs that this process exports when the answer stays on the user's own device.
func (c commands) status(cfg *config.Config, local bool) string {
	var b strings.Builder
	b.WriteString("**Monitoring**\n")
	for _, export := range c.monitoring.Exports(cfg) {
		b.WriteString("\n**" + export.Title + "**\n\n")
		for line := range strings.SplitSeq(export.Said, "\n") {
			b.WriteString("- " + line + "\n")
		}
	}
	attributes, unsent := c.monitoring.Resource()
	if len(unsent) > 0 {
		b.WriteString("\n")
	}
	for _, label := range unsent {
		b.WriteString("- " + label + "\n")
	}
	if local {
		for _, attribute := range attributes {
			if attribute.Key == "service.instance.id" || attribute.Key == "icebath.install.id" {
				fmt.Fprintf(&b, "\n%s exports as %s.", attribute.Key, attribute.Value)
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// labels formats label pairs, showing raw values locally and opaque IDs elsewhere.
func (c commands) labels(pairs []monitoring.Pair, local bool) string {
	if len(pairs) == 0 {
		return ""
	}
	parts := make([]string, len(pairs))
	for i, pair := range pairs {
		value := pair.Value
		if !local {
			value = c.monitoring.Leaving(pair)
		}
		parts[i] = pair.Name + "=" + value
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// measures formats current metric points matching word.
func (c commands) measures(ctx context.Context, word string, local bool) string {
	var lines []string
	more := 0
	for _, measure := range c.monitoring.Measure(ctx) {
		if word != "" && !strings.Contains(measure.Name, word) {
			continue
		}
		for _, sample := range measure.Points {
			if len(lines) >= pointsSaid {
				more++
				continue
			}
			lines = append(lines, "- "+measure.Name+c.labels(sample.Labels, local)+" "+strs.Number(sample.Value)+unit(measure.Unit))
		}
	}
	if len(lines) == 0 {
		if word != "" {
			return "No metric names match " + word + "."
		}
		return "No metrics recorded yet."
	}
	said := "**Metrics**\n\n" + strings.Join(lines, "\n")
	if more > 0 {
		said += "\n\n" + strs.Count(more, "more point") + " omitted. Pass a filter word to /monitoring measures to narrow results."
	}
	return said
}

// unit formats a metric unit suffix.
func unit(given string) string {
	switch given {
	case "", "1":
		return ""
	case "By":
		return " bytes"
	case "s":
		return " s"
	}
	return " " + strings.Trim(given, "{}")
}

// events formats recent events, newest first.
func (c commands) events(local bool) string {
	recent := c.monitoring.Recent()
	if len(recent) == 0 {
		return "No events recorded since process start."
	}
	var b strings.Builder
	b.WriteString("**Recent events (newest first)**\n\n")
	for i, said := len(recent)-1, 0; i >= 0 && said < eventsSaid; i, said = i-1, said+1 {
		told := recent[i]
		line := "- " + told.At.Local().Format(time.TimeOnly) + " " + told.Name + " " + c.labels(told.Labels, local)
		if told.Cause != "" {
			line += " " + string(told.Cause)
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// title returns the name of the export called name for a person.
func (c commands) title(cfg *config.Config, name string) string {
	for _, export := range c.monitoring.Exports(cfg) {
		if export.Name == name {
			return export.Title
		}
	}
	return name
}

// mark returns the sign in front of a result line.
func mark(went, skipped bool) string {
	switch {
	case skipped:
		return "–"
	case went:
		return "✓"
	}
	return "✗"
}

// test sends a test through the export called name, or through every export when name is empty, and formats the result of each signal.
func (c commands) test(ctx context.Context, cfg *config.Config, name string) (string, error) {
	all, err := c.monitoring.Try(ctx, cfg, name)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("**Test sent**\n")
	last := ""
	for _, tried := range all {
		if tried.Export != last {
			last = tried.Export
			b.WriteString("\n" + c.title(cfg, last) + "\n")
		}
		fmt.Fprintf(&b, "%s %s to %s: %s\n", mark(tried.Went, tried.Skipped), strs.Capital(tried.Signal), tried.Where, tried.Said)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// flush sends what the export called name, or every export when name is empty, holds queued, and formats the result of each.
func (c commands) flush(ctx context.Context, cfg *config.Config, name string) (string, error) {
	all, err := c.monitoring.Flush(ctx, cfg, name)
	if err != nil {
		return "", err
	}
	lines := []string{"**Queues sent**", ""}
	for _, flushed := range all {
		lines = append(lines, mark(flushed.Went, flushed.Skipped)+" "+c.title(cfg, flushed.Export)+": "+flushed.Said)
	}
	return strings.Join(lines, "\n"), nil
}
