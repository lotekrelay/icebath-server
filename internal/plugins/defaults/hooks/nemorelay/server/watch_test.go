package server

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath-server/v2/internal/hooks/config"
	launchconfig "github.com/lotekrelay/icebath-server/v2/internal/launch/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	nemorelayv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
	statusv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/status/v1"
)

// relayed hosts a NemoRelayService over a settings folder of the test's own, with runtimes that have no package manager and no process
// host, and returns its in-process client, its settings and its runtimes.
func relayed(t *testing.T) (nemorelayv1connect.NemoRelayServiceClient, *config.Config, *runtimes.Runtimes) {
	t.Helper()
	srv, cfg, rt := composed(t)
	return nemorelayv1connect.NewNemoRelayServiceClient(client.InProcess(srv.Services, client.NewIdentity("default"))), cfg, rt
}

// composed returns a server with the NeMo Relay service registered, and the service's settings and runtimes, for a test that registers more
// services in the same server.
func composed(t *testing.T) (*server.Server, *config.Config, *runtimes.Runtimes) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"ICEBATH_NEMO_RELAY_PLUGINS_TOML", "ICEBATH_SAFE_MODE"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	nemorelayconfig.Register(cfg)
	launchconfig.Register(cfg)
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	rt := runtimes.New(cfg, &packages.Registry{}, &terminal.Registry{})
	t.Cleanup(func() { rt.Close(context.Background()) })
	Register(&srv.Registry, cfg, rt)
	return srv, cfg, rt
}

// TestWatchSendsOneStandingPerChange verifies that NemoRelayService.Watch sends the standing at once, then exactly one standing for each
// change (a nemo_relay setting, a runtime phase, a dynamic plugin kept out by its ID and let run again), and nothing while nothing changes.
func TestWatchSendsOneStandingPerChange(t *testing.T) {
	relay, cfg, rt := relayed(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stream, err := relay.Watch(ctx, &nemorelayv1.ProfileRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Watch error = %v", err)
	}
	defer stream.Close()
	got := make(chan *nemorelayv1.Standing, 8)
	go func() {
		defer close(got)
		for {
			answer, err := stream.Receive()
			if err != nil {
				return
			}
			got <- answer.GetStanding()
		}
	}()
	next := func(after string) *nemorelayv1.Standing {
		t.Helper()
		select {
		case standing, ok := <-got:
			if !ok {
				t.Fatalf("the watch ended before the standing after %s arrived", after)
			}
			return standing
		case <-time.After(10 * time.Second):
			t.Fatalf("no standing arrived after %s", after)
		}
		return nil
	}

	first := next("the watch opened")
	if first.GetOn() || first.GetPhase() != string(runtimes.Stopped) || first.GetHeadline() != "Off" ||
		first.GetMark() != statusv1.Mark_MARK_OFF || first.GetWarning() == "" || first.GetConfirm() == "" {
		t.Fatalf("first standing = %v, want NeMo Relay off with its words", first)
	}

	if err := cfg.In("default").Set(nemorelayconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	on := next("turning NeMo Relay on")
	if !on.GetOn() || on.GetHeadline() != "On, starts with the next message" || on.GetMark() != statusv1.Mark_MARK_UNSPECIFIED ||
		on.GetConfirm() == first.GetConfirm() {
		t.Fatalf("standing after turning NeMo Relay on = %v, want it on and stopped until the next message", on)
	}

	rt.Host("default").Stop(ctx, "Stopped by the test.")
	stopped := next("the runtime phase moved")
	if stopped.GetWhy() != "Stopped by the test." || !stopped.GetOn() {
		t.Fatalf("standing after the runtime stopped = %v, want the reason it stopped", stopped)
	}

	// change writes the disabled list through the setting's guard, like ConfigService.Set, and returns what the guard says.
	change := func(names ...any) string {
		t.Helper()
		said := ""
		if err := cfg.In("default").Noting(func(note string) { said = note }).Change(nemorelayconfig.Off, names); err != nil {
			t.Fatalf("changing the disabled plugins to %v = %v", names, err)
		}
		return said
	}
	if said := change("acme-redactor"); said != runtimes.Kept("acme-redactor", true) {
		t.Fatalf("disabling a plugin says %q, want that it is disabled", said)
	}
	if listed := cfg.In("default").GetStringSlice(nemorelayconfig.Off); !slices.Equal(listed, []string{"acme-redactor"}) {
		t.Fatalf("disabled plugins = %v, want the dynamic plugin ID", listed)
	}
	out := next("a dynamic plugin was kept out")
	if !keeps(out, "acme-redactor") {
		t.Fatalf("standing after a plugin was kept out = %v, want the dynamic plugin listed as disabled", out)
	}

	if said := change([]any{}...); said != runtimes.Kept("acme-redactor", false) {
		t.Fatalf("letting a plugin run says %q, want that it is enabled", said)
	}
	back := next("the dynamic plugin was let run again")
	if len(back.GetPlugins()) != 0 {
		t.Fatalf("standing after the plugin was let run = %v, want an empty plugin list", back)
	}

	select {
	case standing := <-got:
		t.Fatalf("a standing arrived while nothing changed: %v", standing)
	case <-time.After(3 * settle):
	}
}

// keeps reports whether standing lists the plugin named name as disabled for the profile.
func keeps(standing *nemorelayv1.Standing, name string) bool {
	for _, plugin := range standing.GetPlugins() {
		if plugin.GetName() == name {
			return plugin.GetKeptOff() && plugin.GetState() == bridge.HeldKeptOff && plugin.GetSaid() != "" &&
				slices.Equal(plugin.GetKeptBy(), []string{name})
		}
	}
	return false
}

// switched turns NeMo Relay on or off through NemoRelayService.Switch and returns every event of the stream.
func switched(t *testing.T, relay nemorelayv1connect.NemoRelayServiceClient, on bool) []*nemorelayv1.SwitchEvent {
	t.Helper()
	stream, err := relay.Switch(t.Context(), &nemorelayv1.SwitchRequest{Profile: "default", On: on})
	if err != nil {
		t.Fatalf("Switch(on = %v) error = %v", on, err)
	}
	defer stream.Close()
	var events []*nemorelayv1.SwitchEvent
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Switch(on = %v) ended with %v after %v", on, err, events)
		}
		events = append(events, event)
	}
	if len(events) == 0 || !events[len(events)-1].GetDone() || events[len(events)-1].GetStanding() == nil {
		t.Fatalf("Switch(on = %v) sent %v, want a last event with done and the standing", on, events)
	}
	for _, event := range events[:len(events)-1] {
		if event.GetDone() || event.GetLine() == "" || event.GetStanding() != nil {
			t.Fatalf("Switch(on = %v) sent the step %v, want a line alone", on, event)
		}
	}
	return events
}

