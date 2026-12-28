package runtimes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath-server/v2/internal/hooks/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
)

// Verify that DeleteProfile and MoveProfile remove filtered plugins copies beside external plugins files while preserving the source file.
func TestProfileDeleteAndMoveRemoveExternalFilteredCopies(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	nemorelayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	externalDir := t.TempDir()
	external := filepath.Join(externalDir, "plugins.toml")
	if err := os.WriteFile(external, []byte("[[components]]\nkind = \"guard\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := New(cfg, nil, nil)

	// Delete: capture external plugins path in StopProfile, remove profile dir, then verify DeleteProfile cleans up the external copy.
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.In("work").Set(nemorelayconfig.PluginsFile, external); err != nil {
		t.Fatal(err)
	}
	workCopy, err := Copied(external, "work", []string{"guard"}, bridge.Report{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.StopProfile("work"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cfg.ProfileDir("work")); err != nil {
		t.Fatal(err)
	}
	cfg.Forget("work")
	if err := rt.DeleteProfile("work"); err != nil {
		t.Fatal(err)
	}
	if fsx.Exists(workCopy) {
		t.Fatalf("external filtered copy %s still exists after DeleteProfile", workCopy)
	}
	if !fsx.Exists(external) {
		t.Fatalf("source plugins file %s was removed by DeleteProfile", external)
	}

	// Move: verify MoveProfile removes the old profile's filtered copy beside the renamed profile's plugins file.
	if err := os.MkdirAll(cfg.ProfileDir("team"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.In("team").Set(nemorelayconfig.PluginsFile, external); err != nil {
		t.Fatal(err)
	}
	oldCopy, err := Copied(external, "old", []string{"guard"}, bridge.Report{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.MoveProfile("old", "team"); err != nil {
		t.Fatal(err)
	}
	if fsx.Exists(oldCopy) {
		t.Fatalf("old external filtered copy %s still exists after MoveProfile", oldCopy)
	}
	if !fsx.Exists(external) {
		t.Fatalf("source plugins file %s was removed by MoveProfile", external)
	}
}

// Verify that while NeMo Relay is off the phase and the plugins say that it is off, that before a runtime runs the plugins say they
// activate when it starts, and that a running runtime says its plugin activation.
func TestThePhaseAndThePluginsSayWhenNeMoRelayIsOff(t *testing.T) {
	stopped := Standing{Phase: Stopped}
	if said := PhaseSaid(false, Stopped); said != "Off" {
		t.Errorf("PhaseSaid(off) = %q, want Off", said)
	}
	if said := PhaseSaid(false, Installing); said != "Installing" {
		t.Errorf("PhaseSaid(off, installing) = %q, want the installation that turns it on shown", said)
	}
	if said := PluginsSaid(false, stopped); said != "NeMo Relay is off for this profile, so no plugin runs." {
		t.Errorf("PluginsSaid(off) = %q, want no plugin running", said)
	}
	if said := PhaseSaid(true, Stopped); said != "Starts with the next message" {
		t.Errorf("PhaseSaid(on, stopped) = %q, want it to start with the next message", said)
	}
	if said := PluginsSaid(true, stopped); said != "Plugins activate when the runtime starts." {
		t.Errorf("PluginsSaid(on, stopped) = %q, want them activated at the start", said)
	}
	running := Standing{Phase: Running, Plugins: bridge.Activated{State: bridge.Disabled}}
	if said := PluginsSaid(true, running); said != Plugged(running.Plugins) {
		t.Errorf("PluginsSaid(on, running) = %q, want %q", said, Plugged(running.Plugins))
	}
}

// Verify that taking a plugin out of the disabled list also takes its other names out and reports it once, and that the other plugins and a
// name added by the same change stay.
func TestDisableLetsAPluginRunUnderEveryName(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	nemorelayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	rt := New(cfg, nil, nil)
	rt.Host("default").activated.Report.Dynamic = []bridge.Dynamic{{ID: "acme-redactor", Manifest: "acme/redactor.toml"}}
	profile := cfg.In("default")
	for _, each := range []struct {
		before, value, after []string
		said                 string
	}{
		{[]string{"acme-redactor", "acme/redactor.toml", "guard"}, []string{"acme/redactor.toml", "guard"}, []string{"guard"},
			Kept("acme-redactor", false)},
		{[]string{"acme-redactor", "acme/redactor.toml", "guard"}, []string{"guard"}, []string{"guard"}, Kept("acme-redactor", false)},
		{[]string{"acme-redactor"}, []string{"acme/redactor.toml"}, []string{"acme/redactor.toml"},
			Kept("acme/redactor.toml", true)},
		{[]string{"guard"}, []string{" tracer ", "guard", "", "guard"}, []string{"guard", "tracer"}, Kept("tracer", true)},
	} {
		if err := profile.Set(nemorelayconfig.Off, each.before); err != nil {
			t.Fatal(err)
		}
		said, err := rt.Disable(profile, each.value)
		if err != nil || said != each.said {
			t.Errorf("Disable(%v) over %v = %q, %v, want %q", each.value, each.before, said, err, each.said)
		}
		if listed := profile.GetStringSlice(nemorelayconfig.Off); !slices.Equal(listed, each.after) {
			t.Errorf("disabled plugins after %v over %v = %v, want %v", each.value, each.before, listed, each.after)
		}
	}
}

// Verify that no runtime starts while the Python environment is replaced, by one run or several, and that every runtime may start again,
// also one that was broken before, once the last run is over.
func TestNoRuntimeStartsWhileItIsReplaced(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	nemorelayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	rt := New(cfg, nil, nil)
	t.Cleanup(func() { rt.Close(context.Background()) })
	host := rt.Host("default")
	host.phased(Broken, "The runtime is broken.")
	first, second := rt.Pause(t.Context()), rt.Pause(t.Context())
	if !rt.held() || host.Standing().Phase != Stopped {
		t.Fatalf("while the environment is replaced: held = %v, phase = %s, want the runtime stopped and held", rt.held(), host.Standing().Phase)
	}
	first()
	if !rt.held() {
		t.Error("the runtimes may start although another run still replaces their environment")
	}
	second()
	if standing := host.Standing(); rt.held() || standing.Phase != Stopped || standing.Why != "" {
		t.Errorf("after the environment was replaced: held = %v, standing = %+v, want the runtime free to start", rt.held(), standing)
	}
}

// Verify that an installation for a profile that turns NeMo Relay on shows its steps in the standing, that the phase before it comes back
// when it fails, and that one of two overlapping installations that ends later leaves the phase of a runtime that started meanwhile.
func TestAnInstallationShowsItsStepsAndLeavesALaterPhase(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	nemorelayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	rt := New(cfg, nil, nil)
	t.Cleanup(func() { rt.Close(context.Background()) })
	host := rt.Host("default")
	shows := func(after string, want Phase, reason string) {
		t.Helper()
		if phase, why, _, _ := rt.Phased("default"); phase != want || why != reason {
			t.Errorf("after %s: phase = %s (%q), want %s (%q)", after, phase, why, want, reason)
		}
	}
	host.phased(Broken, "The runtime is broken.")
	host.provisioning()
	shows("an installation began", Installing, "")
	host.installing("Downloading.")
	shows("a step", Installing, "Downloading.")
	host.provisioned(errors.New("The download failed."))
	shows("the installation failed", Broken, "The runtime is broken.")

	host.provisioning()
	host.installing("Downloading.")
	host.provisioning()
	shows("a second installation joined", Installing, "Downloading.")
	host.provisioned(nil)
	shows("the first installation ended", Installing, "Downloading.")
	host.phased(Running, "")
	host.provisioned(nil)
	shows("the second installation ended while the runtime runs", Running, "")

	host.phased(Broken, "The runtime is broken.")
	host.provisioning()
	host.provisioned(nil)
	shows("an installation succeeded", Stopped, "")
}
