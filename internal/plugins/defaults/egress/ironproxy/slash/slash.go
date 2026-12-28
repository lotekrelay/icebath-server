package slash

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/access"
	ironconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/server"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	egressv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// name is the key proxy's slash command.
const name = "egress"

// usage describes the /egress arguments.
const usage = "[status [tokens] | on | off | setup [port <n>] [stopped] | rotate [confirm] [port <n>] [stopped] | " +
	"source env [port <n>] [stopped] | source <store> [port <n>] [stopped] | start | stop | restart | reload]"

type commands struct {
	config   *config.Config
	verbs    *ironserver.Verbs
	sessions *sessions.Registry
	// services starts, stops and restarts a profile's proxy, like RunnerService.Control
	services *runner.Registry
}

func Register(registry *slash.Registry, cfg *config.Config, verbs *ironserver.Verbs, stores *sessions.Registry, services *runner.Registry) {
	registry.Register(commands{config: cfg, verbs: verbs, sessions: stores, services: services})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: name, Aliases: []string{"proxy"}, Usage: usage,
		Help: "Show the key proxy, turn it on or off, set it up again, or start, stop, restart or reload it", Run: c.run,
		Values: c.values,
		// The verbs that can leave Docker sandboxes without the proxy, or change the keys sandboxes use, need the same capability as those
		// changes need through EgressService.Turn and RunnerService.Control.
		Who: []slash.Who{{Verbs: []string{"on", "off", "setup", "rotate", "source", "stop", "restart"}, Grant: server.CanLower,
			Because: "can leave Docker sandboxes without the key proxy or change the keys they use"}},
		UiAction: slash.OpenView(name), Shows: []string{"status"}, Sessionless: true}}
}

// run handles the /egress verbs for the session's profile, or for the caller's outside a session. A restricted chat may only read the
// status.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong(name, usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse(name, "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb, rest := "status", []string(nil)
	if len(given.Words) > 0 {
		verb, rest = strings.ToLower(given.Words[0]), given.Words[1:]
	}
	if slash.Helping(verb) {
		return help(), nil
	}
	request, tokens, err := parse(verb, rest, given)
	if err != nil {
		return slash.Answered("", err)
	}
	switch {
	case verb != "status" && call.Commands != nil:
		return "", errors.New("Only /egress status is allowed in this chat.")
	case tokens && !access.Local(call.Platform):
		return "", errors.New("Whole stand-in tokens are shown only to a client on this computer.")
	}
	cfg := call.Config
	if call.SessionID != "" {
		if cfg, err = c.sessions.Profile(ctx, c.config, call.SessionID); err != nil {
			return "", err
		}
	}
	switch verb {
	case "status":
		return c.verbs.Text(ctx, cfg, tokens), nil
	case "rotate":
		if !request.GetRotate() {
			if warning := c.verbs.Status(ctx, cfg).GetRotateWarning(); warning != "" {
				return warning + " Run /egress rotate confirm to replace them.", nil
			}
			request.Rotate = true
		}
		return turned(c.verbs.Turn(ctx, cfg, request))
	case "on", "off", "setup", "source":
		return turned(c.verbs.Turn(ctx, cfg, request))
	case "start", "stop", "restart":
		control := map[string]string{"start": runner.VerbUp, "stop": runner.VerbDown, "restart": runner.VerbRestart}[verb]
		acted, err := c.services.Host().ControlUnit(ctx, cfg, ironconfig.Service, ironconfig.Unit, control, 0)
		if err != nil {
			return "", err
		}
		return acted.Said()
	case "reload":
		if err := c.verbs.Reload(ctx, cfg); err != nil {
			return "", err
		}
		return "Reloaded the key proxy rules without dropping connections. New or changed API keys still need /egress restart, because the " +
			"proxy reads them only when it starts.", nil
	}
	return slash.Answered("", given.Wrong("Unknown /egress command: "+strings.Join(given.Words, " ")+"."))
}

