package slash

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/status"
	"github.com/lotekrelay/icebath-server/v2/internal/surface"
)

// refusing offers a delivery target that refuses every delivery for good.
type refusing struct{}

func (refusing) Sources() []runner.Source { return nil }

func (refusing) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: "inbox", Title: "Inbox", Rest: "name",
		Deliver: func(context.Context, *config.Config, string, runner.Delivery) error {
			return runner.Permanent(errors.New("No such inbox."))
		}}}
}

// chores is a service with one stopped job in every profile, which any caller may resume.
type chores struct{ did []string }

func (*chores) Sources() []runner.Source { return nil }

func (*chores) Service() runner.Service { return runner.Service{Name: "chores", Title: "Chores"} }

func (*chores) Start(ctx context.Context, _ *runner.Runner) error {
	<-ctx.Done()
	return nil
}

func (c *chores) Tasks(cfg *config.Config) []runner.Task {
	return []runner.Task{{ID: "job-1", Kind: "sweep", Title: "floor of " + cfg.Profile(), State: runner.TaskStopped, Resumable: true,
		Removable: true, Deletes: "its dust"}}
}

func (c *chores) Task(cfg *config.Config, id string) (runner.Task, error) {
	if id != "job-1" {
		return runner.Task{}, connect.NewError(connect.CodeNotFound, "No such chore.")
	}
	return c.Tasks(cfg)[0], nil
}

func (*chores) AgentReads() bool { return false }

func (*chores) HoldsTask(runner.TaskAction) bool { return false }

func (c *chores) StopTask(cfg *config.Config, _ string) (string, error) {
	c.did = append(c.did, "stop "+cfg.Profile())
	return "Stopped.", nil
}

func (c *chores) ResumeTask(cfg *config.Config, id string) (runner.Task, error) {
	c.did = append(c.did, "resume "+cfg.Profile())
	return c.Task(cfg, id)
}

func (c *chores) RemoveTask(_ context.Context, cfg *config.Config, _ string) (string, error) {
	c.did = append(c.did, "remove "+cfg.Profile())
	return "Removed.", nil
}

func (*chores) FollowTasks(ctx context.Context, _ *config.Config, moved func()) {
	moved()
	<-ctx.Done()
}

// TestRunsKeepsAChatToItsProfileAndItsAdmins verifies that a chat sender limited to some commands reads the jobs and is refused every /runs
// verb that changes something, that no chat sender reads or changes another profile with "@profile", that a chat sender with every command
// acts on the chat's own profile, and that an icebath client keeps "@profile".
func TestRunsKeepsAChatToItsProfileAndItsAdmins(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	t.Cleanup(func() { root.Close() })
	kept := &chores{}
	rn := runner.New(root, nil, &sessions.Registry{}, nil)
	rn.Register(kept)
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(root.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := root.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rn.Close() })
	host := slash.New()
	Viewing(host, rn, quiet{})
	cfg := root.In(profile.Default)
	commands := host.Commands(cfg)
	at := slices.IndexFunc(commands, func(each slash.Command) bool { return each.Name == "runs" })
	if at < 0 {
		t.Fatal("/runs is not registered")
	}
	runs := func(platform string, allowed []string, argument string) (string, error) {
		return commands[at].Run(t.Context(), &slash.Call{Config: cfg, Argument: argument, Platform: platform, Commands: allowed})
	}
	limited := []string{"runs"}
	for _, verb := range []string{"stop", "cancel", "pause", "resume", "remove", "resend", "drop", "revive"} {
		if _, err := runs("telegram", limited, verb+" job-1"); err == nil || err.Error() != "Only command admins can run /runs "+verb+" here." {
			t.Errorf("/runs %s of a limited chat sender = %v, want it kept to command admins", verb, err)
		}
	}
	for _, allowed := range [][]string{nil, limited} {
		said, err := runs("telegram", allowed, "jobs")
		if err != nil || !strings.Contains(said, "floor of default") || !strings.Contains(said, "/runs remove job-1 deletes its dust.") {
			t.Errorf("/runs jobs from a chat = %q, %v, want the job of its profile and what removing it deletes", said, err)
		}
		for _, argument := range []string{"@work", "@work jobs", "@work deliveries", "@work pause job-1", "@work resume job-1", "@work remove job-1"} {
			if said, err := runs("telegram", allowed, argument); err == nil || !strings.Contains(err.Error(), "only the chat's own profile, default") {
				t.Errorf("/runs %s from a chat = %q, %v, want it kept to the chat's profile", argument, said, err)
			}
		}
	}
	if len(kept.did) != 0 {
		t.Fatalf("the refused verbs did %v", kept.did)
	}
	if _, err := runs("telegram", nil, "@default resume job-1"); err != nil {
		t.Errorf("/runs resume of a chat's own job = %v, want it done", err)
	}
	if said, err := runs(surface.Web, nil, "@work jobs"); err != nil || !strings.Contains(said, "floor of work") {
		t.Errorf("/runs @work jobs from an icebath client = %q, %v, want the job of work", said, err)
	}
	if _, err := runs(surface.Web, nil, "@work remove job-1"); err != nil {
		t.Errorf("/runs @work remove from an icebath client = %v, want it done", err)
	}
	if want := []string{"resume default", "remove work"}; !slices.Equal(kept.did, want) {
		t.Errorf("/runs did %v, want %v", kept.did, want)
	}
}

