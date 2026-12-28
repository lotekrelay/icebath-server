package server_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/doctor"
	gatewayslash "github.com/lotekrelay/icebath-server/v2/internal/gateway/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/install"
	installserver "github.com/lotekrelay/icebath-server/v2/internal/install/server"
	installslash "github.com/lotekrelay/icebath-server/v2/internal/install/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/surface"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/uninstall"
	uninstallserver "github.com/lotekrelay/icebath-server/v2/internal/uninstall/server"
	uninstallslash "github.com/lotekrelay/icebath-server/v2/internal/uninstall/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/update"
	updatedoctor "github.com/lotekrelay/icebath-server/v2/internal/update/doctor"
	updateserver "github.com/lotekrelay/icebath-server/v2/internal/update/server"
	updateslash "github.com/lotekrelay/icebath-server/v2/internal/update/slash"
	installv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/install/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/install/v1/installv1connect"
	uninstallv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/uninstall/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/uninstall/v1/uninstallv1connect"
	updatev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/update/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/update/v1/updatev1connect"
)

// asked is the stream of one call this process makes to its own services: it gives the handler the request and keeps nothing it sends.
type asked struct {
	request proto.Message
}

func (a asked) Receive(msg any) error {
	proto.Merge(msg.(proto.Message), a.request)
	return nil
}

func (asked) SendHeaders() error { return nil }

func (asked) Send(any) error { return nil }

