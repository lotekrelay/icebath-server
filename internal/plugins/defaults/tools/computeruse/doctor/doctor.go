package doctor

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/doctor"
	cuconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/drivers"
	cuserver "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/server"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/computeruse/tools"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
	computerusev1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

type checks struct {
	driver  *cua.Driver
	catalog *drivers.Catalog
	// verbs are the calls ComputerUseService answers, whose health report the findings come from.
	verbs *cuserver.Verbs
}

// Register adds the computer use health check to registry, making its findings from the report verbs gives.
func Register(registry *doctor.Registry, driver *cua.Driver, catalog *drivers.Catalog, verbs *cuserver.Verbs) {
	registry.Register(checks{driver: driver, catalog: catalog, verbs: verbs})
}

// Checks lists the computer use driver health check.
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	return []doctor.Check{{Name: "computeruse.driver", Title: "Computer use", Area: doctor.AreaTools, Order: 50, Limit: time.Minute,
		Run: c.health}}
}

// health runs the selected driver's health checks and gives a doctor finding for each one, after one for the verdict. It does not run any
// for a profile that turns computer use off. When the profile's sessions run in its sandboxed desktop, the built-in driver is the copy that
// desktop brings, so the program on the server's computer is not checked. A driver from an extension is checked for whether it can run, and
// its own checks run when it ships them.
func (c checks) health(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if slices.Contains(cfg.GetStringSlice(toolsconfig.Disabled), tools.Name) {
		return []doctor.Finding{{Status: doctor.Note, Text: "Computer use is turned off for this profile", Key: "off"}}, nil
	}
	if drivers.Selected(cfg) == cuconfig.Cua && cua.Supported() && c.driver.Desktop.InSandbox(cfg) {
		return []doctor.Finding{{Status: doctor.Good, Text: "cua-driver runs inside this profile's sandboxed desktop"}}, nil
	}
	d, err := c.catalog.Active(cfg)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Computer use can't run", Detail: strs.Opening(err.Error()), Key: "driver",
			Fix: strs.Full(err.Error())}}, nil
	case !d.Builtin() && !d.Available(ctx, cfg):
		return []doctor.Finding{{Status: doctor.Warn, Text: "The " + d.Title + " driver cannot run", Key: "driver",
			Fix: "Check the " + d.From + " extension with /extensions, or set " + cuconfig.Backend + " to another driver."}}, nil
	}
	report, err := c.verbs.Health(ctx, cfg, nil, nil)
	if err != nil {
		return nil, err
	}
	if d.Doctor == nil {
		return reached(report), nil
	}
	return findings(d.Title, report), nil
}

// reached is the finding for a driver without health checks of its own, made from the one check its report has: whether it can run.
func reached(report *computerusev1.DoctorResponse) []doctor.Finding {
	var out []doctor.Finding
	for _, check := range report.GetChecks() {
		finding := doctor.Finding{Status: doctor.Good, Text: strings.TrimSuffix(check.GetDetail(), ".")}
		if check.GetStatus() != computerusev1.CheckStatus_CHECK_STATUS_PASS {
			finding.Status, finding.Key, finding.Fix = doctor.Warn, "driver", check.GetFix()
		}
		out = append(out, finding)
	}
	return out
}

// findings turns a driver's health report into doctor findings. The first says whether the driver works, and the next ones give the
// report's other facts. After them comes one for each check, whether or not it passed, in the order the driver ran them. When the checks
// could not run, the report becomes one finding. driver is how the finding text refers to the driver.
func findings(driver string, report *computerusev1.DoctorResponse) []doctor.Finding {
	if report.GetVerdict() == computerusev1.Verdict_VERDICT_UNAVAILABLE {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Computer use can't run", Detail: strs.Opening(report.GetProblem()), Key: "unhealthy",
			Fix: join(append([]string{report.GetProblem()}, report.GetFixes()...))}}
	}
	var facts, out []doctor.Finding
	if said := cua.Mismatched(report); said != "" {
		facts = append(facts, doctor.Finding{Status: doctor.Note, Text: driver + " and its health report give different versions", Detail: said,
			Key: "version"})
	}
	if said := cua.Placed(report); said != "" {
		facts = append(facts, doctor.Finding{Status: doctor.Note, Text: driver + " sees a Wayland display", Detail: said,
			Key: "environment"})
	}
	if report.GetSynthesized() {
		facts = append(facts, doctor.Finding{Status: doctor.Note, Text: driver + " did not give a health report, so its other answers were checked",
			Detail: report.GetSynthesizedReason(), Key: "synthesized"})
	}
	wrong := false
	for _, check := range report.GetChecks() {
		finding := finding(driver, check)
		wrong = wrong || finding.Wrong()
		out = append(out, finding)
	}
	return slices.Concat([]doctor.Finding{verdict(driver, report, wrong)}, facts, out)
}

// verdict is the finding that says whether the driver works, with the program and the version the checks ran. A driver that works in part
// or not at all is a warning only when no check says what is wrong, so the report counts each problem once.
func verdict(driver string, report *computerusev1.DoctorResponse, wrong bool) doctor.Finding {
	detail := cua.Who(report)
	if program := report.GetProgram(); program != "" {
		detail += ", " + program
	}
	out := doctor.Finding{Status: doctor.Warn, Detail: detail, Key: "verdict"}
	switch report.GetVerdict() {
	case computerusev1.Verdict_VERDICT_OK:
		out.Status, out.Text = doctor.Good, driver+" works"
		return out
	case computerusev1.Verdict_VERDICT_DEGRADED:
		out.Text = driver + " is partially working"
	case computerusev1.Verdict_VERDICT_FAILED:
		out.Text = driver + " is not working"
	default:
		out.Text = driver + " did not say whether it works"
		if word := report.GetReported(); word != "" {
			out.Text = driver + " reported the status " + word
		}
	}
	if wrong {
		out.Status = doctor.Note
	}
	return out
}

// finding is the doctor finding for one health check: its outcome, what it found, its name and the measurements it took.
func finding(driver string, check *computerusev1.Check) doctor.Finding {
	out := doctor.Finding{Status: doctor.Note, Text: driver + ": " + cmp.Or(strs.Opening(check.GetDetail()), check.GetName()),
		Detail: check.GetName(), Key: check.GetName()}
	switch check.GetStatus() {
	case computerusev1.CheckStatus_CHECK_STATUS_PASS:
		out.Status = doctor.Good
	case computerusev1.CheckStatus_CHECK_STATUS_WARN:
		out.Status = doctor.Warn
	case computerusev1.CheckStatus_CHECK_STATUS_FAIL:
		out.Status = doctor.Fail
	case computerusev1.CheckStatus_CHECK_STATUS_SKIP:
		out.Detail += ", skipped"
	default:
		if word := check.GetReported(); word != "" {
			out.Detail += ", " + word
		}
	}
	data := check.GetData()
	for _, key := range slices.Sorted(maps.Keys(data)) {
		out.Detail += ", " + key + " " + data[key]
	}
	if whole := strs.Line(check.GetDetail()); whole != strs.Opening(whole) {
		out.Detail += ". " + whole
	}
	if out.Status != doctor.Good {
		out.Fix = cua.Sentence(check.GetFix())
	}
	return out
}

// join writes sentences as one text, each a whole sentence, separated by single spaces.
func join(sentences []string) string {
	var out []string
	for _, sentence := range sentences {
		if sentence = cua.Sentence(sentence); sentence != "" {
			out = append(out, sentence)
		}
	}
	return strings.Join(out, " ")
}
