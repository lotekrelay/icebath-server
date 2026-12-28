package server

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath-server/v2/internal/browser"
	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath-server/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	cuconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
	computerusev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
)

// TestGrantSentAgainAnswersAsTheFirst verifies that ComputerUseService.Grant sent again with the request ID of an earlier request gets
// that request's answer without asking again, also after the profile selected another driver, and that another request ID, or none,
// asks again and answers for the driver selected now.
func TestGrantSentAgainAnswersAsTheFirst(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	pk := packages.New(cfg)
	ex := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pk, &sessions.Registry{})
	driver := cua.New(tm, pk, nil)
	catalog := drivers.Register(&ex.Registry, driver)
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
		ex.Close()
		tm.Close()
		cfg.Close()
	})
	// A catalog address nothing answers keeps the profile's extensions offline.
	if err := cfg.Set(extensionsconfig.CatalogURL, "https://127.0.0.1:1/catalog.json"); err != nil {
		t.Fatal(err)
	}
	svc := &service{config: cfg, verbs: NewVerbs(catalog)}
	grant := func(id string) (*computerusev1.DriverPermissions, error) {
		return svc.Grant(context.Background(), &computerusev1.GrantRequest{RequestId: id})
	}
	// No request reaches the built-in driver, which would ask the system: every one names a driver no extension provides, and the
	// answer says which, so an answer kept from the first request is told from one made for the driver selected since.
	if err := cfg.Set(cuconfig.Backend, "remote-desk"); err != nil {
		t.Fatal(err)
	}
	first, err := grant("request-a")
	if err != nil || first.GetDriver() != "remote-desk" || first.GetProblem() == "" {
		t.Fatalf("the first grant = %v, %v, want the answer for the driver remote-desk", first, err)
	}
	if err := cfg.Set(cuconfig.Backend, "other-desk"); err != nil {
		t.Fatal(err)
	}
	again, err := grant("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the grant sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		other, err := grant(id)
		if err != nil || other.GetDriver() != "other-desk" || other.GetProblem() == "" {
			t.Errorf("the grant with request ID %q = %v, %v, want it asked again for the driver selected now", id, other, err)
		}
	}
}

// fakeDriver is a cua-driver program that prints its version, saves each request for its health report beside it as asked.json, and
// answers it with the result saved there as result.json. It answers a request for any other tool with an error.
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
			printf '%s' "$line" > "$(dirname "$0")/asked.json"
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

// examined returns a function that calls ComputerUseService.Doctor for a profile with fakeDriver as its built-in driver, that profile's
// settings, and the folder that holds fakeDriver. The function's first argument is the result fakeDriver gives when asked for its health
// report.
func examined(t *testing.T) (func(result string, request *computerusev1.DoctorRequest) *computerusev1.DoctorResponse, *config.Config, string) {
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
	pk := packages.New(cfg)
	ex := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pk, &sessions.Registry{})
	desktop := botdesktop.New(cfg, tm, browser.New(cfg, pk))
	catalog := drivers.Register(&ex.Registry, cua.New(tm, pk, desktop))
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
		ex.Close()
		desktop.Close()
		tm.Close()
		cfg.Close()
	})
	// A catalog address nothing answers keeps the profile's extensions offline.
	if err := cfg.Set(extensionsconfig.CatalogURL, "https://127.0.0.1:1/catalog.json"); err != nil {
		t.Fatal(err)
	}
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
	services := connect.NewServer()
	(&service{config: cfg, verbs: NewVerbs(catalog)}).Mount(services)
	client := computerusev1connect.NewComputerUseServiceClient(connect.NewClient(connectinprocess.New(services)))
	return func(result string, request *computerusev1.DoctorRequest) *computerusev1.DoctorResponse {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "result.json"), []byte(result), 0o644); err != nil {
			t.Fatal(err)
		}
		report, err := client.Doctor(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}, cfg, bin
}

// named returns the names of a report's checks in order.
func named(report *computerusev1.DoctorResponse) []string {
	var names []string
	for _, check := range report.GetChecks() {
		names = append(names, check.GetName())
	}
	return names
}