// quiet reports no status.
type quiet struct{}

func (quiet) Sections(context.Context, status.Ask) []status.Section { return nil }

// TestRunsStopsRunsAndResendsAndDropsDeliveries verifies that /runs refuses to stop a run that is not active, lists the deliveries that
// wait or failed with the verb each one takes, sends a failed one again and refuses to drop it, says when no destination is gone, and
// answers an unknown verb with its usage.
func TestRunsStopsRunsAndResendsAndDropsDeliveries(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	t.Cleanup(func() { root.Close() })
	rn := runner.New(root, nil, &sessions.Registry{}, nil)
	rn.Register(refusing{})
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root.ProfileDir(profile.Default), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rn.Close() })
	cfg := root.In(profile.Default)
	host := slash.New()
	Viewing(host, rn, quiet{})
	var command slash.Command
	for _, each := range host.Commands(cfg) {
		if each.Name == "runs" {
			command = each
		}
	}
	if command.Run == nil {
		t.Fatal("/runs is not registered")
	}
	runs := func(argument string) (string, error) {
		return command.Run(t.Context(), &slash.Call{Config: cfg, Argument: argument})
	}
	if _, err := runs("stop nothing"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("/runs stop of a run that is not active = %v, want NotFound", err)
	}
	if said, err := runs("deliveries"); err != nil || said != "No delivery waits, failed or may not have arrived." {
		t.Errorf("/runs deliveries with none = %q, %v", said, err)
	}
	settled := make(chan []runner.Sending, 1)
	rn.Send(nil, cfg, "inbox:team", runner.Delivery{Title: "Digest", Text: "The news.", Source: "test"},
		func(sent []runner.Sending) { settled <- sent })
	var failed runner.Sending
	select {
	case sent := <-settled:
		if len(sent) != 1 {
			t.Fatalf("Send settled %d deliveries, want 1", len(sent))
		}
		failed = sent[0]
	case <-time.After(30 * time.Second):
		t.Fatal("the delivery did not settle")
	}
	if failed.State != runner.DeliveryFailed {
		t.Fatalf("the refused delivery settled as %+v, want it failed", failed)
	}
	said, err := runs("deliveries")
	if err != nil || !strings.Contains(said, failed.ID+": Digest to Inbox team, failed after 1 try. No such inbox.") ||
		!strings.Contains(said, "Send it again with /runs resend "+failed.ID+".") {
		t.Errorf("/runs deliveries = %q, %v, want the failed delivery with its resend verb", said, err)
	}
	if _, err := runs("drop " + failed.ID); err == nil {
		t.Error("/runs drop accepted a failed delivery, which only waits for resend")
	}
	if said, err := runs("resend " + failed.ID); err != nil || !strings.HasPrefix(said, "Delivery will retry") {
		t.Errorf("/runs resend of the failed delivery = %q, %v, want it queued again", said, err)
	}
	if said, err := runs("gone"); err != nil || said != "No delivery destination is marked gone." {
		t.Errorf("/runs gone with none = %q, %v", said, err)
	}
	if said, err := runs("frobnicate"); err != nil || !strings.Contains(said, "Unknown /runs command: frobnicate.") {
		t.Errorf("/runs frobnicate = %q, %v, want the usage and the unknown verb", said, err)
	}
	if said, err := runs("help"); err != nil || !strings.HasPrefix(said, "Usage: /runs ") {
		t.Errorf("/runs help = %q, %v, want the usage", said, err)
	}
}
