package slash

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath-server/v2/internal/browser"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/doctor"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	cuconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/cua"
	cudoctor "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/doctor"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/drivers"
	cuserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/server"
	cutools "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/tools"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
	computerusev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1"
)

// selectedElsewhere returns /computer for a profile that selected acme-desktop, a driver none of the profile's extensions brings.
func selectedElsewhere(t *testing.T) (commands, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	pm := packages.New(cfg)
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pm, &sessions.Registry{})
	driver := cua.New(tm, pm, nil)
	catalog := drivers.Register(&host.Registry, driver)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(cfg, catalog.Options)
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
		host.Close()
		tm.Close()
		cfg.Close()
	})
	if err := cfg.Set(cuconfig.Backend, "acme-desktop"); err != nil {
		t.Fatal(err)
	}
	return commands{verbs: cuserver.NewVerbs(catalog)}, cfg
}

// TestComputerReportsTheSelectedDriver checks that bare /computer answers about the driver the profile selected. For a profile that
// selected a driver an extension brings, the answer is about that driver, here that it is not installed, and never about the built-in
// cua-driver.
func TestComputerReportsTheSelectedDriver(t *testing.T) {
	c, cfg := selectedElsewhere(t)
	said, err := c.summary(t.Context(), cfg)
	if err != nil {
		t.Fatalf("summary() failed: %v", err)
	}
	if !strings.Contains(said, `"acme-desktop" is not installed`) || strings.Contains(said, "cua-driver") ||
		strings.Contains(said, "does not work on") {
		t.Fatalf("summary() = %q, want the selected driver acme-desktop reported as not installed and nothing about cua-driver", said)
	}
}

// TestComputerVerbsRunOnTheServer checks that each /computer verb runs what ComputerUseService runs: drivers lists the built-in driver
// and says why the selected driver is missing, status, health, permissions and grant report the missing driver instead of cua-driver,
// and a verb the command does not have is answered with its usage.
func TestComputerVerbsRunOnTheServer(t *testing.T) {
	c, cfg := selectedElsewhere(t)
	run := func(argument string) string {
		t.Helper()
		said, err := c.run(t.Context(), &slash.Call{Config: cfg, Argument: argument})
		if err != nil {
			t.Fatalf("/computer %s failed: %v", argument, err)
		}
		return said
	}
	if said := run("drivers"); !strings.Contains(said, "The selected driver is acme-desktop.") || !strings.Contains(said, "(cua), built in") ||
		!strings.Contains(said, `"acme-desktop" is not installed`) {
		t.Errorf("/computer drivers = %q, want the selected driver, the built-in cua driver and why acme-desktop is missing", said)
	}
	for _, verb := range []string{"status", "health", "permissions", "grant"} {
		if said := run(verb); !strings.Contains(said, `"acme-desktop" is not installed`) || strings.Contains(said, "cua-driver is installed") {
			t.Errorf("/computer %s = %q, want the missing acme-desktop driver reported", verb, said)
		}
	}
	if said := run("bake"); !strings.Contains(said, "/computer usage:") {
		t.Errorf("/computer bake = %q, want the usage", said)
	}
}

