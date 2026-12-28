package packages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	packagesconfig "github.com/lotekrelay/icebath-server/v2/internal/packages/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// noMatureVersion matches npm's report that a range has no version published before the --before date.
var noMatureVersion = lazyRegexp(`No matching version found for ((?:@[^@\s/]+/)?[^@\s]+)@(\S+?)\s+with a date before`)

// releaseCutoff returns the newest publish time a Node package version may have under the profile's minimum release age, or the
// zero time when the age hold is off.
func releaseCutoff(cfg *config.Config, now time.Time) time.Time {
	days := cfg.GetInt(packagesconfig.ReleaseAge)
	if days <= 0 {
		return time.Time{}
	}
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}

// exemption is one exact release-age exception: a package and the versions it may take however young they are.
type exemption struct {
	name     string
	versions []string
}

// parseExemption splits name@v1 || v2 into its package and versions. Other shapes are not exemptions.
func parseExemption(entry string) (exemption, bool) {
	entry = strings.TrimSpace(entry)
	at := strings.LastIndex(entry, "@")
	if at <= 0 || strings.Contains(entry[:at], "*") {
		return exemption{}, false
	}
	e := exemption{name: entry[:at]}
	for _, part := range strings.Split(entry[at+1:], "||") {
		if part = strings.TrimSpace(part); part != "" {
			e.versions = append(e.versions, part)
		}
	}
	return e, len(e.versions) > 0
}

// String renders the exemption as it is stored.
func (e exemption) String() string {
	return e.name + "@" + strings.Join(e.versions, " || ")
}

// exemptions returns the profile's well-formed release-age exceptions.
func exemptions(cfg *config.Config) []exemption {
	var out []exemption
	for _, entry := range cfg.GetStringSlice(packagesconfig.ReleaseExempt) {
		if e, ok := parseExemption(entry); ok {
			out = append(out, e)
		}
	}
	return out
}

