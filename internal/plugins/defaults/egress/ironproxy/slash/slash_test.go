package slash

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	ironconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironrunner "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/runner"
	ironserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/server"
	ironterminal "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	runnerserver "github.com/lotekrelay/icebath-server/v2/internal/runner/server"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	egressv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/egress/v1"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// parsed runs the /egress argument parser on line.
func parsed(t *testing.T, line string) (*egressv1.TurnRequest, bool, error) {
	t.Helper()
	words, err := strs.Chat(line)
	if err != nil {
		t.Fatal(err)
	}
	given, err := slash.Parse(name, "", usage, slash.Options{}, line, words)
	if err != nil {
		t.Fatal(err)
	}
	return parse(strings.ToLower(given.Words[0]), given.Words[1:], given)
}

// TestEveryEgressVerbSendsTheTurnItNames verifies the turn request each turning verb sends, with the port and stopped words, and that
// the verbs taking nothing after them refuse words.
func TestEveryEgressVerbSendsTheTurnItNames(t *testing.T) {
	for line, want := range map[string]*egressv1.TurnRequest{
		"on":                             {On: true},
		"off":                            {},
		"setup":                          {On: true, Again: true},
		"setup port 9100 stopped":        {On: true, Again: true, TunnelPort: 9100, Stopped: true},
		"rotate":                         {On: true, Again: true},
		"rotate confirm":                 {On: true, Again: true, Rotate: true},
		"rotate CONFIRM stopped":         {On: true, Again: true, Rotate: true, Stopped: true},
		"source env":                     {On: true, Again: true, CredentialSource: "env"},
		"source vault_a port 9200":       {On: true, Again: true, CredentialSource: "vault_a", TunnelPort: 9200},
		"Source Environment stopped":     {On: true, Again: true, CredentialSource: "env", Stopped: true},
		"setup stopped port 65533":       {On: true, Again: true, TunnelPort: 65533, Stopped: true},
		"rotate confirm port 1 stopped":  {On: true, Again: true, Rotate: true, TunnelPort: 1, Stopped: true},
		"rotate stopped":                 {On: true, Again: true, Stopped: true},
		"rotate confirm stopped port 99": {On: true, Again: true, Rotate: true, TunnelPort: 99, Stopped: true},
	} {
		request, tokens, err := parsed(t, line)
		if err != nil || tokens || !proto.Equal(request, want) {
			t.Errorf("/egress %s = %v, %v, %v, want %v", line, request, tokens, err, want)
		}
	}
	for _, line := range []string{"on now", "off here", "setup port", "setup port 0", "setup port 65534", "setup port many", "source",
		"source env vault", "start now", "stop it", "restart all", "reload rules", "status all", "rotate please", "frobnicate"} {
		if request, _, err := parsed(t, line); err == nil {
			t.Errorf("/egress %s = %v, want a usage error", line, request)
		}
	}
	if request, tokens, err := parsed(t, "status tokens"); err != nil || !tokens || request != nil {
		t.Errorf("/egress status tokens = %v, %v, %v, want the whole tokens", request, tokens, err)
	}
}

