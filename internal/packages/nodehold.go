package packages

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
)

// pnpmNoMature is pnpm's error code when the minimum release age refused every version a request matches.
const pnpmNoMature = "ERR_PNPM_NO_MATURE_MATCHING_VERSION"

// pnpmViolation matches the lines of pnpm's refusal that name each too-young version.
var pnpmViolation = lazyRegexp(`(?m)^\s+(\S+@\S+) was published at `)

// nodeHold checks a finished npm install against the minimum release age when a release age exception widened that install. The check finds
// everything else younger than the hold that came in with the exempt version.
type nodeHold struct {
	tree   string
	cutoff time.Time
}

// holdNode prepares an npm install of specs into the new folder tree under the profile's minimum release age. It returns the --before
// argument for the install, or nil when the hold is off. When a release age exception lists one of specs at an exact version younger than
// that age, it also returns the nodeHold that checks the finished install, and nil otherwise. npm applies one date to the whole resolution.
// The date is then just past the newest such version's publish time, and check returns anything else younger than the hold that came in
// with it.
func holdNode(ctx context.Context, cfg *config.Config, runner *Runner, npm, tree string, specs []string) ([]string, *nodeHold) {
	cutoff := releaseCutoff(cfg, time.Now())
	if cutoff.IsZero() {
		return nil, nil
	}
	before := cutoff
	for _, spec := range specs {
		e, ok := parseExemption(spec)
		if !ok || len(e.versions) != 1 || !exempt(cfg, e.name, e.versions[0]) {
			continue
		}
		times, err := publishTimes(ctx, runner, npm, tree, e.name)
		if err != nil {
			continue
		}
		if at, ok := times[e.versions[0]]; ok && at.After(before) {
			before = at.Add(time.Second)
		}
	}
	args := []string{"--before=" + before.UTC().Format(time.RFC3339)}
	if !before.After(cutoff) {
		return args, nil
	}
	return args, &nodeHold{tree: tree, cutoff: cutoff}
}

// check returns, sorted, each name@version in the finished install that no release age exception lists and that was published after the
// hold allows. It also returns a version when npm cannot report its publish time.
func (n *nodeHold) check(ctx context.Context, cfg *config.Config, runner *Runner, npm string) []string {
	var young []string
	for name, versions := range lockedVersions(n.tree) {
		var held []string
		for version := range versions {
			if !exempt(cfg, name, version) {
				held = append(held, version)
			}
		}
		if len(held) == 0 {
			continue
		}
		times, err := publishTimes(ctx, runner, npm, n.tree, name)
		for _, version := range held {
			if at, ok := times[version]; err != nil || !ok || at.After(n.cutoff) {
				young = append(young, name+"@"+version)
			}
		}
	}
	slices.Sort(young)
	return young
}

// exempt reports whether the profile's release age exceptions list the exact version of the Node package name.
func exempt(cfg *config.Config, name, version string) bool {
	for _, e := range exemptions(cfg) {
		if e.name == name && slices.Contains(e.versions, version) {
			return true
		}
	}
	return false
}

// heldBack explains an npm or pnpm install the minimum release age refused, naming the versions it held back, or returns "" when output
// shows no such refusal. For npm it asks the registry, through npm in dir, for the newest version of each refused range.
func heldBack(ctx context.Context, runner *Runner, npm, dir, output string) string {
	if strings.Contains(output, pnpmNoMature) {
		var picks []string
		for _, m := range pnpmViolation().FindAllStringSubmatch(output, -1) {
			if !slices.Contains(picks, m[1]) {
				picks = append(picks, m[1])
			}
		}
		slices.Sort(picks)
		return exemptHint(picks)
	}
	if !noMatureVersion().MatchString(output) {
		return ""
	}
	return exemptHint(immaturePicks(ctx, runner, npm, dir, output))
}