// lockedVersions returns every package version a Node project's package-lock.json holds, keyed by package name.
func lockedVersions(tree string) map[string]map[string]bool {
	data, err := os.ReadFile(filepath.Join(tree, "package-lock.json"))
	if err != nil {
		return nil
	}
	var doc struct {
		Packages map[string]struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"packages"`
	}
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc) != nil {
		return nil
	}
	out := map[string]map[string]bool{}
	for key, p := range doc.Packages {
		_, name, found := strings.Cut(key, "node_modules/")
		if !found {
			continue
		}
		// A nested key (node_modules/a/node_modules/b) names its innermost package.
		if i := strings.LastIndex(name, "node_modules/"); i >= 0 {
			name = name[i+len("node_modules/"):]
		}
		if p.Name != "" {
			name = p.Name
		}
		if out[name] == nil {
			out[name] = map[string]bool{}
		}
		out[name][p.Version] = true
	}
	return out
}

// npmOutput runs npm with args in dir and returns its combined output, exit code, and any failure to run it.
func npmOutput(ctx context.Context, runner *Runner, npm, dir string, timeout time.Duration, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := runner.Command(ctx, npm, args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	said := strings.ToValidUTF8(output.String(), "�")
	if ctx.Err() == context.DeadlineExceeded {
		return said, 0, errTimedOut
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return said, exit.ExitCode(), nil
	}
	return said, 0, err
}

// publishTimes returns when each version of a Node package was published, from the registry npm is configured for.
func publishTimes(ctx context.Context, runner *Runner, npm, dir, name string) (map[string]time.Time, error) {
	out, code, err := npmOutput(ctx, runner, npm, dir, 2*time.Minute, "view", name, "time", "--json")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("npm view %s exited with code %d: %s", name, code, strs.Line(out))
	}
	var raw map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &raw); err != nil {
		return nil, fmt.Errorf("npm view %s returned unreadable publish times: %w", name, err)
	}
	times := map[string]time.Time{}
	for version, at := range raw {
		if parsed, err := time.Parse(time.RFC3339, at); err == nil && version != "created" && version != "modified" {
			times[version] = parsed
		}
	}
	return times, nil
}

// matching returns the versions of name that satisfy rng, as npm resolves the range, oldest first.
func matching(ctx context.Context, runner *Runner, npm, dir, name, rng string) ([]string, error) {
	out, code, err := npmOutput(ctx, runner, npm, dir, 2*time.Minute, "view", name+"@"+rng, "version", "--json")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("npm view %s@%s exited with code %d: %s", name, rng, code, strs.Line(out))
	}
	out = strings.TrimSpace(out)
	var many []string
	if json.Unmarshal([]byte(out), &many) == nil {
		return many, nil
	}
	var one string
	if json.Unmarshal([]byte(out), &one) == nil && one != "" {
		return []string{one}, nil
	}
	return nil, nil
}

// immaturePicks names each name@version an update needs but the release age holds back, from npm's no-matching-version report: the
// newest version in each refused range.
func immaturePicks(ctx context.Context, runner *Runner, npm, dir, output string) []string {
	picks := map[string]bool{}
	for _, m := range noMatureVersion().FindAllStringSubmatch(output, -1) {
		versions, err := matching(ctx, runner, npm, dir, m[1], m[2])
		if err != nil || len(versions) == 0 {
			continue
		}
		picks[m[1]+"@"+versions[len(versions)-1]] = true
	}
	return slices.Sorted(maps.Keys(picks))
}

// exemptHint tells the user how to let picks the release age holds back through.
func exemptHint(picks []string) string {
	if len(picks) == 0 {
		return "Only versions newer than the minimum release age match. Wait for them to age, or add each exact name@version to " +
			"Release age exceptions in /config."
	}
	return "Only versions newer than the minimum release age match. Wait for them to age, or add " + strs.And(picks) +
		" to Release age exceptions in /config."
}

// pruneExemptions drops versions from release age exceptions when no installed Node package has them, and removes an exception once all its
// versions are dropped. It returns the entries it changed.
func (h *Packages) pruneExemptions(cfg *config.Config) ([]string, error) {
	entries := cfg.GetStringSlice(packagesconfig.ReleaseExempt)
	if len(entries) == 0 {
		return nil, nil
	}
	held, err := h.nodeVersionsHeld()
	if err != nil {
		return nil, err
	}
	var kept, dropped []string
	for _, entry := range entries {
		e, ok := parseExemption(entry)
		if !ok {
			kept = append(kept, entry)
			continue
		}
		still := slices.DeleteFunc(slices.Clone(e.versions), func(v string) bool { return !held[e.name][v] })
		if len(still) == len(e.versions) {
			kept = append(kept, entry)
			continue
		}
		dropped = append(dropped, entry)
		if len(still) > 0 {
			kept = append(kept, exemption{name: e.name, versions: still}.String())
		}
	}
	if len(dropped) == 0 {
		return nil, nil
	}
	if kept == nil {
		kept = []string{}
	}
	return dropped, cfg.Set(packagesconfig.ReleaseExempt, kept)
}

// nodeVersionsHeld returns, by package name, every Node package version in the programs that a Node package manager installed. These are
// the versions in each entry's lock or installed packages list, and each program's own installed and pinned versions.
func (h *Packages) nodeVersionsHeld() (map[string]map[string]bool, error) {
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return nil, err
	}
	l := h.lock()
	held := map[string]map[string]bool{}
	hold := func(name, version string) {
		if held[name] == nil {
			held[name] = map[string]bool{}
		}
		held[name][version] = true
	}
	for _, name := range h.Names() {
		p, _ := h.Package(name)
		if p.Via == nil || p.Via.With != ViaNode {
			continue
		}
		if version, ok := l.version(name); ok && p.Via.Module != "" {
			hold(p.Via.Module, version)
		}
		for _, spec := range p.Via.Beside {
			if e, ok := parseExemption(spec); ok {
				hold(e.name, e.versions[0])
			}
		}
		for _, row := range f.variants(name) {
			if p.Via.Module != "" {
				hold(p.Via.Module, row.Version)
			}
			for _, d := range NodeModules(s.entry(row.Entry)) {
				hold(d[0], d[1])
			}
			for module, versions := range lockedVersions(s.entry(row.Entry)) {
				for version := range versions {
					hold(module, version)
				}
			}
		}
	}
	return held, nil
}