// TestEgressRefusesWhatTheSenderMayNotDo verifies that a restricted chat may only read the status, that a sender who may not lower a
// protection (tools.GuardOf) is refused every verb that can leave sandboxes without the proxy or change their keys, and that whole
// stand-in tokens are refused outside this computer, all before anything runs.
func TestEgressRefusesWhatTheSenderMayNotDo(t *testing.T) {
	c := commands{}
	ctx := context.Background()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	registry := &slash.Registry{}
	registry.Register(c)
	command, _, ok := registry.Command(cfg, "/"+name)
	if !ok || !command.Sessionless {
		t.Fatalf("Command(/%s) = %+v, %v, want a command that runs without a session", name, command, ok)
	}
	for _, argument := range []string{"on", "off", "setup", "rotate confirm", "source env", "start", "stop", "restart", "reload", "status tokens"} {
		_, err := c.run(ctx, &slash.Call{SessionID: "session-a", Platform: "chatapp-a", Commands: []string{name}, Argument: argument})
		if argument == "status tokens" {
			if err == nil || !strings.Contains(err.Error(), "only to a client on this computer") {
				t.Errorf("/egress %s in a restricted chat = %v, want the tokens refused", argument, err)
			}
			continue
		}
		if err == nil || err.Error() != "Only /egress status is allowed in this chat." {
			t.Errorf("/egress %s in a restricted chat = %v, want it refused", argument, err)
		}
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(ctx, why)
	for _, argument := range []string{"on", "off", "setup", "rotate", "rotate confirm", "source vault_a", "stop", "restart"} {
		if said, err := command.Run(guarded, &slash.Call{SessionID: "session-a", Platform: "tui", Argument: argument}); err == nil ||
			!strings.HasSuffix(err.Error(), "so it was not run. "+why) {
			t.Errorf("/egress %s from a guarded sender = %q, %v, want the guard", argument, said, err)
		}
	}
	for _, argument := range []string{"on", "off", "setup", "rotate confirm", "source env", "stop", "restart"} {
		if grant := command.Rule(argument).Grant; grant != server.CanLower {
			t.Errorf("/egress %s asks a client for %q, want %s", argument, grant, server.CanLower)
		}
	}
	for _, verb := range []string{"status", "start", "reload"} {
		if grant := command.Rule(verb).Grant; grant != "" {
			t.Errorf("/egress %s asks a client for %q, but it lowers nothing", verb, grant)
		}
	}
}

// TestATurnIsWordedLineByLine verifies that what a turn said reaches the chat in order with its outcome, and that a failed turn is an
// error carrying the same lines.
func TestATurnIsWordedLineByLine(t *testing.T) {
	lines := []*egressv1.TurnLine{{Text: "Find your provider keys", Tone: egressv1.Tone_TONE_STEP},
		{Text: "Found 2 secrets in Vault A.", Tone: egressv1.Tone_TONE_DETAIL}, {Text: "Keys stay inside.", Tone: egressv1.Tone_TONE_WARN}}
	said, err := turned(ironserver.Turned{Lines: lines, Done: &egressv1.TurnDone{Ok: true, Note: "Hide is On."}})
	if err != nil || said != "Find your provider keys:\n  Found 2 secrets in Vault A.\n  Warning: Keys stay inside.\nHide is On." {
		t.Errorf("turned(ok) = %q, %v", said, err)
	}
	if said, err := turned(ironserver.Turned{Lines: lines, Done: &egressv1.TurnDone{Note: "No supported provider API keys are configured."}}); err == nil ||
		said != "" || !strings.HasSuffix(err.Error(), "No supported provider API keys are configured.") || !strings.HasPrefix(err.Error(), "Find your") {
		t.Errorf("turned(failed) = %q, %v, want an error with every line", said, err)
	}
}

// proxied returns RunnerService over the key proxy, wired the same way the plugin does it, and /egress over the same proxy. It also returns
// the default profile's settings in a fresh settings folder, and the folder where the proxy keeps its files.
func proxied(t *testing.T) (runnerv1connect.RunnerServiceClient, commands, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := terminal.New(cfg, hooks.New(cfg))
	programs, sources := packages.New(cfg), secrets.New(cfg)
	ironconfig.Register(cfg, &sources.Registry)
	egress := ironterminal.Register(&host.Registry, &profile.Registry{}, cfg, &programs.Registry, &sources.Registry)
	srv := server.New(cfg)
	verbs := ironserver.Register(&srv.Registry, cfg, egress, &sources.Registry)
	services := runner.New(cfg, nil, &sessions.Registry{}, nil)
	ironrunner.Register(&services.Registry, cfg, egress, verbs)
	runnerserver.Register(srv, cfg, services)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		services.Close()
		host.Close()
		cfg.Close()
	})
	folder := egress.Dir(cfg.In(profile.Default))
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	return runnerv1connect.NewRunnerServiceClient(client.InProcess(srv.Services, client.NewIdentity(profile.Default))),
		commands{config: cfg, verbs: verbs, services: &services.Registry}, cfg.In(profile.Default), folder
}

