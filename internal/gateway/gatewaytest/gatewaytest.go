// Package gatewaytest provides test configuration and detached link helpers for chat app adapters.
package gatewaytest

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/tools/redact"
)

// Config creates an isolated test config in a temporary directory with values applied. The masker learns what the keys of the
// registered chat app look like the way the kernel hands a plugin's declaration over.
func Config(t *testing.T, register func(cfg *config.Config), values map[string]any) *config.Config {
	t.Helper()
	dir := t.TempDir()
	// Isolate managed configuration inside the test directory.
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	register(cfg)
	masks := redact.New()
	masks.Declaring(cfg.CredentialShapes)
	masks.Refresh()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for key, value := range values {
		if err := cfg.Set(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	t.Cleanup(func() {
		cfg.Close()
		redact.New().Refresh()
	})
	return cfg
}

// Heard captures messages, disconnect errors, and user notices emitted by a test adapter link.
type Heard struct {
	// Messages received from the adapter in arrival order.
	Messages chan gateway.Message
	// Disconnect errors reported by the adapter.
	Lost chan error
	// User-facing notices reported by the adapter.
	Told chan string
}

// Next returns the next received message or fails the test on timeout.
func (h *Heard) Next(t *testing.T) gateway.Message {
	t.Helper()
	select {
	case message := <-h.Messages:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for message")
		return gateway.Message{}
	}
}

// Link starts an unmanaged gateway link for platform and returns it with a Heard observer.
func Link(t *testing.T, cfg *config.Config, platform gateway.Platform) (*gateway.Link, *Heard) {
	t.Helper()
	heard := &Heard{Messages: make(chan gateway.Message, 64), Lost: make(chan error, 4), Told: make(chan string, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	link := gateway.Detached(ctx, cfg, platform, func(message gateway.Message) { heard.Messages <- message },
		func(err error) { heard.Lost <- err }, func(text string) { heard.Told <- text })
	return link, heard
}

// Platform registers an adapter and returns its single registered platform, failing if count != 1.
func Platform(t *testing.T, register func(registry *gateway.Registry)) gateway.Platform {
	t.Helper()
	platforms := Platforms(t, register)
	if len(platforms) != 1 {
		t.Fatalf("adapter registered %d chat apps, want 1", len(platforms))
	}
	return platforms[0]
}

// Platforms registers an adapter and returns all registered platforms.
func Platforms(t *testing.T, register func(registry *gateway.Registry)) []gateway.Platform {
	t.Helper()
	registry := new(gateway.Registry)
	register(registry)
	return registry.Platforms(nil)
}

// Setup builds the setup material of chat apps the way ChatAppsService.Material does.
type Setup struct {
	// Settings for the material's profile.
	Config *config.Config

	t    *testing.T
	host *gateway.Gateway
}

// Material returns a Setup over a gateway that serves the chat apps register brings and offers commands in their menus. settings registers
// those apps' settings, and values are the values to give them.
func Material(t *testing.T, register func(registry *gateway.Registry), settings func(cfg *config.Config), values map[string]any,
	commands ...slash.Command) *Setup {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	offered := slash.New()
	offered.Register(slash.Commands(commands))
	host := gateway.New(cfg, nil, &sessions.Registry{}, &tools.Registry{}, access.New(cfg), nil, nil, &offered.Registry)
	apps := new(gateway.Registry)
	host.Register(apps)
	register(apps)
	settings(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	s := &Setup{Config: cfg, t: t, host: host}
	for key, value := range values {
		s.Set(key, value)
	}
	t.Cleanup(func() { cfg.Close() })
	return s
}

// Set changes a profile setting.
func (s *Setup) Set(key string, value any) {
	s.t.Helper()
	if err := s.Config.Set(key, value); err != nil {
		s.t.Fatalf("set %s: %v", key, err)
	}
}

// Made returns the setup material for the chat app named app, built with options.
func (s *Setup) Made(app string, options map[string]string) gateway.Prepared {
	s.t.Helper()
	made, err := s.host.Material(s.t.Context(), s.Config, app, options, false)
	if err != nil {
		s.t.Fatalf("setup material for %s with %v: %v", app, options, err)
	}
	if len(made.Steps) == 0 {
		s.t.Errorf("setup material for %s has no steps", app)
	}
	return made
}

// Has reports whether the chat app named app has setup material.
func (s *Setup) Has(app string) bool {
	return s.host.HasMaterial(s.Config, app)
}

// Refused returns why the setup material for the chat app named app is refused when options do not fit.
func (s *Setup) Refused(app string, options map[string]string) string {
	s.t.Helper()
	_, err := s.host.Material(s.t.Context(), s.Config, app, options, false)
	refused, ok := errors.AsType[*gateway.MaterialError](err)
	if !ok || refused.Fault != gateway.MaterialUnfit {
		s.t.Fatalf("setup material for %s with %v = %v, want the options refused", app, options, err)
	}
	return refused.Why
}

// Commands returns a command for each name, which takes a word.
func Commands(names ...string) []slash.Command {
	out := make([]slash.Command, len(names))
	for i, name := range names {
		out[i] = slash.Command{Name: name, Usage: "[word]", Help: "Runs " + name,
			Run: func(context.Context, *slash.Call) (string, error) { return "", nil }}
	}
	return out
}

// Numbered returns n commands named cmd001, cmd002 and so on.
func Numbered(n int) []slash.Command {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("cmd%03d", i+1)
	}
	return Commands(names...)
}

// Secretless fails the test when made holds one of secrets anywhere, including in the files inside an archive.
func Secretless(t *testing.T, made gateway.Prepared, secrets ...string) {
	t.Helper()
	texts := map[string]string{"the steps, options and commands": fmt.Sprintf("%q %+v %v %+v %+v", made.Steps, made.Options, made.Values,
		made.Commands, made.LeftOut)}
	for _, file := range made.Files {
		texts[file.Name] = file.About + string(file.Data)
		if file.Type != "application/zip" {
			continue
		}
		packed, err := zip.NewReader(bytes.NewReader(file.Data), int64(len(file.Data)))
		if err != nil {
			t.Fatalf("reading %s: %v", file.Name, err)
		}
		for _, entry := range packed.File {
			data, err := fs.ReadFile(packed, entry.Name)
			if err != nil {
				t.Fatalf("reading %s in %s: %v", entry.Name, file.Name, err)
			}
			texts[file.Name+"/"+entry.Name] = string(data)
		}
	}
	for place, text := range texts {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("the setup material for %s holds the secret %s in %s", made.Platform.Title, secret, place)
			}
		}
	}
}

// LeftOut returns why made leaves out the command called name, or "" when it does not.
func LeftOut(made gateway.Prepared, name string) string {
	for _, left := range made.LeftOut {
		if left.Name == name {
			return left.Why
		}
	}
	return ""
}

// Said reports whether a step of made contains text.
func Said(made gateway.Prepared, text string) bool {
	return slices.ContainsFunc(made.Steps, func(step string) bool { return strings.Contains(step, text) })
}