// TestComputerGrantNeedsTheGrantOfItsProcedure checks that /computer, as the registry gives it, holds grant to the ticket grant
// ComputerUseService.Grant needs: a connection whose ticket lacks it is refused before macOS is asked, with or without a profile named
// first, while status still runs on the same connection.
func TestComputerGrantNeedsTheGrantOfItsProcedure(t *testing.T) {
	c, cfg := selectedElsewhere(t)
	registry := slash.New()
	Register(&registry.Registry, c.verbs)
	command, _, ok := registry.Command(cfg, "/computer")
	if !ok {
		t.Fatal("/computer is not registered")
	}
	if grant := command.Rule("grant").Grant; grant != server.CanLower {
		t.Errorf("/computer grant needs %q, want %q", grant, server.CanLower)
	}
	if grant := command.Rule("status").Grant; grant != "" {
		t.Errorf("/computer status needs %q, want no grant", grant)
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, argument := range []string{"grant", "@default grant"} {
			if said, err := command.Run(ctx, &slash.Call{Config: cfg, Argument: argument}); err == nil ||
				!strings.Contains(err.Error(), "does not carry the grant "+server.CanLower) {
				t.Errorf("/computer %s through a ticket without %s = %q, %v, want it refused", argument, server.CanLower, said, err)
			}
		}
		if said, err := command.Run(ctx, &slash.Call{Config: cfg, Argument: "status"}); err != nil ||
			!strings.Contains(said, `"acme-desktop" is not installed`) {
			t.Errorf("/computer status through the same ticket = %q, %v, want the missing acme-desktop driver reported", said, err)
		}
	})
}

// TestAnswersSayTheTypedResults checks that /computer writes its answers from the typed results: a health report says its verdict and
// each check with its mark, fix and measurements, a status says which background service does not answer and how to check it, a
// sandboxed profile's status says its sessions bring their own driver and keeps the program on the server's computer apart, and the
// permissions say which are missing.
func TestAnswersSayTheTypedResults(t *testing.T) {
	report := reported(&computerusev1.DoctorResponse{Driver: cuconfig.Cua, Verdict: computerusev1.Verdict_VERDICT_DEGRADED, Platform: "linux",
		ProgramVersion: "0.21.4", Checks: []*computerusev1.Check{
			{Name: "socket", Status: computerusev1.CheckStatus_CHECK_STATUS_PASS, Detail: "listening"},
			{Name: "tcc_accessibility", Status: computerusev1.CheckStatus_CHECK_STATUS_FAIL, Detail: "not granted", Fix: "Grant it."},
			{Name: "wayland", Status: computerusev1.CheckStatus_CHECK_STATUS_SKIP, Detail: "not on Wayland"},
			{Name: "probe", Reported: "odd", Detail: "unclear", Data: map[string]string{"display_count": "0"}},
		}})
	for _, want := range []string{"⚠ cua-driver 0.21.4 on Linux is partially working.", "✓ socket: listening",
		"✗ tcc_accessibility: not granted\n  Grant it.", "Skipped wayland: not on Wayland", "probe (odd): unclear\n  display_count: 0"} {
		if !strings.Contains(report, want) {
			t.Errorf("reported() = %q, missing %q", report, want)
		}
	}
	install := "Install it with /programs install cua-driver."
	unrun := reported(&computerusev1.DoctorResponse{Driver: cuconfig.Cua, Verdict: computerusev1.Verdict_VERDICT_UNAVAILABLE,
		Problem: "cua-driver is not installed on PATH or in standard package locations.", Fixes: []string{install}})
	if !strings.HasPrefix(unrun, "✗ cua-driver is not installed") || !strings.Contains(unrun, "\n  "+install) {
		t.Errorf("reported() for checks that could not run = %q, want the problem with the program name as written, then its fix", unrun)
	}
	contract := &computerusev1.Fact{Name: "contract", Title: "Runtime contract", Value: "Met. It needs cua-driver 0.20.0 or newer.",
		State: computerusev1.FactState_FACT_STATE_GOOD}
	service := &computerusev1.Fact{Name: "service cua-driver.service", Title: "Background service cua-driver.service",
		Value: "Does not answer on the default socket", State: computerusev1.FactState_FACT_STATE_BAD,
		Fix: "Check it with systemctl --user status cua-driver.service."}
	status := statused(&computerusev1.DriverStatus{Name: cuconfig.Cua, Title: "cua-driver", Builtin: true, Platform: "linux", Supported: true,
		Installed: true, Program: "/opt/cua-driver", Version: "0.21.4", Running: computerusev1.Serving_SERVING_DOWN,
		Facts: []*computerusev1.Fact{contract, service}})
	for _, want := range []string{"cua-driver 0.21.4 is installed but not ready.", "Program: /opt/cua-driver",
		"✓ Runtime contract: Met. It needs cua-driver 0.20.0 or newer.",
		"✗ Background service cua-driver.service: Does not answer on the default socket", "systemctl --user status cua-driver.service"} {
		if !strings.Contains(status, want) {
			t.Errorf("statused() = %q, missing %q", status, want)
		}
	}
	how := "Ask macOS for it with /computer grant screen_recording."
	needed := []*computerusev1.Permission{{Name: "accessibility", Title: "Accessibility", State: stateGranted},
		{Name: "screen_recording", Title: "Screen Recording", State: stateDenied, How: how}}
	sandboxed := statused(&computerusev1.DriverStatus{Name: cuconfig.Cua, Title: "cua-driver", Builtin: true, Platform: "darwin",
		Supported: true, Installed: true, Sandboxed: true, Ready: true, Program: "/opt/cua-driver", Version: "0.21.4",
		Facts: []*computerusev1.Fact{contract}, Permissions: &computerusev1.DriverPermissions{Driver: cuconfig.Cua, Permissions: needed}})
	for _, want := range []string{"sandboxed desktop, which brings its own copy.",
		"The program on the server's computer, which these sessions do not use:", "Program: /opt/cua-driver", "✓ Accessibility is granted.",
		"✗ Screen Recording is not granted.", "  " + how} {
		if !strings.Contains(sandboxed, want) {
			t.Errorf("statused() for a sandboxed profile = %q, missing %q", sandboxed, want)
		}
	}
	if strings.Contains(sandboxed, "is installed and ready") {
		t.Errorf("statused() for a sandboxed profile = %q, want the program on the server's computer not called the profile's driver",
			sandboxed)
	}
	permissions := permitted(&computerusev1.DriverPermissions{Driver: cuconfig.Cua, Permissions: needed,
		Facts: []*computerusev1.Fact{{Name: "app", Title: "App the grants belong to", Value: "com.trycua.driver"}}})
	for _, want := range []string{"✓ Accessibility is granted.", "✗ Screen Recording is not granted.", "com.trycua.driver", "/computer grant"} {
		if !strings.Contains(permissions, want) {
			t.Errorf("permitted() = %q, missing %q", permissions, want)
		}
	}
	elsewhere := permitted(&computerusev1.DriverPermissions{Driver: cuconfig.Cua})
	if !strings.Contains(elsewhere, "does not need any permissions") {
		t.Errorf("permitted() on a system without the permissions = %q, want it to say the driver does not need any", elsewhere)
	}
}