// TestStoppingAndRestartingTheProxyAnswerARepeatOnce verifies that stopping or restarting the key proxy through RunnerService.Control again
// with the same request ID gets the first answer without touching the proxy again. The test tells by the process file that a proxy left
// behind. Another request ID acts again, and so does a missing request ID. A restart with Hide off answers with the refusal and the hint
// from the start checks.
func TestStoppingAndRestartingTheProxyAnswerARepeatOnce(t *testing.T) {
	services, _, _, folder := proxied(t)
	stale := filepath.Join(folder, "iron-proxy.pid")
	// left writes the process file of a proxy that is gone, with a process ID no process can have on any system icebath runs on.
	left := func() {
		t.Helper()
		if err := os.WriteFile(stale, []byte("2147483646"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// forgotten reports whether a request took the process file away.
	forgotten := func() bool {
		_, err := os.Stat(stale)
		return os.IsNotExist(err)
	}
	for verb, want := range map[string]*runnerv1.ControlResponse{
		runner.VerbDown:    {Done: "The key proxy is not running."},
		runner.VerbRestart: {Refusal: "The key proxy did not start. Hide is off. Run /egress on first."},
	} {
		send := func(id string) (*runnerv1.ControlResponse, error) {
			return services.Control(t.Context(), &runnerv1.ControlRequest{Name: ironconfig.Service, Unit: ironconfig.Unit, Verb: verb, RequestId: id})
		}
		left()
		first, err := send("request-a")
		if err != nil || !forgotten() {
			t.Fatalf("%s: the first request = %v, %v, want the stale process file removed", verb, first, err)
		}
		if !proto.Equal(first, want) {
			t.Errorf("%s = %v, want %v", verb, first, want)
		}
		left()
		again, err := send("request-a")
		if err != nil || !proto.Equal(first, again) {
			t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", verb, again, err, first)
		}
		if forgotten() {
			t.Errorf("%s: the request sent again with its request ID touched the proxy again", verb)
		}
		for _, id := range []string{"request-b", ""} {
			left()
			if _, err := send(id); err != nil || !forgotten() {
				t.Errorf("%s: the request with request ID %q = %v, want it run again and the stale process file removed", verb, id, err)
			}
		}
	}
}

// TestEgressControlsTheProxyThroughItsService verifies that /egress start and restart return the refusal from the start checks as an error,
// and that /egress stop says when nothing runs. These commands use the same service as RunnerService.Control.
func TestEgressControlsTheProxyThroughItsService(t *testing.T) {
	_, c, cfg, _ := proxied(t)
	const refused = "The key proxy did not start. Hide is off. Run /egress on first."
	for _, verb := range []string{"start", "restart"} {
		if said, err := c.run(t.Context(), &slash.Call{Config: cfg, Argument: verb}); err == nil || said != "" || err.Error() != refused {
			t.Errorf("/egress %s with Hide off = %q, %v, want the refusal", verb, said, err)
		}
	}
	if said, err := c.run(t.Context(), &slash.Call{Config: cfg, Argument: "stop"}); err != nil || said != "The key proxy is not running." {
		t.Errorf("/egress stop with no proxy = %q, %v", said, err)
	}
}

// standIn starts a process that goes by the name of the key proxy and runs until it is ended, and returns its process ID and what ends it.
func standIn(t *testing.T) (int, func()) {
	t.Helper()
	cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"iron-proxy", "-c", "read line"}}
	// The process waits for a line on its input, which ends when the pipe closes.
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		cmd.Wait()
	}()
	end := func() {
		input.Close()
		<-ended
	}
	t.Cleanup(end)
	return cmd.Process.Pid, end
}

