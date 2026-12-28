package slash

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	gatewayserver "github.com/lotekrelay/icebath-server/v2/internal/gateway/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
)

// TestInstallHeldLikeEveryExtensionInstall verifies that /chatapps install, which installs and turns on an extension, refuses a
// caller that may not lower a protection, a chat app, a chat sender whose command runs in a local session and a connection whose ticket
// does not carry CanLower, as /extensions install and ChatAppsService.Install refuse them, before anything is installed.
func TestInstallHeldLikeEveryExtensionInstall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// No chat app setup is given, so a call that gets as far as installing fails the test. The rule is the command's, so the command
	// is run as the registry gives it.
	registry := slash.New()
	Register(registry, nil, nil)
	command, _, ok := registry.Command(cfg, "/chatapps")
	if !ok {
		t.Fatal("/chatapps is not registered")
	}
	answer := func(ctx context.Context, platform string) (said string, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("went on to install: %v", recovered)
			}
		}()
		return command.Run(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: "install telegram"})
	}
	const unproven = "icebath cannot verify that you started this client."
	cases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"an unverified client", tools.WithGuard(context.Background(), unproven), unproven},
		{"a chat sender's command in a local session", tools.WithAuthor(context.Background(), tools.Author{ID: "u1", Name: "Ann"}),
			"so it runs only from an icebath client."},
	}
	for _, tc := range cases {
		said, err := answer(tc.ctx, "tui")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("/chatapps install from %s = %q, %v, want it refused with %q", tc.name, said, err, tc.want)
		}
	}
	if said, err := answer(context.Background(), "telegram"); err == nil ||
		!strings.Contains(err.Error(), "so it runs only from an icebath client.") {
		t.Errorf("/chatapps install from a chat app = %q, %v, want it refused", said, err)
	}
	// A connection whose ticket does not carry CanLower installs nothing, as ChatAppsService.Install refuses it.
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		said, err := answer(ctx, "tui")
		if err == nil || !strings.Contains(err.Error(), "does not carry the grant "+server.CanLower) {
			t.Errorf("/chatapps install through a ticket without CanLower = %q, %v, want it refused", said, err)
		}
	})
}

// TestChatSendersCannotTurnOnTurnOffOrFixChatApps verifies that /chatapps on, off and fix, which let people in a chat app message the
// agent, stop it replying there, or write a setting and install a program, are refused to a chat sender, to a chat sender's command
// that runs in a local session and to a client icebath cannot verify, before the chat app verbs are reached, as Turn and Fix are held
// to callers that may lower a protection.
func TestChatSendersCannotTurnOnTurnOffOrFixChatApps(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// The verbs have no gateway, so a call that gets past the sender's check fails the test.
	c := commands{verbs: &gatewayserver.Verbs{}}
	answer := func(ctx context.Context, platform, argument string) (said string, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("went on to act: %v", recovered)
			}
		}()
		return c.answer(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: argument})
	}
	const unproven = "icebath cannot verify that you started this client."
	cases := []struct {
		name, platform string
		ctx            context.Context
		want           string
	}{
		{"a chat sender", "telegram", context.Background(), "not from a chat app"},
		{"a chat sender's command in a local session", "tui", tools.WithAuthor(context.Background(), tools.Author{ID: "u1", Name: "Ann"}),
			"not from a chat app"},
		{"an unverified client", "tui", tools.WithGuard(context.Background(), unproven), unproven},
	}
	for _, tc := range cases {
		for _, argument := range []string{"on telegram", "off telegram confirm", "fix telegram", "fix telegram confirm"} {
			said, err := answer(tc.ctx, tc.platform, argument)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("/chatapps %s from %s = %q, %v, want it refused with %q", argument, tc.name, said, err, tc.want)
			}
		}
	}
}

// TestSetupMaterialIsKeptFromChatApps verifies that /chatapps setup is refused to a chat app and to a chat sender's command that runs in a
// local session, before any material is made. Its answer can show the address the server takes webhooks at, and it can save files on the
// server's computer.
func TestSetupMaterialIsKeptFromChatApps(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	registry := slash.New()
	// No chat app setup is given, so a call that gets as far as making material fails the test.
	Register(registry, nil, nil)
	command, _, ok := registry.Command(cfg, "/chatapps")
	if !ok {
		t.Fatal("/chatapps is not registered")
	}
	for platform, ctx := range map[string]context.Context{"telegram": context.Background(),
		"tui": tools.WithAuthor(context.Background(), tools.Author{ID: "u1", Name: "Ann"})} {
		for _, argument := range []string{"setup slack", "setup slack --save"} {
			if said, err := command.Run(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: argument}); err == nil ||
				!strings.Contains(err.Error(), "shows where the server takes webhooks and can save files on its computer, so it runs only from an "+
					"icebath client.") {
				t.Errorf("/chatapps %s for a chat sender on %s = %q, %v, want it refused", argument, platform, said, err)
			}
		}
	}
}

// TestSetupAnswerShowsTheMaterial verifies the text /chatapps setup answers with: numbered steps, each file as text, by its place once
// saved or with how to save it when it is not text, the commands left out grouped by their reason, and every option with its value.
func TestSetupAnswerShowsTheMaterial(t *testing.T) {
	said := material(gateway.Prepared{Platform: gateway.Platform{Name: "acme", Title: "Acme"},
		Values:  map[string]string{"name": "helper"},
		Options: []gateway.MaterialOption{{Key: "name", About: "Name of the bot.", Choices: []gateway.MaterialChoice{{Value: "icebath"}, {Value: "helper"}}}},
		Material: gateway.Material{Steps: []string{"Open the console.", "Paste the manifest."},
			Files: []gateway.MaterialFile{{Name: "acme-app.json", About: "The app.", Data: []byte("{}\n")},
				{Name: "acme-app.zip", About: "The package.", Data: []byte{0xff}}, {Name: "acme-icon.png", About: "The icon.", Path: "/p/acme-icon.png"}},
			Commands: []gateway.MaterialCommand{{Name: "help"}, {Name: "new"}},
			LeftOut:  []gateway.MaterialLeftOut{{Name: "one", Why: "No room."}, {Name: "two", Why: "Taken."}, {Name: "three", Why: "No room."}}}})
	for _, want := range []string{"**Set up Acme**\n1. Open the console.\n2. Paste the manifest.", "**acme-app.json**: The app.\n```\n{}\n```",
		"**acme-app.zip**: The package.\nThis file is not text. Save it with /chatapps setup acme --save.",
		"**acme-icon.png**: The icon.\nSaved to /p/acme-icon.png.", "Bot commands: /help, /new.",
		"Commands left out:\n- one, three: No room.\n- two: Taken.", "- `name`: Name of the bot. It is helper. Use icebath or helper."} {
		if !strings.Contains(said, want) {
			t.Errorf("/chatapps setup = %q, missing %q", said, want)
		}
	}
}
