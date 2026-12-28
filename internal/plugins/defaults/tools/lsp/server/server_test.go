package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	inprocess "github.com/lotekrelay/icebath-server/v2/internal/client"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	packagesserver "github.com/lotekrelay/icebath-server/v2/internal/packages/server"
	lspconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/config"
	lsppackages "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/packages"
	lsptools "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath-server/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
	"github.com/lotekrelay/icebath-server/v2/internal/worktrees"
	packagesv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/packages/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	lspv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// TestRemoteCallerRefusedOnMutatingLspRPCs verifies that a remote HTTP client with a non-empty peer address and no grant receives
// PermissionDenied from every mutating language server RPC, and from PackageService when it asks to install, update, check, pin or remove a
// language server.
func TestRemoteCallerRefusedOnMutatingLspRPCs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	srv := server.New(cfg)
	Register(&srv.Registry, cfg, nil)
	programs := packages.New(cfg)
	lsppackages.Register(&programs.Registry, nil)
	packagesserver.Register(srv, cfg, programs)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv.Services())
	web := httptest.NewServer(mux)
	defer web.Close()

	conn := connect.NewClient(connecthttp.NewTransport(web.Client(), web.URL))
	client, store := lspv1connect.NewLspServiceClient(conn), packagesv1connect.NewPackageServiceClient(conn)
	ctx := t.Context()
	names := []string{lsppackages.Gopls}
	refused := func(stream interface {
		Receive() (*packagesv1.Event, error)
		Close() error
	}, err error) error {
		if err != nil {
			return err
		}
		defer stream.Close()
		_, err = stream.Receive()
		return err
	}

	for name, call := range map[string]func() error{
		"Install": func() error {
			_, err := installed(t, client, &lspv1.InstallRequest{Server: "gopls"})
			return err
		},
		"Install all": func() error {
			_, err := installed(t, client, &lspv1.InstallRequest{All: true})
			return err
		},
		"PackageService.Install": func() error {
			return refused(store.Install(ctx, &packagesv1.InstallRequest{Names: names}))
		},
		"PackageService.Update": func() error {
			return refused(store.Update(ctx, &packagesv1.UpdateRequest{Names: names}))
		},
		"PackageService.Check": func() error {
			return refused(store.Check(ctx, &packagesv1.CheckRequest{Names: names}))
		},
		"PackageService.Pin": func() error {
			return refused(store.Pin(ctx, &packagesv1.PinRequest{Name: lsppackages.Gopls, Version: "0.1.0"}))
		},
		"PackageService.Remove": func() error {
			return refused(store.Remove(ctx, &packagesv1.RemoveRequest{Names: names}))
		},
		"Add": func() error {
			_, err := client.Add(ctx, &lspv1.AddRequest{Name: "custom", Command: "true"})
			return err
		},
		"Turn":   func() error { _, err := client.Turn(ctx, &lspv1.TurnRequest{Server: "gopls", On: true}); return err },
		"Remove": func() error { _, err := client.Remove(ctx, &lspv1.RemoveRequest{Server: "custom"}); return err },
		"Trust":  func() error { _, err := client.Trust(ctx, &lspv1.TrustRequest{}); return err },
		"Stop":   func() error { _, err := client.Stop(ctx, &lspv1.StopRequest{}); return err },
	} {
		err := call()
		if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s() err = %v, want PermissionDenied", name, err)
		}
	}
	// Past PackageService's own guard, a caller that is not on the server's computer is still refused the language servers by name.
	if err := programs.Allowed(ctx, cfg, names); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("naming a language server from off the server's computer = %v, want PermissionDenied", err)
	}
	if err := programs.Allowed(ctx, cfg, []string{packages.Node}); err != nil {
		t.Errorf("naming node from off the server's computer = %v, want it allowed", err)
	}
}