// TestDoctorReturnsTheTypedReport verifies that ComputerUseService.Doctor returns the driver's whole report in typed fields: the verdict
// with the driver's word, every check with its status, word, detail, fix and measurements, the platform, the program, its two versions and
// their mismatch, and the displays the checks ran on.
func TestDoctorReturnsTheTypedReport(t *testing.T) {
	doctor, cfg, _ := examined(t)
	t.Setenv("WAYLAND_DISPLAY", "wayland-7")
	if err := cfg.Set(cuconfig.NativeWayland, true); err != nil {
		t.Fatal(err)
	}
	got := doctor(`{"structuredContent":{"schema_version":"1","overall":"degraded","platform":"linux","driver_version":"0.20.9","checks":[`+
		`{"name":"socket","status":"pass","message":"The server listens."},`+
		`{"name":"capture","status":"warn","message":"Captures are slow.","hint":"Close other apps.","data":{"seconds":2,"cached":false}},`+
		`{"name":"input","status":"fail","message":"Input is blocked.","hint":"Allow it."},`+
		`{"name":"session_active","status":"skip","message":"No session runs."},`+
		`{"name":"probe","status":"odd","message":"Unclear."}]}}`, &computerusev1.DoctorRequest{Profile: "default"})
	if filepath.Base(got.GetProgram()) != "cua-driver" {
		t.Errorf("program = %q, want the path to cua-driver", got.GetProgram())
	}
	want := &computerusev1.DoctorResponse{Driver: cuconfig.Cua, Verdict: computerusev1.Verdict_VERDICT_DEGRADED, Reported: "degraded",
		Platform: "linux", ProgramVersion: "0.21.4", ReportVersion: "0.20.9", VersionMismatch: true, Program: got.GetProgram(),
		Environment: &computerusev1.Environment{WaylandDisplay: "wayland-7", X11Display: ":9", NativeWayland: runtime.GOOS == "linux"},
		Checks: []*computerusev1.Check{
			{Name: "socket", Status: computerusev1.CheckStatus_CHECK_STATUS_PASS, Reported: "pass", Detail: "The server listens."},
			{Name: "capture", Status: computerusev1.CheckStatus_CHECK_STATUS_WARN, Reported: "warn", Detail: "Captures are slow.",
				Fix: "Close other apps.", Data: map[string]string{"seconds": "2", "cached": "false"}},
			{Name: "input", Status: computerusev1.CheckStatus_CHECK_STATUS_FAIL, Reported: "fail", Detail: "Input is blocked.", Fix: "Allow it."},
			{Name: "session_active", Status: computerusev1.CheckStatus_CHECK_STATUS_SKIP, Reported: "skip", Detail: "No session runs."},
			{Name: "probe", Reported: "odd", Detail: "Unclear."},
		}}
	if !proto.Equal(got, want) {
		t.Errorf("Doctor() = %v, want %v", got, want)
	}
}

