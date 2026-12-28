package cua

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/config"
	computerusev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/proc"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Permission and fact states by their short names.
const (
	stateGranted = computerusev1.PermissionState_PERMISSION_STATE_GRANTED
	stateDenied  = computerusev1.PermissionState_PERMISSION_STATE_DENIED
	stateUnknown = computerusev1.PermissionState_PERMISSION_STATE_UNKNOWN
	factGood     = computerusev1.FactState_FACT_STATE_GOOD
	factBad      = computerusev1.FactState_FACT_STATE_BAD
	factUnknown  = computerusev1.FactState_FACT_STATE_UNKNOWN
)

// Names of the macOS privacy permissions cua-driver needs, spelled the way its permission status spells them.
const (
	accessibility   = "accessibility"
	screenRecording = "screen_recording"
)

// System returns the product name for the operating system GOOS names, such as "macOS" for "darwin".
func System(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	case "freebsd":
		return "FreeBSD"
	}
	return goos
}

// Sentence writes text as a whole sentence that starts with a capital letter, except that a sentence starting with the program name
// cua-driver keeps it in lower case, the way the program writes its name.
func Sentence(text string) string {
	if strings.HasPrefix(strings.TrimSpace(text), "cua-driver") {
		return strs.Sentence(text)
	}
	return strs.Full(text)
}

// firstLine returns the first non-empty trimmed line of text.
func firstLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			return s
		}
	}
	return ""
}

// tcc maps permission fields to their macOS TCC service names.
var tcc = []struct{ field, service string }{{accessibility, "Accessibility"}, {screenRecording, "ScreenCapture"}}

// staleGrantHint returns reset instructions when System Settings grants belong to an older driver signature.
func staleGrantHint(missing ...string) string {
	var resets []string
	for _, f := range missing {
		for _, row := range tcc {
			if row.field == f {
				resets = append(resets, "tccutil reset "+row.service+" "+bundleID)
			}
		}
	}
	if len(resets) == 0 {
		return ""
	}
	return "If System Settings already shows CuaDriver enabled, that grant belongs to an older driver build. Run " +
		strings.Join(resets, " && ") + ", then run /computer grant."
}

// minimum returns the minimum cua-driver version the runtime contract accepts, such as "0.20.0".
func minimum() string {
	return fmt.Sprintf("%d.%d.%d", contractMin[0], contractMin[1], contractMin[2])
}

// versionOf returns the first x.y.z version in what a program printed, or its first line when no version appears.
func versionOf(text string) string {
	text = strings.TrimSpace(text)
	if m := versionRe().FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return firstLine(text)
}

// Status reports the built-in driver on the server's computer: whether the operating system supports it, where its program is, the
// version the program reports, whether its servers answer, its macOS privacy permissions, and whether it is ready. Its facts are whether
// the program meets icebath's runtime contract, the server on the default socket and the background services.
func (d *Driver) Status(ctx context.Context, cfg *config.Config) (*computerusev1.DriverStatus, error) {
	st := &computerusev1.DriverStatus{Name: cuconfig.Cua, Title: "cua-driver", Builtin: true, Platform: runtime.GOOS,
		Supported: Supported(), Doctor: true, Sandboxed: d.Desktop.InSandbox(cfg)}
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, err
	}
	if st.Installed = binary != ""; st.Installed {
		if err := d.program(ctx, cfg, binary, st); err != nil {
			return nil, err
		}
	}
	// A sandboxed desktop brings its own cua-driver, so the profile's sessions need nothing of the program on the server's computer.
	st.Ready = st.Supported && (st.Sandboxed || st.Ready)
	return st, nil
}

// program fills st with what the program at binary reports: where it is and who updates it, its version and runtime contract, whether
// its servers answer, its macOS privacy permissions, and whether it is ready.
func (d *Driver) program(ctx context.Context, cfg *config.Config, binary string, st *computerusev1.DriverStatus) error {
	st.Program, st.Custom = d.Shown(cfg, binary), d.Override(cfg) != ""
	c, err := d.Contract(ctx, cfg, binary)
	if err != nil {
		return err
	}
	st.Facts = append(st.Facts, contractFact(c.Ready, c.Reason, st.Custom))
	if st.Version = c.Version; st.Version == "" {
		st.Version = d.version(ctx, cfg, binary)
	}
	// Each socket is asked once, so a service on the default socket shares the answer that running reports.
	answers := map[string]computerusev1.Serving{}
	answer := func(socket string) computerusev1.Serving {
		state, asked := answers[socket]
		if !asked {
			state = d.serving(ctx, cfg, binary, socket)
			answers[socket] = state
		}
		return state
	}
	st.Running, st.Permissions = answer(""), d.permissions(ctx, cfg, binary)
	st.Facts = append(st.Facts, serverFact(st.Running))
	st.Ready = c.Ready && st.GetPermissions().GetProblem() == "" && granted(st.GetPermissions())
	if !linux {
		return nil
	}
	for _, u := range units("") {
		if !u.serve {
			continue
		}
		state := answer(u.socket)
		st.Facts = append(st.Facts, serviceFact(u, state))
		st.Ready = st.Ready && state != computerusev1.Serving_SERVING_DOWN
	}
	return nil
}