// programmed returns a packages host with the language servers over a settings folder of the test's own, whose commands run with path as
// PATH, and stop as what stops the running ones.
func programmed(t *testing.T, path string, stop func(name string) int) (*packages.Packages, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(dir, "runtime"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	lspconfig.Register(cfg)
	programs := packages.New(cfg)
	programs.Spawning(func(*config.Config, map[string]string) map[string]string { return map[string]string{"PATH": path} })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	lsppackages.Register(&programs.Registry, stop)
	return programs, cfg
}

// TestTheLanguageServersAreDeclared verifies that every language server is an optional program kept off PATH with a pinned version, a
// package to install and a rule on who may change it, that the Node ones install with the profile's package manager and stay within their
// major version, that the packages beside them are pinned exactly, and that gopls is looked up in the Go advisories.
func TestTheLanguageServersAreDeclared(t *testing.T) {
	programs, _ := programmed(t, "", nil)
	exact := regexp.MustCompile(`^(@[a-z-]+/)?[a-z-]+@[0-9]+\.[0-9]+\.[0-9]+$`)
	for _, name := range []string{lsppackages.Ty, lsppackages.Pyright, lsppackages.Tsrs, lsppackages.TypeScript, lsppackages.Vue, lsppackages.Svelte,
		lsppackages.Astro, lsppackages.YAML, lsppackages.Bash, lsppackages.Intelephense, lsppackages.Dockerfile, lsppackages.Gopls} {
		p, err := programs.Package(name)
		if err != nil {
			t.Error(err)
			continue
		}
		if !p.Optional || !p.OffPath || p.Internal || p.Section != lspconfig.Key || p.About == "" || p.Pin.Version == "" || p.Holds == nil {
			t.Errorf("%s = %+v, want an optional program off PATH, pinned and held to its rule", name, p)
		}
		if p.Via == nil || p.Via.Module == "" || p.Via.Program == "" {
			t.Errorf("%s installs through %+v, want a package and its command", name, p.Via)
			continue
		}
		if node := p.Via.With == packages.ViaNode; node != p.Via.SameMajor || node != (p.Via.Manager != nil) {
			t.Errorf("%s installs through %+v, want the profile's manager and one major version only for a Node package", name, p.Via)
		}
		for _, beside := range p.Via.Beside {
			if !exact.MatchString(beside) {
				t.Errorf("%s installs %s beside it, want an exact version", name, beside)
			}
		}
		if slices.Contains([]string{lsppackages.TypeScript, lsppackages.Vue}, name) != (len(p.Via.Beside) > 0) {
			t.Errorf("%s installs %v beside it, want TypeScript for the servers that load it alone", name, p.Via.Beside)
		}
	}
	if p, err := programs.Package(lsppackages.Gopls); err != nil || p.Ecosystem != "Go" || p.Project != p.Via.Module {
		t.Errorf("gopls = %+v, %v, want its Go module as what advisories name", p, err)
	}
}

// TestALanguageServerIsStoppedWhileItIsReplaced verifies that installing an installed language server again stops the running ones of that
// name before its files are replaced, that the first install and another program stop none, and that having none running is no failure.
func TestALanguageServerIsStoppedWhileItIsReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in Go is a shell script")
	}
	bin := t.TempDir()
	built := filepath.Join(bin, "built")
	script := "#!/bin/sh\necho \"$2\" >> '" + built + "'\nmkdir -p \"$GOBIN\"\nprintf '#!/bin/sh\\n' > \"$GOBIN/gopls\"\nchmod 755 \"$GOBIN/gopls\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	builds := func() int {
		raw, _ := os.ReadFile(built)
		return strings.Count(string(raw), "\n")
	}
	running, calls := 0, []string{}
	var programs *packages.Packages
	programs, cfg := programmed(t, strings.Join([]string{bin, "/usr/bin", "/bin"}, string(os.PathListSeparator)), func(name string) int {
		calls = append(calls, name)
		if builds() != len(calls) {
			t.Errorf("stop call %d came after %d builds, want it before the new files", len(calls), builds())
		}
		if got, err := programs.Installed(name, false); err != nil || got == nil {
			t.Errorf("%s while it is stopped = %+v, %v, want the old files still there", name, got, err)
		}
		return running
	})
	for _, c := range []struct {
		again   bool
		running int
		stops   int
	}{{false, 0, 0}, {false, 0, 0}, {true, 2, 1}, {true, 0, 2}} {
		running = c.running
		if ok, err := programs.Install(t.Context(), cfg, packages.InstallArgs{Names: []string{lsppackages.Gopls}, Again: c.again}, nil); err != nil || !ok {
			t.Fatalf("Install(again=%t) = %t, %v", c.again, ok, err)
		}
		if len(calls) != c.stops {
			t.Fatalf("after Install(again=%t) the language servers were stopped for %q, want %d times", c.again, calls, c.stops)
		}
	}
	if !slices.Equal(calls, []string{lsppackages.Gopls, lsppackages.Gopls}) {
		t.Errorf("stopped the language servers that run %q, want gopls alone", calls)
	}
	if raw, _ := os.ReadFile(built); !strings.HasPrefix(string(raw), "golang.org/x/tools/gopls@v") || builds() != 3 {
		t.Errorf("built %q, want the pinned gopls three times", raw)
	}
}

