package server

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath-server/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/access"
	gatewaysetup "github.com/lotekrelay/icebath-server/v2/internal/gateway/setup"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	setupv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, and effects tells whether the change the requests make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestInstallSentAgainTurnsTheAppOnOnce verifies that ChatAppsService.Install sent again with the request ID of an earlier request
// answers as that request did without turning the chat app's extension on again, and turns it on again under another request ID or none.
func TestInstallSentAgainTurnsTheAppOnOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	events := hooks.New(cfg)
	tm := terminal.New(cfg, events)
	pk := packages.New(cfg)
	ex := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pk, &sessions.Registry{})
	engine := access.New(cfg)
	gw := gateway.New(cfg, nil, &sessions.Registry{}, &tools.Registry{}, engine, tm, events, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ex.Close()
		tm.Close()
		cfg.Close()
	})
	// A catalog address nothing answers keeps the install offline: an extension already installed needs no catalog.
	if err := cfg.Set(extensionsconfig.CatalogURL, "https://127.0.0.1:1/catalog.json"); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(extensions.Folder(cfg), "relay")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, extensions.ManifestFile), []byte("name: relay\ntitle: Relay\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := &service{config: cfg, apps: gatewaysetup.NewApps(gw, engine, ex, pk), extensions: ex, gateway: gw}
	enabled := extensionsconfig.Of("relay", extensionsconfig.Enabled)
	on := func() int {
		if extensions.On(cfg, "relay") {
			return 1
		}
		return 0
	}
	sentOnce(t, "Install", func(id string) (*setupv1.InstallAppResponse, error) {
		return svc.Install(context.Background(), &setupv1.InstallAppRequest{Name: "relay", RequestId: id})
	}, on, func() {
		if err := cfg.Set(enabled, false); err != nil {
			t.Fatal(err)
		}
	})
}