// TestStoppingStartingOrUpdatingTheServerHoldsAnUnprovenClient verifies that each change to how the server runs waits for /confirm.
func TestStoppingStartingOrUpdatingTheServerHoldsAnUnprovenClient(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache")
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	t.Cleanup(func() { cfg.Close() })
	up := update.New(cfg, nil, nil)
	un := uninstall.New(cfg, nil)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	// The service manager knows no service of this settings folder, and the process registry no server of it, so nothing a call that
	// runs does reaches a server of this computer.
	daemon := install.NewDaemon(cfg.Dir())
	installserver.Register(srv, daemon, cfg)
	verbs := updateserver.Register(srv, cfg, up)
	uninstallserver.Register(srv, un)
	commands := slash.New()
	installslash.Register(commands, srv, daemon, cfg)
	uninstallslash.Register(commands, un)
	updateslash.Register(commands, verbs)
	// /restart is refused or held before it reaches the chat apps, so it needs none.
	gatewayslash.Register(commands, nil)
	checks := doctor.New(cfg)
	updatedoctor.Register(checks, up)

	// A grant's capabilities are sorted, as Tickets.Mint sorts them.
	interactive := slices.Sorted(slices.Values([]string{server.CanApprove, server.CanLock, server.CanLower, server.CanRead}))
	unproven := server.Grant{Profile: "default", Subject: "uid:1000", Purpose: server.PurposeInteractive, Scope: server.ScopeHost,
		Capabilities: interactive}
	seated := unproven
	seated.Seated = true
	scoped := unproven
	scoped.Scope = server.ScopeProfile
	scoped.Seated = true
	held := func(grant server.Grant) context.Context { return server.Granting(context.Background(), srv, grant) }
	// No window is connected, so a request held for /confirm is refused at once.
	const unconfirmed = "No client that answers server requests is connected"
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), unconfirmed) {
			t.Errorf("%s from an unproven client = %v, want it held for a /confirm", what, err)
		}
	}
	// A call is made as a request from another process of this computer, which no in-process call is.
	call := func(grant server.Grant, procedure string, request proto.Message) error {
		return srv.Services().Call(held(grant), procedure, &connect.CallInfo{PeerAddr: "127.0.0.1:50000"}, asked{request: request})
	}

	for _, c := range []struct {
		procedure string
		request   proto.Message
	}{
		{installv1connect.DaemonServiceStopProcedure, &installv1.StopRequest{Interrupt: true}},
		{updatev1connect.UpdateServiceRestartServerProcedure, &updatev1.RestartServerRequest{How: updatev1.ServerRestart_SERVER_RESTART_CANCEL}},
		{updatev1connect.UpdateServiceChannelProcedure, &updatev1.ChannelRequest{Name: "stable"}},
		{uninstallv1connect.UninstallServiceRunProcedure, &uninstallv1.RunRequest{Scope: &uninstallv1.Scope{Mode: string(uninstall.Keep)},
			Confirm: "nothing"}},
	} {
		err := call(unproven, c.procedure, c.request)
		refused(c.procedure, err)
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s from an unproven client = %v, want permission_denied", c.procedure, err)
		}
	}
	// The locality check comes first, so a caller it refuses is never asked to confirm.
	if err := call(scoped, installv1connect.DaemonServiceStopProcedure, &installv1.StopRequest{Interrupt: true}); err == nil ||
		!strings.Contains(err.Error(), installserver.ErrElsewhere.Error()) {
		t.Errorf("DaemonService.Stop over a connection held to one profile = %v, want %q", err, installserver.ErrElsewhere)
	}
	for _, c := range []struct {
		procedure string
		request   proto.Message
	}{
		{installv1connect.DaemonServiceStopProcedure, &installv1.StopRequest{Interrupt: true}},
		{updatev1connect.UpdateServiceRestartServerProcedure, &updatev1.RestartServerRequest{How: updatev1.ServerRestart_SERVER_RESTART_CANCEL}},
	} {
		if err := call(seated, c.procedure, c.request); err != nil && connect.CodeOf(err) == connect.CodePermissionDenied {
			t.Errorf("%s from a program at a terminal = %v, want it run", c.procedure, err)
		}
	}

	run := func(grant server.Grant, line string) error {
		t.Helper()
		command, argument, ok := commands.Command(cfg, line)
		if !ok {
			t.Fatalf("Command(%s) unmatched", line)
		}
		// The agent runs a client's command under the guard its connection carries, which a /confirm settles.
		ctx := held(grant)
		_, err := command.Run(tools.WithGuard(ctx, server.Held(ctx)), &slash.Call{Argument: argument, Config: cfg, Platform: surface.TUI})
		return err
	}
	for _, line := range []string{"/service stop --yes", "/restart", "/uninstall --confirm nothing", "/update channel stable", "/update settle"} {
		refused(line, run(unproven, line))
	}
	// What these commands do outlives the server, so their answers to a request ID do too.
	for _, name := range []string{"/service", "/restart", "/update"} {
		if command, _, ok := commands.Command(cfg, name); !ok || !command.Lasting {
			t.Errorf("%s keeps its answers only in memory, want them kept for the server that takes over", name)
		}
	}
	if err := run(scoped, "/update channel stable"); err == nil || !strings.Contains(err.Error(), "cannot modify host installations") {
		t.Errorf("/update channel stable over a connection held to one profile = %v, want it refused", err)
	}
	if err := run(scoped, "/restart"); err == nil || !strings.Contains(err.Error(), "cannot restart the icebath server") {
		t.Errorf("/restart over a connection held to one profile = %v, want it refused", err)
	}
	_, err := verbs.Run(held(unproven), updateserver.From{Profile: "default", By: "slash"}, "channel stable")
	refused("/update channel stable", err)
	if said, err := verbs.Run(held(unproven), updateserver.From{Profile: "default", By: "slash"}, "channel"); err != nil ||
		!strings.HasPrefix(said, "Current channel: ") {
		t.Errorf("/update channel from an unproven client = %q, %v, want the channel read without a /confirm", said, err)
	}

	// An update that never finished leaves the repair that recovers it.
	started := time.Now()
	receipt, err := json.Marshal(update.Receipt{ID: "update-a", Install: install.ID(), Started: started, Outcome: update.Going})
	if err != nil {
		t.Fatal(err)
	}
	receipts := filepath.Join(cfg.Dir(), "updates", "receipts")
	if err := os.MkdirAll(receipts, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(receipts, "update-"+started.UTC().Format("20060102-150405")+"-update-a.json"), receipt,
		0o600); err != nil {
		t.Fatal(err)
	}
	repair := func(grant server.Grant) error {
		t.Helper()
		var repaired []doctor.Repaired
		if _, err := checks.Run(held(grant), cfg, doctor.Ask{Only: []string{"update.interrupted"}, Repair: true,
			Finding: "update.interrupted/interrupted"}, func(result doctor.Result) {
			repaired = append(repaired, result.Repairs...)
		}); err != nil {
			t.Fatal(err)
		}
		if len(repaired) != 1 {
			t.Fatalf("repairs = %+v, want the interrupted update's", repaired)
		}
		return repaired[0].Err
	}
	refused("the repair of an interrupted update", repair(unproven))
	if err := repair(seated); err != nil {
		t.Errorf("the repair of an interrupted update for a program at a terminal = %v, want it run", err)
	}
}