// TestManagingIsForTheServersComputer verifies that a client on the server's computer may manage the language servers of its profile, that
// it may not once the profile is hosted, and that a caller nothing places on that computer never may, each in a sentence.
func TestManagingIsForTheServersComputer(t *testing.T) {
	programs, cfg := programmed(t, "", nil)
	ticketed := servertest.Ticketed(t, cfg)
	refused := func(name string, err error, want string) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), want) || !strings.HasSuffix(err.Error(), ".") {
			t.Errorf("Managing for %s = %v, want it refused with %q", name, err, want)
		}
	}
	const elsewhere, hosted = "can only be managed from a client on that computer", "are not available for a hosted profile"
	refused("a caller from elsewhere", lsppackages.Managing(t.Context(), cfg), elsewhere)
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if err := lsppackages.Managing(ctx, cfg); err != nil {
			t.Errorf("Managing for a client on the server's computer = %v, want it allowed", err)
		}
		if err := programs.Allowed(ctx, cfg, []string{lsppackages.Gopls}); err != nil {
			t.Errorf("naming gopls from the server's computer = %v, want it allowed", err)
		}
	})
	if err := cfg.Set(terminalconfig.HostedTenant, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	refused("a caller from elsewhere in a hosted profile", lsppackages.Managing(t.Context(), cfg), elsewhere)
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		refused("a hosted profile", lsppackages.Managing(ctx, cfg), hosted)
		refused("a hosted profile that names gopls", programs.Allowed(ctx, cfg, []string{lsppackages.Gopls}), hosted)
	})
}

// installed sends request through rpc and returns every event from its stream, or the error that ended it.
func installed(t *testing.T, rpc lspv1connect.LspServiceClient, request *lspv1.InstallRequest) ([]*lspv1.InstallEvent, error) {
	t.Helper()
	stream, err := rpc.Install(t.Context(), request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var events []*lspv1.InstallEvent
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return events, nil
		}
		if err != nil {
			return events, err
		}
		events = append(events, event)
	}
}

// outcome sends request through rpc and returns its outcome, after checking that the exit code comes last and is code.
func outcome(t *testing.T, rpc lspv1connect.LspServiceClient, request *lspv1.InstallRequest, code int32) *lspv1.Outcome {
	t.Helper()
	events, err := installed(t, rpc, request)
	if err != nil || len(events) < 2 {
		t.Fatalf("Install(%v) = %v, %v, want an outcome and an exit code", request, events, err)
	}
	last, told := events[len(events)-1], events[len(events)-2].GetOutcome()
	if _, exits := last.GetKind().(*lspv1.InstallEvent_ExitCode); !exits || last.GetExitCode() != code || told == nil {
		t.Fatalf("Install(%v) ended with %v and %v, want its outcome, then exit code %d", request, events[len(events)-2], last, code)
	}
	return told
}