// TestMaterialAnswersWithWhatTheBotNeeds verifies that ChatAppsService.Material answers with the options and their values, the steps, text
// files as text and other files as bytes, and the commands an app's setup material holds, that save writes the files for the profile the
// request names and no other, and that each refusal has its code.
func TestMaterialAnswersWithWhatTheBotNeeds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	events := hooks.New(cfg)
	tm := terminal.New(cfg, events)
	pk := packages.New(cfg)
	ex := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pk, &sessions.Registry{})
	engine := access.New(cfg)
	gw := gateway.New(cfg, nil, &sessions.Registry{}, &tools.Registry{}, engine, tm, events, nil)
	gw.Register(gateway.Platform{Name: "acme", Title: "Acme"})
	gw.Register(gateway.Platform{Name: "plain", Title: "Plain"})
	gw.Register(gateway.Preparation{App: "acme",
		Options: func(*config.Config) []gateway.MaterialOption {
			return []gateway.MaterialOption{{Key: "name", Title: "Name", About: "Name of the bot.", Default: "icebath", Least: 2, Most: 9,
				Choices: []gateway.MaterialChoice{{Value: "icebath", Title: "icebath"}, {Value: "helper", Title: "Helper", About: "Shorter"}}}}
		},
		Build: func(_ context.Context, cfg *config.Config, ask gateway.MaterialAsk) (gateway.Material, error) {
			return gateway.Material{Steps: []string{"Create " + ask.Values["name"] + " for " + cfg.Profile() + "."},
				Files: []gateway.MaterialFile{{Name: "acme-app.json", About: "The app.", Type: "application/json", Data: []byte("{}")},
					{Name: "acme-app.zip", About: "The package.", Type: "application/zip", Data: []byte{0xff, 0xfe}}},
				Commands: []gateway.MaterialCommand{{Name: "help", About: "Show help", Usage: "[topic]"}},
				LeftOut:  []gateway.MaterialLeftOut{{Name: "status", Why: "Acme takes 1 command."}}}, nil
		}})
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ex.Close()
		tm.Close()
		cfg.Close()
	})
	svc := &service{config: cfg, apps: gatewaysetup.NewApps(gw, engine, ex, pk), extensions: ex, gateway: gw}
	want := func(profile, value, folder string) *setupv1.MaterialResponse {
		path := func(name string) string {
			if folder == "" {
				return ""
			}
			return filepath.Join(folder, name)
		}
		return &setupv1.MaterialResponse{App: "acme", Steps: []string{"Create " + value + " for " + profile + "."},
			Options: []*setupv1.MaterialOption{{Key: "name", Title: "Name", About: "Name of the bot.", DefaultValue: "icebath", Value: value,
				Least: 2, Most: 9, Choices: []*setupv1.MaterialChoice{{Value: "icebath", Title: "icebath"},
					{Value: "helper", Title: "Helper", About: "Shorter"}}}},
			Files: []*setupv1.MaterialFile{
				{Name: "acme-app.json", About: "The app.", ContentType: "application/json", Text: "{}", Path: path("acme-app.json")},
				{Name: "acme-app.zip", About: "The package.", ContentType: "application/zip", Data: []byte{0xff, 0xfe}, Path: path("acme-app.zip")}},
			Commands: []*setupv1.MaterialCommand{{Name: "help", Description: "Show help", Usage: "[topic]"}},
			LeftOut:  []*setupv1.MaterialLeftOut{{Name: "status", Reason: "Acme takes 1 command."}}}
	}
	if got, err := svc.Material(t.Context(), &setupv1.MaterialRequest{App: "acme"}); err != nil ||
		!proto.Equal(got, want("default", "icebath", "")) {
		t.Errorf("Material = %v, %v, want %v", got, err, want("default", "icebath", ""))
	}
	work := cfg.ProfileDir("work")
	if got, err := svc.Material(t.Context(), &setupv1.MaterialRequest{Profile: "work", App: "acme", Save: true,
		Options: map[string]string{"name": "helper"}}); err != nil || !proto.Equal(got, want("work", "helper", work)) {
		t.Errorf("Material saved for another profile = %v, %v, want %v", got, err, want("work", "helper", work))
	}
	if data, err := os.ReadFile(filepath.Join(work, "acme-app.zip")); err != nil || string(data) != "\xff\xfe" {
		t.Errorf("the saved package = %x, %v, want its bytes", data, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.ProfileDir("default"), "acme-app.zip")); err == nil {
		t.Error("material saved for the work profile was written to the default profile too")
	}
	for _, c := range []struct {
		request *setupv1.MaterialRequest
		code    connect.Code
	}{
		{&setupv1.MaterialRequest{App: "nowhere"}, connect.CodeNotFound},
		{&setupv1.MaterialRequest{App: "plain"}, connect.CodeNotFound},
		{&setupv1.MaterialRequest{App: "acme", Profile: "missing"}, connect.CodeNotFound},
		{&setupv1.MaterialRequest{App: "acme", Options: map[string]string{"name": "other"}}, connect.CodeInvalidArgument},
		{&setupv1.MaterialRequest{App: "acme", Options: map[string]string{"color": "red"}}, connect.CodeInvalidArgument},
	} {
		if got, err := svc.Material(t.Context(), c.request); connect.CodeOf(err) != c.code {
			t.Errorf("Material(%v) = %v, %v, want the code %v", c.request, got, err, c.code)
		}
	}
	listed := map[string]bool{}
	for _, app := range svc.apps.List(cfg) {
		listed[app.Name] = app.Material
	}
	if !maps.Equal(listed, map[string]bool{"acme": true, "plain": false}) {
		t.Errorf("apps with material = %v, want acme alone", listed)
	}
}

// TestSetupMaterialIsKeptFromAgentProcesses verifies that ChatAppsService does not open any procedure to a process the agent started, since
// setup material can show the address the server takes webhooks at and write files to the profile folder, and that installing an app alone
// needs CanLower.
func TestSetupMaterialIsKeptFromAgentProcesses(t *testing.T) {
	var svc any = &service{}
	if readable, ok := svc.(server.Readable); ok {
		t.Errorf("Reads() = %v, want every procedure closed to an agent process", readable.Reads())
	}
	want := map[string]string{setupv1connect.ChatAppsServiceInstallProcedure: server.CanLower}
	if got := svc.(server.Guarded).Guards(); !maps.Equal(got, want) {
		t.Errorf("Guards() = %v, want %v", got, want)
	}
}