// TestDoctorRunsTheChecksTheRequestChooses verifies that include and skip reach the driver, and that they also limit icebath's own service
// checks and the checks built for a driver without a health report. The verdict of a built report comes from the checks left, and a report
// with none left has no verdict.
func TestDoctorRunsTheChecksTheRequestChooses(t *testing.T) {
	doctor, cfg, bin := examined(t)
	// The service runs a removed version of the driver, and its server answers.
	units := filepath.Join(cfg.Dir(), ".config", "systemd", "user")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	unit := "[Service]\nExecStart=" + filepath.Join(cfg.Dir(), "packages", "releases", "0.1.0", "cua-driver") + " serve\n"
	if err := os.WriteFile(filepath.Join(units, "cua-driver.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	// Only Linux has service checks.
	served := func(names ...string) []string {
		if runtime.GOOS != "linux" {
			return nil
		}
		return names
	}
	healthy := `{"structuredContent":{"schema_version":"1","overall":"ok","platform":"linux","driver_version":"0.21.4","checks":[` +
		`{"name":"socket","status":"pass","message":"The server listens."}]}}`
	every := doctor(healthy, &computerusev1.DoctorRequest{})
	if want := append([]string{"socket"}, served("service file cua-driver.service", "service cua-driver.service")...); !slices.Equal(named(every), want) {
		t.Errorf("checks without a filter = %q, want %q", named(every), want)
	}
	chosen := doctor(healthy, &computerusev1.DoctorRequest{Include: []string{"socket", "service cua-driver.service"}, Skip: []string{"capture"}})
	if want := append([]string{"socket"}, served("service cua-driver.service")...); !slices.Equal(named(chosen), want) ||
		chosen.GetVerdict() != computerusev1.Verdict_VERDICT_OK {
		t.Errorf("chosen checks = %q with verdict %v, want %q and a driver that works", named(chosen), chosen.GetVerdict(), want)
	}
	asked, err := os.ReadFile(filepath.Join(bin, "asked.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"include":["socket","service cua-driver.service"]`, `"skip":["capture"]`} {
		if !strings.Contains(string(asked), want) {
			t.Errorf("the driver was asked %s, want %s in it", asked, want)
		}
	}
	refused := `{"isError":true,"content":[{"type":"text","text":"Unknown tool: health_report"}]}`
	built := doctor(refused, &computerusev1.DoctorRequest{Include: []string{"binary_version", "ax_capability"}, Skip: []string{"ax_capability"}})
	if !slices.Equal(named(built), []string{"binary_version"}) || built.GetVerdict() != computerusev1.Verdict_VERDICT_OK ||
		!built.GetSynthesized() || built.GetSynthesizedReason() != "Unknown tool: health_report" {
		t.Errorf("Doctor() for a driver without a health report = %v, want only its version check, passed, and the driver's reason", built)
	}
	failing := doctor(refused, &computerusev1.DoctorRequest{Include: []string{"ax_capability"}})
	if !slices.Equal(named(failing), []string{"ax_capability"}) || failing.GetVerdict() != computerusev1.Verdict_VERDICT_DEGRADED {
		t.Errorf("Doctor() for the failed check alone = %v, want it with a degraded verdict", failing)
	}
	if none := doctor(refused, &computerusev1.DoctorRequest{Include: []string{"absent"}}); len(none.GetChecks()) != 0 ||
		none.GetVerdict() != computerusev1.Verdict_VERDICT_UNSPECIFIED {
		t.Errorf("Doctor() for a check the driver does not have = %v, want no checks and no verdict", none)
	}
}

// TestDoctorGivesTheVerdict verifies the verdict for each word a driver gives, with an unknown word kept, and the unavailable verdict with
// its problem and fixes when the driver is not installed or no extension brings the selected one.
func TestDoctorGivesTheVerdict(t *testing.T) {
	doctor, cfg, bin := examined(t)
	for word, want := range map[string]computerusev1.Verdict{"ok": computerusev1.Verdict_VERDICT_OK,
		"degraded": computerusev1.Verdict_VERDICT_DEGRADED, "failed": computerusev1.Verdict_VERDICT_FAILED,
		"resting": computerusev1.Verdict_VERDICT_UNSPECIFIED} {
		got := doctor(`{"structuredContent":{"schema_version":"1","overall":"`+word+`","platform":"linux","driver_version":"0.21.4","checks":[]}}`,
			&computerusev1.DoctorRequest{})
		if got.GetVerdict() != want || got.GetReported() != word || got.GetVersionMismatch() || got.GetEnvironment() != nil {
			t.Errorf("Doctor() for the word %s = %v, want the verdict %v, one version and no Wayland display", word, got, want)
		}
	}
	if err := os.Remove(filepath.Join(bin, "cua-driver")); err != nil {
		t.Fatal(err)
	}
	missing := &computerusev1.DoctorResponse{Driver: cuconfig.Cua, Verdict: computerusev1.Verdict_VERDICT_UNAVAILABLE,
		Problem: "cua-driver is not installed on PATH or in standard package locations.",
		Fixes:   []string{"Install it with /programs install cua-driver."}}
	if got := doctor(`{}`, &computerusev1.DoctorRequest{}); !proto.Equal(got, missing) {
		t.Errorf("Doctor() without the program = %v, want %v", got, missing)
	}
	if err := cfg.Set(cuconfig.Backend, "remote-desk"); err != nil {
		t.Fatal(err)
	}
	if got := doctor(`{}`, &computerusev1.DoctorRequest{}); got.GetDriver() != "remote-desk" ||
		got.GetVerdict() != computerusev1.Verdict_VERDICT_UNAVAILABLE || !strings.Contains(got.GetProblem(), `"remote-desk" is not installed`) {
		t.Errorf("Doctor() for a driver no extension brings = %v, want it unavailable with the reason", got)
	}
}

// TestDoctorChecksWhetherAnExtensionDriverCanRun verifies the report for a driver an extension provides without checks: one check named
// available that says whether the driver can run, which include and skip can leave out.
func TestDoctorChecksWhetherAnExtensionDriverCanRun(t *testing.T) {
	runs := false
	d := drivers.Driver{Name: "acme", Title: "Acme", Extension: "acme", From: "Acme Desktop",
		Available: func(context.Context, *config.Config) bool { return runs }}
	down := reach(t.Context(), nil, d, nil, nil)
	if down.GetVerdict() != computerusev1.Verdict_VERDICT_FAILED || !slices.Equal(named(down), []string{"available"}) ||
		down.GetChecks()[0].GetStatus() != computerusev1.CheckStatus_CHECK_STATUS_FAIL || !strings.Contains(down.GetChecks()[0].GetFix(), "/extensions") {
		t.Errorf("report for a driver that cannot run = %v, want its one check failed with a fix", down)
	}
	runs = true
	up := reach(t.Context(), nil, d, []string{"available"}, nil)
	if up.GetVerdict() != computerusev1.Verdict_VERDICT_OK || !slices.Equal(named(up), []string{"available"}) ||
		up.GetChecks()[0].GetStatus() != computerusev1.CheckStatus_CHECK_STATUS_PASS {
		t.Errorf("report for a driver that can run = %v, want its one check passed", up)
	}
	for _, left := range []*computerusev1.DoctorResponse{reach(t.Context(), nil, d, []string{"socket"}, nil),
		reach(t.Context(), nil, d, nil, []string{"available"})} {
		if len(left.GetChecks()) != 0 || left.GetVerdict() != computerusev1.Verdict_VERDICT_UNSPECIFIED {
			t.Errorf("report without the check = %v, want no checks and no verdict", left)
		}
	}
}

// TestOnlyGrantLowersAProtection verifies that Grant alone needs protections:lower. Doctor only reads, so no guard holds it.
func TestOnlyGrantLowersAProtection(t *testing.T) {
	want := map[string]string{computerusev1connect.ComputerUseServiceGrantProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Errorf("Guards() = %v, want %v", got, want)
	}
}