// fakeDriver is a cua-driver program that prints its version and answers the health report with the result saved beside it as
// result.json, and any other request for a tool with an error.
const fakeDriver = `#!/bin/sh
case "$1" in
--version)
	echo "cua-driver 0.21.4"
	;;
mcp)
	while read -r line; do
		id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
		case "$line" in
		*'"method":"initialize"'*)
			printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2026-07-28","serverInfo":{"version":"0.21.4"}}}\n' "$id"
			;;
		*'"health_report"'*)
			printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$(cat "$(dirname "$0")/result.json")"
			;;
		*'"tools/call"'*)
			printf '{"jsonrpc":"2.0","id":%s,"result":{"isError":true,"content":[{"type":"text","text":"Not here."}]}}\n' "$id"
			;;
		esac
	done
	;;
esac
`

// examined returns a function that runs /doctor's computer use check for a profile with fakeDriver as its built-in driver, the calls
// ComputerUseService answers for it, and that profile's settings. The function's argument is the result fakeDriver gives when asked for
// its health report.
func examined(t *testing.T) (func(result string) []doctor.Finding, *cuserver.Verbs, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(dir, "run"))
	t.Setenv("TERMINAL_ENV", "local")
	t.Setenv("DISPLAY", ":9")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv(cuconfig.DriverCommandEnv, "")
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	pm := packages.New(cfg)
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pm, &sessions.Registry{})
	desktop := botdesktop.New(cfg, tm, browser.New(cfg, pm))
	driver := cua.New(tm, pm, desktop)
	catalog := drivers.Register(&host.Registry, driver)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools", Settings: []config.Setting{
		{Key: toolsconfig.Disabled, Title: "Disabled", About: "Disabled tools.", Default: []string{}}}}})
	cuconfig.Register(cfg, catalog.Options)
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
		host.Close()
		desktop.Close()
		tm.Close()
		cfg.Close()
	})
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(bin, "cua-driver")
	if err := os.WriteFile(program, []byte(fakeDriver), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(cuconfig.DriverCommand, program); err != nil {
		t.Fatal(err)
	}
	registry := &doctor.Registry{}
	verbs := cuserver.NewVerbs(catalog)
	cudoctor.Register(registry, driver, catalog, verbs)
	return func(result string) []doctor.Finding {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "result.json"), []byte(result), 0o644); err != nil {
			t.Fatal(err)
		}
		checks := registry.Checks(cfg)
		if len(checks) != 1 || checks[0].Name != "computeruse.driver" {
			t.Fatalf("Checks() = %+v, want the driver check alone", checks)
		}
		found, err := checks[0].Run(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}, verbs, cfg
}