// contractFact says whether the program meets icebath's runtime contract: a version icebath supports and every command option icebath uses.
// custom is true when the settings choose the program.
func contractFact(met bool, reason string, custom bool) *computerusev1.Fact {
	fact := &computerusev1.Fact{Name: "contract", Title: "Runtime contract", Value: "Met. It needs cua-driver " + minimum() + " or newer.",
		State: factGood}
	if met {
		return fact
	}
	fact.Value, fact.State = "Not met. "+strs.Full(cmp.Or(reason, "missing required capabilities")), factBad
	if fact.Fix = "Run /programs update cua-driver, or /programs check cua-driver to reinstall it."; custom {
		fact.Fix = "Update the program " + cuconfig.DriverCommand + " chooses, or clear that setting and install cua-driver with " +
			"/programs install cua-driver."
	}
	return fact
}

// serverFact says whether a cua-driver server runs on the driver's default socket.
func serverFact(state computerusev1.Serving) *computerusev1.Fact {
	fact := &computerusev1.Fact{Name: "server", Title: "Server on the default socket", Value: "Not running"}
	switch state {
	case computerusev1.Serving_SERVING_UP:
		fact.Value, fact.State = "Running", factGood
	case computerusev1.Serving_SERVING_UNKNOWN:
		fact.Value, fact.State = "Unknown", factUnknown
	}
	return fact
}

// serviceFact says whether the cua-driver server that background service u runs answers, and how to check one that does not.
func serviceFact(u unit, state computerusev1.Serving) *computerusev1.Fact {
	where := cmp.Or(u.socket, "the default socket")
	fact := &computerusev1.Fact{Name: "service " + u.unit, Title: "Background service " + u.unit}
	switch state {
	case computerusev1.Serving_SERVING_UP:
		fact.Value, fact.State = "Answers on "+where, factGood
	case computerusev1.Serving_SERVING_DOWN:
		fact.Value, fact.State = "Does not answer on "+where, factBad
		if fact.Fix = "It starts when you sign in, from " + u.path + "."; strings.HasSuffix(u.unit, ".service") {
			fact.Fix = "Check it with systemctl --user status " + u.unit + ". Reinstalling the driver does not start this service."
		}
	default:
		fact.Value, fact.State = "Unknown whether it answers on "+where, factUnknown
	}
	return fact
}

// serving reports whether a cua-driver server answers on socket, or on the driver's default socket when socket is empty, by asking the
// driver's own status command.
func (d *Driver) serving(ctx context.Context, cfg *config.Config, binary, socket string) computerusev1.Serving {
	args := []string{"status"}
	if socket != "" {
		args = append(args, "--socket", socket)
	}
	out, err := d.run(ctx, cfg, binary, 3*time.Second, args...)
	switch {
	case err != nil:
		return computerusev1.Serving_SERVING_UNKNOWN
	case out.code == 0:
		return computerusev1.Serving_SERVING_UP
	case strings.Contains(strings.ToLower(out.stdout+"\n"+out.stderr), "not running"):
		return computerusev1.Serving_SERVING_DOWN
	}
	return computerusev1.Serving_SERVING_UNKNOWN
}

// version returns the version the program at binary prints, or empty when the command fails.
func (d *Driver) version(ctx context.Context, cfg *config.Config, binary string) string {
	out, err := d.run(ctx, cfg, binary, 5*time.Second, "--version")
	if err != nil || out.code != 0 {
		return ""
	}
	return versionOf(out.stdout + out.stderr)
}

// Permissions reports whether CuaDriver has the macOS Accessibility and Screen Recording permissions, from the driver's own permission
// status, and asks for nothing. Linux and Windows have neither permission.
func (d *Driver) Permissions(ctx context.Context, cfg *config.Config) (*computerusev1.DriverPermissions, error) {
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, err
	}
	return d.permissions(ctx, cfg, binary), nil
}

