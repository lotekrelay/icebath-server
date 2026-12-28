package slash

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	cuconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/cua"
	computerusev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Permission states by their short names.
const (
	stateGranted = computerusev1.PermissionState_PERMISSION_STATE_GRANTED
	stateDenied  = computerusev1.PermissionState_PERMISSION_STATE_DENIED
)

// headline says in one line which driver the profile selected and whether it is ready.
func headline(st *computerusev1.DriverStatus) string {
	switch {
	case st.GetProblem() != "":
		return cua.Sentence(st.GetProblem())
	case !st.GetBuiltin() && st.GetReady():
		return fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it can run.", st.GetTitle(), st.GetName(),
			st.GetExtensionTitle())
	case !st.GetBuiltin():
		return fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it cannot run right now. Check the extension "+
			"with /extensions, or set %s to another driver.", st.GetTitle(), st.GetName(), st.GetExtensionTitle(), cuconfig.Backend)
	case !st.GetSupported():
		return "Computer use does not work on " + cua.System(st.GetPlatform()) + "."
	case st.GetSandboxed():
		return "This profile's sessions run cua-driver inside the profile's sandboxed desktop, which brings its own copy."
	case !st.GetInstalled():
		return "cua-driver is not installed. Install it with /programs install cua-driver, or let /doctor install it."
	}
	program := strings.TrimSpace("cua-driver " + st.GetVersion())
	if st.GetReady() {
		return program + " is installed and ready."
	}
	return program + " is installed but not ready."
}

// statused says what /computer status reports: the selected driver, its program, the facts it tells about itself, and its permissions.
func statused(st *computerusev1.DriverStatus) string {
	lines := []string{headline(st)}
	switch {
	case st.GetProblem() != "":
	case !st.GetBuiltin():
		switch st.GetRunning() {
		case computerusev1.Serving_SERVING_UP:
			lines = append(lines, "The "+st.GetExtensionTitle()+" extension is running.")
		case computerusev1.Serving_SERVING_DOWN:
			lines = append(lines, "The "+st.GetExtensionTitle()+" extension is not running. It starts when a session needs the driver.")
		}
		if version := st.GetVersion(); version != "" {
			lines = append(lines, "Version: "+version)
		}
		lines = append(lines, described(st)...)
	case st.GetSupported() && st.GetInstalled():
		if st.GetSandboxed() {
			lines = append(lines, "The program on the server's computer, which these sessions do not use:")
		}
		lines = append(lines, "Program: "+st.GetProgram())
		if st.GetCustom() {
			lines = append(lines, "The setting "+cuconfig.DriverCommand+" chooses this program, and icebath does not update it.")
		} else {
			lines = append(lines, "icebath installed this program, and /programs update cua-driver updates it.")
		}
		lines = append(lines, described(st)...)
	}
	return strings.Join(lines, "\n")
}

// described says the facts a driver tells about itself, and which of the permissions it needs it has.
func described(st *computerusev1.DriverStatus) []string {
	lines := stated(st.GetFacts())
	p := st.GetPermissions()
	if problem := p.GetProblem(); problem != "" {
		return append(append(lines, "⚠ "+cua.Sentence(problem)), indented(p.GetFixes())...)
	}
	return append(lines, permissions(p)...)
}

// stated returns a line for each fact a driver reports, marked when its state is good, bad or unknown, and a line for the fix when the fact
// has a fix.
func stated(facts []*computerusev1.Fact) []string {
	var lines []string
	for _, fact := range facts {
		said := fact.GetTitle() + ": " + fact.GetValue()
		switch fact.GetState() {
		case computerusev1.FactState_FACT_STATE_GOOD:
			said = "✓ " + said
		case computerusev1.FactState_FACT_STATE_BAD:
			said = "✗ " + said
		case computerusev1.FactState_FACT_STATE_UNKNOWN:
			said = "⚠ " + said
		}
		if lines = append(lines, said); fact.GetFix() != "" {
			lines = append(lines, "  "+fact.GetFix())
		}
	}
	return lines
}

// indented returns steps as lines under the line before them.
func indented(steps []string) []string {
	lines := make([]string, len(steps))
	for i, step := range steps {
		lines[i] = "  " + step
	}
	return lines
}

// reported says what /computer health reports: the verdict, the program and versions the checks ran with, where they ran, and each
// check.
func reported(r *computerusev1.DoctorResponse) string {
	if r.GetVerdict() == computerusev1.Verdict_VERDICT_UNAVAILABLE {
		return unavailable(r)
	}
	lines := []string{verdict(r)}
	if program := r.GetProgram(); program != "" {
		lines = append(lines, "Program: "+program)
	}
	if said := cua.Mismatched(r); said != "" {
		lines = append(lines, "⚠ "+said)
	}
	if said := cua.Placed(r); said != "" {
		lines = append(lines, said)
	}
	if r.GetSynthesized() {
		lines = append(lines, "The driver did not give a health report, so icebath built these checks from its other answers.")
	}
	for _, c := range r.GetChecks() {
		lines = append(lines, checked(c)...)
	}
	return strings.Join(lines, "\n")
}