// standIns serves LspService over a packages host with the language servers and a settings folder of the test's own. A stand-in Go in the
// returned folder builds Go programs, and the Dockerfile server is declared as a Go program, so one server installs without a network. The
// commands of the packages host see that folder alone on PATH, and a stand-in ty there keeps the Python server from being installed.
func standIns(t *testing.T) (lspv1connect.LspServiceClient, *packages.Packages, *config.Config, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in Go is a shell script")
	}
	dir, bin := t.TempDir(), t.TempDir()
	for name, script := range map[string]string{"ty": "#!/bin/sh\n", "go": "#!/bin/sh\nPATH=/usr/bin:/bin\nname=${2##*/}\nname=${name%@*}\n" +
		"mkdir -p \"$GOBIN\"\nprintf '#!/bin/sh\\n' > \"$GOBIN/$name\"\nchmod 755 \"$GOBIN/$name\"\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", strings.Join([]string{bin, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(dir, "runtime"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	lspconfig.Register(cfg)
	tm := terminal.New(cfg, hooks.New(cfg))
	programs := packages.New(cfg)
	programs.Spawning(func(*config.Config, map[string]string) map[string]string { return map[string]string{"PATH": bin} })
	var declared packages.Registry
	lsppackages.Register(&declared, nil)
	servers := declared.Packages()
	for i := range servers {
		if servers[i].Name == lsppackages.Dockerfile {
			servers[i].Via = &packages.Via{With: packages.ViaGo, Module: "example.invalid/docker-langserver", Program: "docker-langserver"}
		}
	}
	programs.Register(packages.Declared{Tools: servers})
	manager := lsptools.Register(cfg, &tools.Registry{}, &profile.Registry{}, &sessions.Registry{}, &worktrees.Registry{}, tm, programs)
	srv := server.New(cfg)
	Register(&srv.Registry, cfg, manager)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		manager.Close()
		tm.Close()
		cfg.Close()
	})
	rpc := lspv1connect.NewLspServiceClient(inprocess.InProcess(srv.Services, inprocess.NewIdentity("default")))
	if had, err := rpc.Which(t.Context(), &lspv1.WhichRequest{Server: "dockerfile-ls"}); err != nil {
		t.Fatal(err)
	} else if had.GetPath() != "" {
		t.Skip("this computer has a Dockerfile language server of its own at " + had.GetPath())
	}
	return rpc, programs, cfg, bin
}

// TestInstallPutsALanguageServerInTheProgramStore verifies that a server installed through LspService is a program that the packages host
// lists as installed and used by the profile, that Which answers its path for the server's ID and for the program's name, that installing it
// again finds it there without another run, and that an unknown server is told with exit code 2 and is not found by Which.
func TestInstallPutsALanguageServerInTheProgramStore(t *testing.T) {
	rpc, programs, cfg, _ := standIns(t)
	events, err := installed(t, rpc, &lspv1.InstallRequest{Server: "dockerfile-ls"})
	if err != nil || len(events) < 3 {
		t.Fatalf("Install = %v, %v, want output, an outcome and an exit code", events, err)
	}
	if got := events[0].GetOut(); got != "Installing dockerfile-ls...\n" {
		t.Errorf("the first event is %q, want what is being installed", got)
	}
	told, last := events[len(events)-2].GetOutcome(), events[len(events)-1]
	if len(told.GetNeeds()) != 0 || len(told.GetInstalled()) != 1 || told.GetDone() != "Installed dockerfile-ls." || last.GetExitCode() != 0 {
		t.Fatalf("Install ended with %v and %v, want the server installed", told, last)
	}
	done := told.GetInstalled()[0]
	if done.GetServer() != "dockerfile-ls" || done.GetAlready() || filepath.Base(done.GetPath()) != "docker-langserver" {
		t.Errorf("installed %v, want docker-langserver for dockerfile-ls", done)
	}
	listed, err := programs.List(cfg)
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(listed, func(p packages.Program) bool { return p.Name == lsppackages.Dockerfile })
	if at < 0 || listed[at].Standing != packages.Current || !listed[at].Used {
		t.Fatalf("the packages host lists %+v, want the server installed and used by the profile", listed)
	}
	if got, err := programs.Installed(lsppackages.Dockerfile, false); err != nil || got == nil || got.Binary != done.GetPath() {
		t.Errorf("Installed = %+v, %v, want the program at %s", got, err, done.GetPath())
	}
	for _, id := range []string{"dockerfile-ls", lsppackages.Dockerfile} {
		if got, err := rpc.Which(t.Context(), &lspv1.WhichRequest{Server: id}); err != nil || got.GetPath() != done.GetPath() {
			t.Errorf("Which(%s) = %v, %v, want %s", id, got, err, done.GetPath())
		}
	}
	again := outcome(t, rpc, &lspv1.InstallRequest{Server: "dockerfile-ls"}, 0)
	if len(again.GetInstalled()) != 1 || !again.GetInstalled()[0].GetAlready() || again.GetDone() != "dockerfile-ls is already installed." {
		t.Errorf("installing it again = %v, want it already there", again)
	}
	if runs := programs.History(cfg); len(runs) != 1 {
		t.Errorf("the installs left %d runs, want the first one's alone", len(runs))
	}
	events, err = installed(t, rpc, &lspv1.InstallRequest{Server: "nope"})
	if err != nil || len(events) != 2 || !strings.Contains(events[0].GetErr(), "Unknown language server “nope”") || events[1].GetExitCode() != 2 {
		t.Errorf("installing an unknown server = %v, %v, want it told, then exit code 2", events, err)
	}
	if got, err := rpc.Which(t.Context(), &lspv1.WhichRequest{Server: "nope"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Which(nope) = %v, %v, want NotFound", got, err)
	}
}

// TestInstallAllGroupsWhatIsMissing verifies that installing every server skips the ones that are there, installs the ones it can in the
// order of the server list, tells the servers blocked by a missing yarn as one need with the setting and value that lift it, and tells each
// server that a person installs with how to do that. A second run has nothing left to install.
func TestInstallAllGroupsWhatIsMissing(t *testing.T) {
	rpc, programs, cfg, _ := standIns(t)
	if err := cfg.Set(lspconfig.PackageManager, "yarn"); err != nil {
		t.Fatal(err)
	}
	status, err := rpc.Status(t.Context(), &lspv1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var installs []string
	var needs []*lspv1.Need
	yarn := &lspv1.Need{Setting: lspconfig.PackageManager, Value: "npm"}
	for _, srv := range status.GetServers() {
		if srv.GetPath() != "" {
			continue
		}
		if srv.GetProgram() == "" {
			needs = append(needs, &lspv1.Need{Servers: []string{srv.GetId()}, Text: srv.GetInstall(), ByHand: true})
			continue
		}
		p, err := programs.Package(srv.GetProgram())
		switch {
		case err != nil:
			t.Fatal(err)
		case p.Via.With != packages.ViaNode:
			installs = append(installs, srv.GetId())
			continue
		case len(yarn.Servers) == 0:
			needs = append(needs, yarn)
		}
		yarn.Servers = append(yarn.Servers, srv.GetId())
	}
	if len(yarn.Servers) < 2 || !slices.Contains(installs, "dockerfile-ls") {
		t.Fatalf("yarn blocks %v and %v can be installed, want several blocked and dockerfile-ls to install", yarn.Servers, installs)
	}
	yarn.Text = strs.And(yarn.Servers) + " need yarn. Install yarn, or set the installer to npm in /settings " + lspconfig.Key + "."
	told := outcome(t, rpc, &lspv1.InstallRequest{All: true}, 1)
	var done []string
	for _, srv := range told.GetInstalled() {
		if srv.GetAlready() || srv.GetPath() == "" {
			t.Errorf("installed %v, want it new and with its path", srv)
		}
		done = append(done, srv.GetServer())
	}
	if !slices.Equal(done, installs) || told.GetDone() != "Installed "+strs.And(installs)+"." {
		t.Errorf("installed %v (%s), want %v", done, told.GetDone(), installs)
	}
	if !slices.EqualFunc(told.GetNeeds(), needs, func(a, b *lspv1.Need) bool { return proto.Equal(a, b) }) {
		t.Errorf("needs = %v, want %v", told.GetNeeds(), needs)
	}
	if again := outcome(t, rpc, &lspv1.InstallRequest{All: true}, 1); len(again.GetInstalled()) != 0 || len(again.GetNeeds()) != len(needs) {
		t.Errorf("installing every server again = %v, want the same needs alone", again)
	}
}

// TestInstallSaysWhatOneServerNeeds verifies that a missing Go is told as the server's need without a setting, because none lifts it, and
// that a server icebath does not install is told as one a person installs.
func TestInstallSaysWhatOneServerNeeds(t *testing.T) {
	rpc, _, _, bin := standIns(t)
	if err := os.Remove(filepath.Join(bin, "go")); err != nil {
		t.Fatal(err)
	}
	want := &lspv1.Need{Servers: []string{"dockerfile-ls"}, Text: "dockerfile-ls needs Go. Install Go and ensure it is on your PATH."}
	told := outcome(t, rpc, &lspv1.InstallRequest{Server: "dockerfile-ls"}, 1)
	if len(told.GetInstalled()) != 0 || told.GetDone() != "" || len(told.GetNeeds()) != 1 || !proto.Equal(told.GetNeeds()[0], want) {
		t.Errorf("installing without Go = %v, want %v alone", told, want)
	}
	if had, err := rpc.Which(t.Context(), &lspv1.WhichRequest{Server: "ocaml-lsp"}); err != nil || had.GetPath() != "" {
		t.Skipf("Which(ocaml-lsp) = %v, %v, and only a missing server says how to install it", had, err)
	}
	want = &lspv1.Need{Servers: []string{"ocaml-lsp"}, Text: "Install ocaml-lsp with opam install ocaml-lsp-server.", ByHand: true}
	told = outcome(t, rpc, &lspv1.InstallRequest{Server: "ocaml-lsp"}, 1)
	if len(told.GetInstalled()) != 0 || len(told.GetNeeds()) != 1 || !proto.Equal(told.GetNeeds()[0], want) {
		t.Errorf("installing a server a person installs = %v, want %v alone", told, want)
	}
}

// TestInstallSentAgainEndsAsTheFirst verifies that Install sent again with the request ID of an earlier request gets that request's outcome
// and exit code alone and installs nothing, and that another request ID, none, or the same ID for every server installs again.
func TestInstallSentAgainEndsAsTheFirst(t *testing.T) {
	rpc, programs, cfg, _ := standIns(t)
	send := func(id string) []*lspv1.InstallEvent {
		t.Helper()
		events, err := installed(t, rpc, &lspv1.InstallRequest{Server: "dockerfile-ls", RequestId: id})
		if err != nil || len(events) < 2 {
			t.Fatalf("Install with request ID %q = %v, %v", id, events, err)
		}
		return events
	}
	present := func() bool {
		t.Helper()
		got, err := programs.Installed(lsppackages.Dockerfile, false)
		if err != nil {
			t.Fatal(err)
		}
		return got != nil
	}
	remove := func() {
		t.Helper()
		if ok, err := programs.Remove(t.Context(), cfg, []string{lsppackages.Dockerfile}, nil); err != nil || !ok || present() {
			t.Fatalf("Remove = %v, %v, want the server gone", ok, err)
		}
	}
	first := send("request-a")
	if !present() {
		t.Fatalf("the first request sent %v, want the server installed", first)
	}
	remove()
	again := send("request-a")
	if !slices.EqualFunc(again, first[len(first)-2:], func(a, b *lspv1.InstallEvent) bool { return proto.Equal(a, b) }) {
		t.Errorf("the request sent again got %v, want the outcome and exit code of %v alone", again, first)
	}
	if present() {
		t.Fatal("the request sent again installed the server again")
	}
	for _, id := range []string{"request-b", ""} {
		if send(id); !present() {
			t.Fatalf("the request with request ID %q installed nothing, want it run again", id)
		}
		remove()
	}
	if err := cfg.Set(lspconfig.PackageManager, "yarn"); err != nil {
		t.Fatal(err)
	}
	if outcome(t, rpc, &lspv1.InstallRequest{All: true, RequestId: "request-a"}, 1); !present() {
		t.Error("the same request ID for every server installed nothing, want it to be a request of its own")
	}
}

// TestAHostedProfileInstallsNoLanguageServers verifies that Install refuses a hosted profile in a sentence before anything runs, for one
// server and for all, and that Which still answers.
func TestAHostedProfileInstallsNoLanguageServers(t *testing.T) {
	rpc, programs, cfg, _ := standIns(t)
	if err := cfg.Set(terminalconfig.HostedTenant, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	for _, request := range []*lspv1.InstallRequest{{Server: "dockerfile-ls"}, {All: true}, {Server: "rust-analyzer"}} {
		if events, err := installed(t, rpc, request); connect.CodeOf(err) != connect.CodePermissionDenied || len(events) != 0 ||
			!strings.Contains(err.Error(), "are not available for a hosted profile.") {
			t.Errorf("Install(%v) in a hosted profile = %v, %v, want PermissionDenied", request, events, err)
		}
	}
	if runs := programs.History(cfg); len(runs) != 0 {
		t.Errorf("the refused installs left %d runs, want none", len(runs))
	}
	if _, err := rpc.Which(t.Context(), &lspv1.WhichRequest{Server: "dockerfile-ls"}); err != nil {
		t.Errorf("Which in a hosted profile = %v, want it answered", err)
	}
}

// liveInstalls is the variable that turns on the installs from the real registries. They need the network, take minutes and download
// a few hundred megabytes, so they are skipped unless it is set.
const liveInstalls = "ICEBATH_LIVE_INSTALLS"

// TestLanguageServersInstallFromTheRealRegistries installs language servers through every way the packages host builds a program it does
// not download ready-made (npm, managed pnpm, yarn when on PATH, Python via uv and Go), through PackageService.Install and
// LspService.Install, from the real registries into a program store the test owns, and runs each installed program. It is skipped unless
// ICEBATH_LIVE_INSTALLS is set.
func TestLanguageServersInstallFromTheRealRegistries(t *testing.T) {
	if os.Getenv(liveInstalls) == "" {
		t.Skip("set " + liveInstalls + " to install from the real registries")
	}
	hostPath := os.Getenv("PATH")
	// The installs run npm, pnpm, yarn, uv and Go, which keep caches below the home and may still write there as the test ends, so the home
	// is a folder the test removes without failing on what such a program adds meanwhile.
	dir, err := os.MkdirTemp("", "live-installs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	// Go writes its module cache below the test's home. It is left writable so the test can remove its folder.
	t.Setenv("GOFLAGS", "-modcacherw")
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(dir, "runtime"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	lspconfig.Register(cfg)
	tm := terminal.New(cfg, hooks.New(cfg))
	programs := packages.New(cfg)
	var declared packages.Registry
	lsppackages.Register(&declared, nil)
	programs.Register(packages.Declared{Tools: declared.Packages()})
	manager := lsptools.Register(cfg, &tools.Registry{}, &profile.Registry{}, &sessions.Registry{}, &worktrees.Registry{}, tm, programs)
	srv := server.New(cfg)
	Register(&srv.Registry, cfg, manager)
	packagesserver.Register(srv, cfg, programs)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		manager.Close()
		tm.Close()
		cfg.Close()
	})
	conn := inprocess.InProcess(srv.Services, inprocess.NewIdentity("default"))
	lspRPC, pkgRPC := lspv1connect.NewLspServiceClient(conn), packagesv1connect.NewPackageServiceClient(conn)
	installViaPkg := func(name string) {
		t.Helper()
		stream, err := pkgRPC.Install(t.Context(), &packagesv1.InstallRequest{Names: []string{name}})
		if err != nil {
			t.Fatalf("PackageService.Install(%s) = %v", name, err)
		}
		defer stream.Close()
		var last *packagesv1.Event
		var lines []string
		for {
			event, err := stream.Receive()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("PackageService.Install(%s) stream = %v (lines: %v)", name, err, lines)
			}
			if line := event.GetLine().GetText(); line != "" {
				lines = append(lines, line)
			}
			if step := event.GetStep(); step != nil && !step.GetOk() {
				lines = append(lines, "step failed: "+step.GetDetail())
			}
			last = event
		}
		if last == nil || !last.GetDone().GetOk() {
			t.Fatalf("PackageService.Install(%s) ended with %v, want done ok (lines: %v)", name, last, lines)
		}
	}
	verify := func(program string, args ...string) {
		t.Helper()
		got, err := programs.Installed(program, false)
		if err != nil || got == nil || got.Binary == "" {
			t.Fatalf("after installing %s, Installed = %+v, %v, want its binary", program, got, err)
		}
		runner, err := programs.Ensure(t.Context(), cfg, program, packages.Ensuring{Explicit: true})
		if err != nil {
			t.Fatalf("Ensure(%s) after install = %v", program, err)
		}
		// The program is started the way a language server is: by the path the packages host gives, in the environment it gives.
		out, err := runner.Command(t.Context(), got.Binary, args...).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			t.Fatalf("%s %s = %q, %v, want its version", got.Binary, strings.Join(args, " "), out, err)
		}
		t.Logf("%s at %s says %s", program, got.Binary, strings.TrimSpace(string(out)))
	}
	pathWithout := func(raw string, hide ...string) string {
		var kept []string
		for _, entry := range filepath.SplitList(raw) {
			if entry == "" {
				continue
			}
			hidden := false
			for _, name := range hide {
				if packages.Which(name, entry) != "" {
					hidden = true
					break
				}
			}
			if !hidden {
				kept = append(kept, entry)
			}
		}
		return strings.Join(kept, string(os.PathListSeparator))
	}
	// npm via PackageService.Install
	installViaPkg(lsppackages.Bash)
	verify(lsppackages.Bash, "--version")
	// uv via PackageService.Install
	installViaPkg(lsppackages.Ty)
	verify(lsppackages.Ty, "--version")
	// Go via PackageService.Install
	installViaPkg(lsppackages.Gopls)
	verify(lsppackages.Gopls, "version")
	// Managed pnpm (with system pnpm hidden from PATH) via LspService.Install
	if err := cfg.Set(lspconfig.PackageManager, "pnpm"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pathWithout(hostPath, "pnpm", "yaml-language-server"))
	outcome(t, lspRPC, &lspv1.InstallRequest{Server: "yaml-language-server"}, 0)
	verify(lsppackages.YAML, "--version")
	// System yarn via PackageService.Install when yarn is on PATH (also exercises Via.Beside with typescript@6.0.3)
	t.Setenv("PATH", hostPath)
	if packages.Which("yarn", hostPath) != "" {
		if err := cfg.Set(lspconfig.PackageManager, "yarn"); err != nil {
			t.Fatal(err)
		}
		installViaPkg(lsppackages.TypeScript)
		verify(lsppackages.TypeScript, "--version")
	}
}