// keyed returns the finding with key as its key.
func keyed(t *testing.T, found []doctor.Finding, key string) doctor.Finding {
	t.Helper()
	at := slices.IndexFunc(found, func(f doctor.Finding) bool { return f.Key == key })
	if at < 0 {
		t.Fatalf("no finding %q in %+v", key, found)
	}
	return found[at]
}

// TestDoctorSaysWhatEveryDriverCheckFound verifies that /doctor gives a finding for the health report's verdict, for two versions that
// differ and for the Wayland display the checks ran on. It then gives a finding for every check, whether or not it passed, with its status,
// its measurements and its fix. A verdict that a failed check already explains is a note, so the problem counts once.
func TestDoctorSaysWhatEveryDriverCheckFound(t *testing.T) {
	run, _, _ := examined(t)
	t.Setenv("WAYLAND_DISPLAY", "wayland-7")
	found := run(`{"structuredContent":{"schema_version":"1","overall":"degraded","platform":"linux","driver_version":"0.20.9","checks":[` +
		`{"name":"socket","status":"pass","message":"The server listens.","hint":"Nothing to do."},` +
		`{"name":"capture","status":"warn","message":"Captures are slow. Each takes 2 seconds.","hint":"close other apps",` +
		`"data":{"seconds":2,"cached":false}},` +
		`{"name":"input","status":"fail","message":"Input is blocked.","hint":"Allow it."},` +
		`{"name":"session_active","status":"skip","message":"No session runs."},` +
		`{"name":"probe","status":"odd"}]}}`)
	var keys []string
	for _, finding := range found {
		keys = append(keys, finding.Key)
	}
	if want := []string{"verdict", "version", "environment", "socket", "capture", "input", "session_active", "probe"}; !slices.Equal(keys, want) {
		t.Fatalf("findings = %q, want %q", keys, want)
	}
	verdict := keyed(t, found, "verdict")
	if verdict.Status != doctor.Note || verdict.Text != "cua-driver is partially working" ||
		!strings.HasPrefix(verdict.Detail, "cua-driver 0.21.4 on Linux, ") || !strings.HasSuffix(verdict.Detail, "cua-driver") {
		t.Errorf("verdict = %+v, want a note with the program and version the checks ran", verdict)
	}
	version := keyed(t, found, "version")
	if version.Status != doctor.Note || version.Text != "cua-driver and its health report give different versions" ||
		!strings.Contains(version.Detail, "0.21.4") || !strings.Contains(version.Detail, "0.20.9") {
		t.Errorf("version = %+v, want a note with both versions", version)
	}
	environment := keyed(t, found, "environment")
	if environment.Status != doctor.Note || environment.Text != "cua-driver sees a Wayland display" ||
		!strings.Contains(environment.Detail, "Wayland display: wayland-7, X11 display: :9.") {
		t.Errorf("environment = %+v, want a note with both displays", environment)
	}
	for _, want := range []doctor.Finding{
		{Status: doctor.Good, Key: "socket", Text: "cua-driver: The server listens.", Detail: "socket"},
		{Status: doctor.Warn, Key: "capture", Text: "cua-driver: Captures are slow.",
			Detail: "capture, cached false, seconds 2. Captures are slow. Each takes 2 seconds.", Fix: "Close other apps."},
		{Status: doctor.Fail, Key: "input", Text: "cua-driver: Input is blocked.", Detail: "input", Fix: "Allow it."},
		{Status: doctor.Note, Key: "session_active", Text: "cua-driver: No session runs.", Detail: "session_active, skipped"},
		{Status: doctor.Note, Key: "probe", Text: "cua-driver: probe", Detail: "probe, odd"},
	} {
		got := keyed(t, found, want.Key)
		if got.Status != want.Status || got.Text != want.Text || got.Detail != want.Detail || got.Fix != want.Fix || got.Repair != nil {
			t.Errorf("finding %s = %+v, want %+v", want.Key, got, want)
		}
	}
}