// verdict says in one line which driver was checked and how it fares.
func verdict(r *computerusev1.DoctorResponse) string {
	who := cua.Who(r)
	switch r.GetVerdict() {
	case computerusev1.Verdict_VERDICT_OK:
		return "✓ " + who + " is working."
	case computerusev1.Verdict_VERDICT_DEGRADED:
		return "⚠ " + who + " is partially working."
	case computerusev1.Verdict_VERDICT_FAILED:
		return "✗ " + who + " is not working."
	}
	if word := r.GetReported(); word != "" {
		return who + " reported the status " + word + "."
	}
	return who + " did not give a verdict."
}

// checked says one check's outcome, with its fix when it failed and the measurements it took.
func checked(c *computerusev1.Check) []string {
	said := c.GetName() + ": " + c.GetDetail()
	switch c.GetStatus() {
	case computerusev1.CheckStatus_CHECK_STATUS_PASS:
		said = "✓ " + said
	case computerusev1.CheckStatus_CHECK_STATUS_WARN:
		said = "⚠ " + said
	case computerusev1.CheckStatus_CHECK_STATUS_FAIL:
		said = "✗ " + said
	case computerusev1.CheckStatus_CHECK_STATUS_SKIP:
		said = "Skipped " + said
	default:
		if word := c.GetReported(); word != "" {
			said = c.GetName() + " (" + word + "): " + c.GetDetail()
		}
	}
	lines := []string{said}
	if fix := c.GetFix(); fix != "" {
		lines = append(lines, "  "+fix)
	}
	data := c.GetData()
	for _, key := range slices.Sorted(maps.Keys(data)) {
		lines = append(lines, "  "+key+": "+data[key])
	}
	return lines
}

// unavailable says why a driver's health checks could not run, and the steps that fix it.
func unavailable(r *computerusev1.DoctorResponse) string {
	lines := []string{"✗ " + cua.Sentence(r.GetProblem())}
	for _, fix := range r.GetFixes() {
		lines = append(lines, "  "+cua.Sentence(fix))
	}
	return strings.Join(lines, "\n")
}

// failing says a driver's overall verdict and each check that did not pass, with its fix.
func failing(r *computerusev1.DoctorResponse) []string {
	if r.GetVerdict() == computerusev1.Verdict_VERDICT_UNAVAILABLE {
		return []string{unavailable(r)}
	}
	lines := []string{verdict(r)}
	for _, c := range r.GetChecks() {
		switch c.GetStatus() {
		case computerusev1.CheckStatus_CHECK_STATUS_PASS, computerusev1.CheckStatus_CHECK_STATUS_SKIP:
		default:
			lines = append(lines, checked(c)...)
		}
	}
	return lines
}

// permitted says what /computer permissions reports: which permissions the driver needs and has, how to get one it lacks, and what the
// driver tells about them.
func permitted(p *computerusev1.DriverPermissions) string {
	var lines []string
	if problem := p.GetProblem(); problem != "" {
		lines = append(append(lines, "⚠ "+cua.Sentence(problem)), indented(p.GetFixes())...)
	} else if len(p.GetPermissions()) == 0 {
		return "The driver does not need any permissions from the server's operating system."
	}
	return strings.Join(slices.Concat(lines, permissions(p), stated(p.GetFacts())), "\n")
}

// permissions says whether the driver has each permission it needs, and how to get one it lacks.
func permissions(p *computerusev1.DriverPermissions) []string {
	var lines []string
	for _, one := range p.GetPermissions() {
		switch one.GetState() {
		case stateGranted:
			lines = append(lines, "✓ "+one.GetTitle()+" is granted.")
		case stateDenied:
			lines = append(lines, "✗ "+one.GetTitle()+" is not granted.")
		default:
			lines = append(lines, "⚠ Whether "+one.GetTitle()+" is granted is unknown.")
		}
		if how := one.GetHow(); how != "" {
			lines = append(lines, "  "+how)
		}
	}
	return lines
}

// granted says the permissions the driver has once a grant request ended.
func granted(p *computerusev1.DriverPermissions) string {
	if p.GetProblem() != "" || len(p.GetPermissions()) == 0 {
		return permitted(p)
	}
	return "The system was asked for the permissions the driver lacked.\n" + permitted(p)
}

// drivered lists the drivers a profile can select, the selected one first, and whether each can run.
func drivered(listed *computerusev1.DriversResponse) string {
	lines := []string{"The selected driver is " + listed.GetSelected() + "."}
	if problem := listed.GetProblem(); problem != "" {
		lines = append(lines, strs.Full(problem))
	}
	for _, d := range listed.GetDrivers() {
		state := "cannot run right now"
		if d.GetAvailable() {
			state = "can run"
		}
		from := "built in"
		if !d.GetBuiltin() {
			from = "from the " + d.GetExtension() + " extension"
		}
		line := fmt.Sprintf("- %s (%s), %s, %s", d.GetTitle(), d.GetName(), from, state)
		if about := strings.TrimSuffix(strings.TrimSpace(d.GetAbout()), "."); about != "" {
			line += ": " + about
		}
		lines = append(lines, line+".")
	}
	return strings.Join(append(lines, "", "The setting "+cuconfig.Backend+" selects the driver."), "\n")
}