// parse reads the words after verb: the turn request a turning verb sends, and for status whether the tokens are shown whole. A verb
// that takes nothing after it refuses any words.
func parse(verb string, rest []string, given slash.Given) (*egressv1.TurnRequest, bool, error) {
	request := &egressv1.TurnRequest{On: true}
	switch verb {
	case "status":
		switch {
		case len(rest) == 0:
			return nil, false, nil
		case len(rest) == 1 && strings.EqualFold(rest[0], "tokens"):
			return nil, true, nil
		}
		return nil, false, given.Wrong("/egress status takes only the word tokens.")
	case "on":
	case "off":
		request.On = false
	case "setup":
		request.Again = true
	case "rotate":
		request.Again = true
		if len(rest) > 0 && strings.EqualFold(rest[0], "confirm") {
			request.Rotate, rest = true, rest[1:]
		}
	case "source":
		request.Again = true
		if len(rest) == 0 {
			return nil, false, given.Wrong("Give the source: env, or the name of a secret store.")
		}
		request.CredentialSource, rest = strings.ToLower(rest[0]), rest[1:]
		if request.CredentialSource == "environment" {
			request.CredentialSource = ironconfig.FromEnv
		}
	case "start", "stop", "restart", "reload":
		if len(rest) > 0 {
			return nil, false, given.Wrong("/egress " + verb + " takes nothing after it.")
		}
		return nil, false, nil
	default:
		return nil, false, given.Wrong("Unknown /egress command: " + strings.Join(given.Words, " ") + ".")
	}
	if (verb == "on" || verb == "off") && len(rest) > 0 {
		return nil, false, given.Wrong("/egress " + verb + " takes nothing after it.")
	}
	for len(rest) > 0 {
		switch word := strings.ToLower(rest[0]); {
		case word == "stopped":
			request.Stopped, rest = true, rest[1:]
		case word == "port" && len(rest) > 1:
			port, err := strconv.Atoi(rest[1])
			if err != nil || port < 1 || port > 65533 {
				return nil, false, given.Wrong("The port is a number from 1 to 65,533, because the proxy also listens on the two ports after it.")
			}
			request.TunnelPort, rest = int32(port), rest[2:]
		default:
			return nil, false, given.Wrong("/egress " + verb + " does not take " + strs.Typed(rest[0]) + ".")
		}
	}
	return request, false, nil
}

// turned words what a turn said, one line each, ending with its outcome. A turn that failed is an error carrying the same lines.
func turned(turn ironserver.Turned) (string, error) {
	lines := make([]string, 0, len(turn.Lines)+1)
	for _, line := range turn.Lines {
		switch line.GetTone() {
		case egressv1.Tone_TONE_STEP:
			lines = append(lines, line.GetText()+":")
		case egressv1.Tone_TONE_WARN:
			lines = append(lines, "  Warning: "+line.GetText())
		case egressv1.Tone_TONE_BAD:
			lines = append(lines, "  Failed: "+line.GetText())
		default:
			lines = append(lines, "  "+line.GetText())
		}
	}
	done := turn.Done
	if done == nil {
		return "", errors.New(strings.Join(append(lines, "The key proxy stopped before it said how the change ended."), "\n"))
	}
	lines = append(lines, done.GetNote())
	if !done.GetOk() {
		return "", errors.New(strings.Join(lines, "\n"))
	}
	return strings.Join(lines, "\n"), nil
}

// values offers env and the profile's secret stores as sources for the keys.
func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Hole != "store" || ask.Config == nil {
		return nil
	}
	var out []slash.Value
	for _, store := range c.verbs.Stores(ask.Config) {
		out = append(out, slash.Value{Text: store.Name, About: store.Label})
	}
	return out
}

// help is the detailed /egress usage.
func help() string {
	return "/egress " + usage + "\n" +
		"The key proxy keeps your API keys out of Docker sandboxes: they get stand-in tokens, and the proxy puts the real keys on " +
		"their outbound requests.\n" +
		"  status: the proxy, its files, its process and its stand-in tokens, masked (tokens shows them whole, only to a client on this computer)\n" +
		"  on, off: turn key hiding on (setting the proxy up first when needed) or off (stopping the proxy)\n" +
		"  setup: find provider keys again and mint tokens for new providers, keeping the existing tokens\n" +
		"  rotate: replace every stand-in token. Running sandboxes are refused until they restart, so it asks for confirm first\n" +
		"  source env, source <store>: set the proxy up again reading the real keys from the environment or from a secret store\n" +
		"  port <n> sets the port sandboxes reach the proxy on, and stopped leaves the proxy stopped after setup\n" +
		"  start, stop, restart: run the proxy with its saved setup. Restart after changing API keys, because it reads them only when it starts\n" +
		"  reload: read edited rules from proxy.yaml without dropping connections"
}