// TestTheServiceFollowsAProxyAnotherProcessRuns verifies that a profile's key proxy is a unit in its service while Hide is on or while it
// still runs, that a proxy another icebath process started shows once its process file is there, with its port, its process and the verbs
// it takes, and that it goes when it is stopped and also when it ends without telling anybody.
func TestTheServiceFollowsAProxyAnotherProcessRuns(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("the name a process goes by is read from /proc here")
	}
	services, c, cfg, folder := proxied(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if err := os.WriteFile(filepath.Join(folder, "proxy.yaml"), fmt.Appendf(nil, "proxy:\n  tunnel_listen: 127.0.0.1:%d\n", port), 0o600); err != nil {
		t.Fatal(err)
	}
	processes := func(pid int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(folder, "iron-proxy.pid"), []byte(strconv.Itoa(pid)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set := func(key string, value any) {
		t.Helper()
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	c.services.Host().Start(ctx)
	stream, err := services.WatchServices(ctx, &runnerv1.ServicesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	// until reads the services until the key proxy's units match want, and returns the single unit, or nil when want expects an empty list.
	until := func(what string, want func(units []*runnerv1.Unit) bool) *runnerv1.Unit {
		t.Helper()
		for {
			answer, err := stream.Receive()
			if err != nil {
				t.Fatalf("the services ended before the key proxy was %s: %v", what, err)
			}
			at := slices.IndexFunc(answer.GetServices(), func(each *runnerv1.Service) bool { return each.GetName() == ironconfig.Service })
			if at < 0 {
				t.Fatalf("the services %v lack the key proxy", answer)
			}
			units := answer.GetServices()[at].GetUnits()
			if !want(units) {
				continue
			}
			if len(units) == 0 {
				return nil
			}
			return units[0]
		}
	}
	none := func(units []*runnerv1.Unit) bool { return len(units) == 0 }
	in := func(state string) func([]*runnerv1.Unit) bool {
		return func(units []*runnerv1.Unit) bool { return len(units) == 1 && units[0].GetState() == state }
	}
	until("no unit while Hide is off", none)
	set(ironconfig.Enabled, true)
	stopped := until("stopped", in(runner.UnitStopped))
	if stopped.GetName() != ironconfig.Unit || stopped.GetProfile() != profile.Default || stopped.GetSaid() != "Not running" ||
		!strings.Contains(stopped.GetUnwell(), "cannot start until the key proxy runs") || !slices.Equal(stopped.GetVerbs(), []string{runner.VerbUp}) {
		t.Errorf("the proxy that is required and not running = %v, want it said that sandboxes cannot start", stopped)
	}
	set(ironconfig.Enforce, false)
	until("stopped and not required", func(units []*runnerv1.Unit) bool { return in(runner.UnitStopped)(units) && units[0].GetUnwell() == "" })

	pid, _ := standIn(t)
	processes(pid)
	running := until("running", in(runner.UnitRunning))
	if int(running.GetPid()) != pid || running.GetSince() == nil || running.GetSaid() != "Running on port "+strconv.Itoa(port) ||
		!slices.Equal(running.GetVerbs(), []string{runner.VerbRestart, runner.VerbDown}) {
		t.Errorf("the running proxy = %v, want its process and its port", running)
	}
	listener.Close()
	set(ironconfig.Enabled, false)
	deaf := until("starting", in(runner.UnitStarting))
	if !strings.Contains(deaf.GetSaid(), "not listening on port "+strconv.Itoa(port)) || !slices.Equal(deaf.GetVerbs(), []string{runner.VerbDown}) {
		t.Errorf("the proxy that does not listen, with Hide off = %v, want it said and only stopping it offered", deaf)
	}
	down, err := services.Control(ctx, &runnerv1.ControlRequest{Name: ironconfig.Service, Unit: ironconfig.Unit, Verb: runner.VerbDown})
	if err != nil || !strings.HasPrefix(down.GetDone(), "Stopped the key proxy.") || down.GetUnit() != nil {
		t.Errorf("stopping the proxy = %v, %v, want it stopped and gone", down, err)
	}
	until("gone once it was stopped", none)

	pid, end := standIn(t)
	processes(pid)
	until("starting again", in(runner.UnitStarting))
	end()
	until("gone although nobody told", none)
}

// TestTheKeyProxyTakesOnlyItsOwnVerbs verifies that a unit the service does not have and a verb the proxy does not take are refused with a
// list of the valid choices, and that only the verbs that leave sandboxes without the proxy lower a protection.
func TestTheKeyProxyTakesOnlyItsOwnVerbs(t *testing.T) {
	services, c, _, _ := proxied(t)
	for _, refused := range []struct {
		unit, verb, says string
		code             connect.Code
	}{{"another", runner.VerbUp, ironconfig.Unit, connect.CodeNotFound}, {ironconfig.Unit, runner.VerbOnce, "up", connect.CodeInvalidArgument}} {
		_, err := services.Control(t.Context(), &runnerv1.ControlRequest{Name: ironconfig.Service, Unit: refused.unit, Verb: refused.verb})
		if connect.CodeOf(err) != refused.code || !strings.Contains(err.Error(), refused.says) {
			t.Errorf("%s of the unit %s = %v, want %v naming %s", refused.verb, refused.unit, err, refused.code, refused.says)
		}
	}
	for verb, lowers := range map[string]bool{runner.VerbUp: false, runner.VerbDown: true, runner.VerbRestart: true} {
		if got := c.services.Host().HoldsUnit(ironconfig.Service, ironconfig.Unit, verb); got != lowers {
			t.Errorf("%s of the key proxy lowers a protection = %v, want %v", verb, got, lowers)
		}
	}
}