// TestDoctorSaysTheDriversVerdict verifies the finding for each verdict in /doctor. A driver that works is good. A verdict that the checks
// do not explain is a warning. A driver without a health report is checked through its other answers, and a note says that. Checks that
// could not run give one finding that says why.
func TestDoctorSaysTheDriversVerdict(t *testing.T) {
	run, _, cfg := examined(t)
	for overall, want := range map[string]doctor.Finding{
		"ok":       {Status: doctor.Good, Text: "cua-driver works"},
		"degraded": {Status: doctor.Warn, Text: "cua-driver is partially working"},
		"failed":   {Status: doctor.Warn, Text: "cua-driver is not working"},
		"resting":  {Status: doctor.Warn, Text: "cua-driver reported the status resting"},
	} {
		found := run(`{"structuredContent":{"schema_version":"1","overall":"` + overall + `","platform":"linux","driver_version":"0.21.4",` +
			`"checks":[]}}`)
		if len(found) != 1 || found[0].Key != "verdict" || found[0].Status != want.Status || found[0].Text != want.Text {
			t.Errorf("findings for the verdict %s = %+v, want only %+v", overall, found, want)
		}
	}
	found := run(`{"isError":true,"content":[{"type":"text","text":"Unknown tool: health_report"}]}`)
	if synthesized := keyed(t, found, "synthesized"); synthesized.Status != doctor.Note ||
		synthesized.Text != "cua-driver did not give a health report, so its other answers were checked" ||
		synthesized.Detail != "Unknown tool: health_report" {
		t.Errorf("finding for a driver without a health report = %+v, want a note with the driver's reason", synthesized)
	}
	if version := keyed(t, found, "binary_version"); version.Status != doctor.Good || version.Text != "cua-driver: cua-driver 0.21.4" {
		t.Errorf("version check of a driver without a health report = %+v, want the version it prints", version)
	}
	if err := os.Remove(filepath.Join(cfg.Dir(), "bin", "cua-driver")); err != nil {
		t.Fatal(err)
	}
	if found := run(`{}`); len(found) != 1 || found[0].Key != "unhealthy" || found[0].Status != doctor.Warn ||
		found[0].Text != "Computer use can't run" || !strings.Contains(found[0].Fix, "Install it with /programs install cua-driver.") {
		t.Errorf("findings without the driver = %+v, want a single finding that says how to install it", found)
	}
}