// TestSwitchStreamsEachStepAndTheOutcome verifies that NemoRelayService.Switch sends each step as a line of its own, and ends with the last
// step on success or what went wrong, each time with the standing. Turning NeMo Relay on fails after its first step, because the test's
// runtimes have no package manager, and leaves it off.
func TestSwitchStreamsEachStepAndTheOutcome(t *testing.T) {
	relay, cfg, _ := relayed(t)
	on := switched(t, relay, true)
	end := on[len(on)-1]
	if len(on) != 2 || on[0].GetLine() != runtimes.Warning || end.GetOk() || !strings.Contains(end.GetLine(), "package manager") {
		t.Fatalf("turning NeMo Relay on sent %v, want the warning and then why the installation failed", on)
	}
	if standing := end.GetStanding(); standing.GetOn() || standing.GetPhase() != string(runtimes.Stopped) ||
		cfg.In("default").GetBool(nemorelayconfig.Enabled) {
		t.Fatalf("standing after a failed installation = %v, want NeMo Relay off and stopped", standing)
	}
	if err := cfg.In("default").Set(nemorelayconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	off := switched(t, relay, false)
	end = off[len(off)-1]
	if len(off) != 2 || off[0].GetLine() != runtimes.SwitchedOff || !end.GetOk() || end.GetLine() != runtimes.SwitchedOff {
		t.Fatalf("turning NeMo Relay off sent %v, want that it is off as the step and the outcome", off)
	}
	if end.GetStanding().GetOn() || cfg.In("default").GetBool(nemorelayconfig.Enabled) {
		t.Fatalf("standing after turning NeMo Relay off = %v, want it off", end.GetStanding())
	}
}

// TestASettingsWriteAndSwitchLeaveTheSameStanding verifies that a write to nemo_relay.enabled through its guard, like ConfigService.Set,
// moves the standing as often as Switch, says the same outcome and leaves the same standing, for an installation that fails and for turning
// NeMo Relay off.
func TestASettingsWriteAndSwitchLeaveTheSameStanding(t *testing.T) {
	relay, cfg, rt := relayed(t)
	profile := cfg.In("default")
	// moves runs do and returns how often the runtime's standing moved.
	moves := func(do func()) int32 {
		var moved atomic.Int32
		defer rt.Listen(func(string) { moved.Add(1) })()
		do()
		return moved.Load()
	}
	for _, on := range []bool{true, false} {
		before := func() {
			t.Helper()
			if err := profile.Set(nemorelayconfig.Enabled, !on); err != nil {
				t.Fatal(err)
			}
			rt.Host("default").Stop(t.Context(), "Stopped by the test.")
		}
		before()
		var end *nemorelayv1.SwitchEvent
		streamed := moves(func() {
			events := switched(t, relay, on)
			end = events[len(events)-1]
		})
		before()
		said := ""
		var failed error
		written := moves(func() { failed = profile.Noting(func(note string) { said = note }).Change(nemorelayconfig.Enabled, on) })
		if failed != nil {
			said = failed.Error()
		}
		if end.GetOk() != (failed == nil) || said != end.GetLine() {
			t.Errorf("writing nemo_relay.enabled = %v says %q (%v), want the outcome of Switch, %v", on, said, failed, end)
		}
		if streamed != written {
			t.Errorf("writing nemo_relay.enabled = %v moved the standing %v times, want %v as Switch does", on, written, streamed)
		}
		answer, err := relay.Status(t.Context(), &nemorelayv1.ProfileRequest{Profile: "default"})
		if err != nil {
			t.Fatal(err)
		}
		// Only the time of the last phase differs between the two.
		left, want := answer.GetStanding(), end.GetStanding()
		left.Since, want.Since = nil, nil
		if !proto.Equal(left, want) {
			t.Errorf("standing after writing nemo_relay.enabled = %v is %v, want the one Switch leaves, %v", on, left, want)
		}
	}
}

// TestPluginsMatchTheDisabledListByName verifies that a dynamic plugin counts as disabled when the profile's disabled list names its ID,
// which Plugin.name carries, and not when the list names only the kind it implements.
func TestPluginsMatchTheDisabledListByName(t *testing.T) {
	dynamic := bridge.Held{Name: "acme-redactor", Kind: "redactor", Dynamic: true, State: bridge.HeldLoaded}
	byKind := Plugins([]bridge.Held{dynamic}, []string{"redactor"})
	if len(byKind) != 1 || byKind[0].GetKeptOff() || byKind[0].GetTitle() != "acme-redactor (redactor)" {
		t.Fatalf("Plugins with the kind disabled = %v, want the dynamic plugin running and titled with its kind", byKind)
	}
	dynamic.State = bridge.HeldKeptOff
	byName := Plugins([]bridge.Held{dynamic}, []string{"acme-redactor"})
	if len(byName) != 1 || !byName[0].GetKeptOff() || byName[0].GetName() != "acme-redactor" {
		t.Fatalf("Plugins with the ID disabled = %v, want the dynamic plugin disabled under its ID", byName)
	}
	listed := Plugins(nil, []string{"acme-redactor", "guard"})
	if len(listed) != 2 || !listed[0].GetKeptOff() || !listed[1].GetKeptOff() {
		t.Fatalf("Plugins before a runtime resolved any = %v, want each disabled plugin listed", listed)
	}
}

// TestKeepLetsADynamicPluginRunUnderEveryName verifies that letting a dynamic plugin run takes its other names off the disabled list too,
// so a plugin a person disabled by its manifest reference runs again when a client names it by its ID.
func TestKeepLetsADynamicPluginRunUnderEveryName(t *testing.T) {
	_, cfg, _ := relayed(t)
	profile := cfg.In("default")
	if err := profile.Set(nemorelayconfig.Off, []string{"acme/redactor.toml", "guard"}); err != nil {
		t.Fatal(err)
	}
	if err := runtimes.Keep(profile, "acme-redactor", false, "acme/redactor.toml"); err != nil {
		t.Fatal(err)
	}
	if listed := profile.GetStringSlice(nemorelayconfig.Off); !slices.Equal(listed, []string{"guard"}) {
		t.Fatalf("disabled plugins after letting the dynamic plugin run = %v, want only the other plugin", listed)
	}
	if err := runtimes.Keep(profile, "acme-redactor", true, "acme/redactor.toml"); err != nil {
		t.Fatal(err)
	}
	if listed := profile.GetStringSlice(nemorelayconfig.Off); !slices.Equal(listed, []string{"acme-redactor", "guard"}) {
		t.Fatalf("disabled plugins after keeping the dynamic plugin out = %v, want its ID added", listed)
	}
}