// permissions reads the permission status the program at binary reports, where binary is empty when the driver is not installed.
func (d *Driver) permissions(ctx context.Context, cfg *config.Config, binary string) *computerusev1.DriverPermissions {
	p := &computerusev1.DriverPermissions{Driver: cuconfig.Cua}
	if !darwin {
		return p
	}
	readGrants(p, nil)
	if binary == "" {
		p.Problem, p.Fixes = "cua-driver is not installed.", []string{"Install it with /programs install cua-driver."}
		return p
	}
	out, err := d.run(ctx, cfg, binary, 10*time.Second, "permissions", "status", "--json")
	if _, timedOut := errors.AsType[*timeoutError](err); timedOut {
		p.Problem = "cua-driver ran out of time reporting its permissions."
		return p
	}
	if err != nil {
		p.Problem = "Could not read the permissions from cua-driver. " + strs.Full(err.Error())
		return p
	}
	status := object(out.stdout)
	if status == nil {
		p.Problem = "cua-driver did not report its permissions."
		if said := strs.Last(out.stderr); said != "" {
			p.Problem += " It said: " + strs.Full(said)
		}
		return p
	}
	readGrants(p, status)
	return p
}

// readGrants takes the permission states from the driver's permission status, with how to get each one that is missing, and as facts
// whether macOS lets the driver capture windows, the app the grants belong to and where the driver read them. A nil status leaves every
// state unknown.
func readGrants(p *computerusev1.DriverPermissions, status map[string]any) {
	p.Permissions = []*computerusev1.Permission{
		{Name: accessibility, Title: "Accessibility", About: "Lets the driver read and operate the controls in other apps."},
		{Name: screenRecording, Title: "Screen Recording", About: "Lets the driver capture windows."},
	}
	for _, one := range p.Permissions {
		one.State, one.Grantable = stateOf(status[one.Name]), true
		if one.State == stateDenied {
			one.How = strings.TrimSpace("Ask macOS for it with /computer grant " + one.Name + ". " + staleGrantHint(one.Name))
		}
	}
	p.Facts = []*computerusev1.Fact{{Name: "app", Title: "App the grants belong to", Value: bundleID}}
	// macOS can refuse captures while the grant shows as given, until the driver restarts.
	if p.Permissions[1].State == stateGranted {
		switch stateOf(status["screen_recording_capturable"]) {
		case stateGranted:
			p.Facts = append(p.Facts, &computerusev1.Fact{Name: "capture", Title: "Window capture", Value: "Allowed by macOS", State: factGood})
		case stateDenied:
			p.Facts = append(p.Facts, &computerusev1.Fact{Name: "capture", Title: "Window capture",
				Value: "Refused by macOS even though Screen Recording is granted", State: factBad,
				Fix: "Restart CuaDriver, or grant Screen Recording again in System Settings."})
		}
	}
	source, _ := status["source"].(map[string]any)
	for _, key := range slices.Sorted(maps.Keys(source)) {
		if source[key] != nil {
			p.Facts = append(p.Facts, &computerusev1.Fact{Name: "source " + key, Title: "Source " + key, Value: word(source[key])})
		}
	}
}

// granted reports whether the driver has every permission p lists.
func granted(p *computerusev1.DriverPermissions) bool {
	return !slices.ContainsFunc(p.GetPermissions(), func(one *computerusev1.Permission) bool { return one.GetState() != stateGranted })
}

// stateOf returns the state of a permission the driver reported as true or false, or unknown when it reported nothing.
func stateOf(v any) computerusev1.PermissionState {
	granted, ok := v.(bool)
	switch {
	case !ok:
		return stateUnknown
	case granted:
		return stateGranted
	}
	return stateDenied
}

// Grant asks macOS for each Accessibility and Screen Recording permission CuaDriver lacks, through the driver's own grant command, which
// makes macOS show its prompt on the server's computer. The command asks for every missing permission, whichever one was named. It then
// reports the permissions the driver has once the command ends. Linux and Windows have neither permission, so nothing is asked there.
func (d *Driver) Grant(ctx context.Context, cfg *config.Config, _ string) (*computerusev1.DriverPermissions, error) {
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, err
	}
	if !darwin || binary == "" {
		return d.permissions(ctx, cfg, binary), nil
	}
	said := &tail{}
	cmd := exec.CommandContext(ctx, binary, "permissions", "grant")
	cmd.Env, cmd.Stdout, cmd.Stderr = proc.Environ(d.Env(cfg)), said, said
	ran := cmd.Run()
	// A tail keeps a line back until its line break comes, and the driver's last line may have none.
	fmt.Fprintln(said)
	p := d.permissions(ctx, cfg, binary)
	if ran == nil || p.GetProblem() != "" {
		return p, nil
	}
	exit, exited := errors.AsType[*exec.ExitError](ran)
	switch {
	case !exited:
		p.Problem = "Could not run cua-driver to ask for the permissions. " + strs.Full(ran.Error())
	case !granted(p):
		p.Problem = fmt.Sprintf("cua-driver ended the request with exit code %d.", proc.ExitCode(exit.ProcessState))
		if lines := said.last(3); len(lines) > 0 {
			p.Problem += " It said: " + strs.Full(strings.Join(lines, " / "))
		}
	}
	return p, nil
}