// TestDoctorRunsNoDriverForAProfileWithoutComputerUse verifies that a profile with the computer_use tool turned off gets one note that
// computer use is off, and that its driver does not run.
func TestDoctorRunsNoDriverForAProfileWithoutComputerUse(t *testing.T) {
	run, _, cfg := examined(t)
	if err := cfg.Set(toolsconfig.Disabled, []string{cutools.Name}); err != nil {
		t.Fatal(err)
	}
	if found := run(`{}`); len(found) != 1 || found[0].Key != "off" || found[0].Status != doctor.Note ||
		found[0].Text != "Computer use is turned off for this profile" {
		t.Errorf("findings = %+v, want one note that computer use is off", found)
	}
}

// TestDoctorAndTheTypedReportSayTheSame verifies that /doctor's findings come from the report ComputerUseService.Doctor returns. Each
// typed check has a finding with its name as the key, and with its status, detail, measurements and fix. The verdict, the versions and the
// reason that the checks could not run agree too.
func TestDoctorAndTheTypedReportSayTheSame(t *testing.T) {
	run, verbs, cfg := examined(t)
	found := run(`{"structuredContent":{"schema_version":"1","overall":"failed","platform":"linux","driver_version":"0.20.9","checks":[` +
		`{"name":"socket","status":"pass","message":"The server listens."},` +
		`{"name":"capture","status":"warn","message":"Captures are slow.","hint":"Close other apps.","data":{"seconds":2}},` +
		`{"name":"input","status":"fail","message":"Input is blocked.","hint":"Allow it.","data":{"blocked":true}},` +
		`{"name":"session_active","status":"skip","message":"No session runs."}]}}`)
	report, err := verbs.Health(t.Context(), cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.GetChecks()) != 4 {
		t.Fatalf("Health() = %v, want the driver's four checks", report)
	}
	statuses := map[computerusev1.CheckStatus]doctor.Status{computerusev1.CheckStatus_CHECK_STATUS_PASS: doctor.Good,
		computerusev1.CheckStatus_CHECK_STATUS_WARN: doctor.Warn, computerusev1.CheckStatus_CHECK_STATUS_FAIL: doctor.Fail,
		computerusev1.CheckStatus_CHECK_STATUS_SKIP: doctor.Note}
	for _, check := range report.GetChecks() {
		finding := keyed(t, found, check.GetName())
		if finding.Status != statuses[check.GetStatus()] || finding.Text != "cua-driver: "+check.GetDetail() || finding.Fix != check.GetFix() {
			t.Errorf("finding %+v and check %v differ, want the same status, detail and fix", finding, check)
		}
		for name, value := range check.GetData() {
			if !strings.Contains(finding.Detail, name+" "+value) {
				t.Errorf("finding %+v leaves out the measurement %s %s of its check", finding, name, value)
			}
		}
	}
	verdict := keyed(t, found, "verdict")
	if report.GetVerdict() != computerusev1.Verdict_VERDICT_FAILED || verdict.Text != "cua-driver is not working" ||
		!strings.Contains(verdict.Detail, report.GetProgramVersion()) || !strings.Contains(verdict.Detail, report.GetProgram()) {
		t.Errorf("verdict finding = %+v and report = %v, want both to say the driver fails, with the same version and program", verdict, report)
	}
	version := keyed(t, found, "version")
	if !report.GetVersionMismatch() || !strings.Contains(version.Detail, report.GetReportVersion()) {
		t.Errorf("version finding = %+v and report = %v, want both to say the versions differ", version, report)
	}
	if err := os.Remove(filepath.Join(cfg.Dir(), "bin", "cua-driver")); err != nil {
		t.Fatal(err)
	}
	found = run(`{}`)
	if report, err = verbs.Health(t.Context(), cfg, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || report.GetVerdict() != computerusev1.Verdict_VERDICT_UNAVAILABLE || len(report.GetFixes()) != 1 ||
		found[0].Fix != report.GetProblem()+" "+report.GetFixes()[0] {
		t.Errorf("findings without the driver = %+v and report = %v, want the same problem and fix", found, report)
	}
}
