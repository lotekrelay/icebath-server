package packages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	packagesconfig "github.com/lotekrelay/icebath-server/v2/internal/packages/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Kinds of package manager a package installs through (Via.With).
const (
	// ViaNode installs a Node package with npm, pnpm or yarn.
	ViaNode = "node"
	// ViaPython installs a Python package with uv into a separate virtual environment.
	ViaPython = "python"
	// ViaGo builds a Go program with the computer's own Go.
	ViaGo = "go"
)

// Node package managers a profile can install with (Via.Manager).
const (
	npmManager  = "npm"
	pnpmManager = "pnpm"
	yarnManager = "yarn"
)

// Time limits for installs through a package manager.
const (
	viaLimit        = 5 * time.Minute
	viaGoLimit      = 10 * time.Minute
	viaProjectLimit = 10 * time.Minute
)

// Via installs a package through a package manager instead of unpacking archives pinned by digest. The manager builds the whole store
// entry, and the package's pin has only a version.
type Via struct {
	// Kind of package manager: ViaNode, ViaPython or ViaGo.
	With string
	// Package name in the manager's registry, such as @vue/language-server or golang.org/x/tools/gopls.
	Module string
	// Command that runs the package, or empty when Project is set.
	Program string
	// Exact specs installed beside the package, such as typescript@6.0.3.
	Beside []string
	// A Node project that icebath ships, with its package.json and package-lock.json at the root. npm installs its locked dependencies. The
	// entry holds the project's files beside them, and the package's Binary is the file to run.
	Project fs.FS
	// Returns the Node package manager for cfg's profile (npm, pnpm or yarn), or an error sentence that says how to set one of them. A nil
	// Manager means npm.
	Manager func(cfg *config.Config) (string, error)
	// Key of the setting Manager reads, or empty when no setting chooses the manager
	ManagerKey string
	// Updates stay within the pinned major version.
	SameMajor bool
}

// needs returns the managed programs the package needs both to install and to run.
func (v *Via) needs() []string {
	switch v.With {
	case ViaNode:
		if v.Manager == nil {
			return []string{NPM}
		}
		return []string{Node}
	case ViaPython:
		return []string{Python, UV}
	}
	return nil
}

// binary returns the path to the package's command within entry on target, or "" for a Project.
func (v *Via) binary(entry, target string) string {
	windows := strings.HasPrefix(target, "win32")
	switch {
	case v.Program == "":
		return ""
	case v.With == ViaNode && windows:
		return filepath.Join(entry, "node_modules", ".bin", v.Program+".cmd")
	case v.With == ViaNode:
		return filepath.Join(entry, "node_modules", ".bin", v.Program)
	case v.With == ViaPython && windows:
		return filepath.Join(entry, "venv", "Scripts", v.Program+".exe")
	case v.With == ViaPython:
		return filepath.Join(entry, "venv", "bin", v.Program)
	case windows:
		return filepath.Join(entry, "bin", v.Program+".exe")
	}
	return filepath.Join(entry, "bin", v.Program)
}

// hollow reports whether p is a Python package with an environment that lost its interpreter. That happens when the managed Python behind
// the environment is replaced.
func (p *Package) hollow(entry string) bool {
	return p.Via != nil && p.Via.With == ViaPython && !healthy(filepath.Join(entry, "venv"))
}

// manager returns the Node package manager the profile in cfg installs with.
func (v *Via) manager(cfg *config.Config) (string, error) {
	if v.Manager == nil {
		return npmManager, nil
	}
	return v.Manager(cfg)
}

// Installer returns a display name for the package manager that v uses.
func (v *Via) Installer(cfg *config.Config) string {
	switch v.With {
	case ViaNode:
		if manager, err := v.manager(cfg); err == nil {
			return manager
		}
		return "a Node package manager"
	case ViaPython:
		return "uv"
	}
	return "Go"
}

// managerFailure is a failed install of p because the Node package manager what is missing. say tells how a person gets it. The setting that
// chooses the manager lifts the block with npm, which icebath installs itself.
func (p *Package) managerFailure(what, cause, say string) *InstallError {
	failure := Failure(p.Name, cause, say)
	failure.Lack = &Lack{What: what, Say: say}
	if p.Via.ManagerKey != "" {
		failure.Lack.Setting, failure.Lack.Value = p.Via.ManagerKey, npmManager
	}
	return failure
}

// unmanaged is a failed install of p because its Node package manager is none that icebath knows. err says how to set one.
func (p *Package) unmanaged(err error) *InstallError {
	return p.managerFailure("npm, pnpm or yarn", "It installs with npm, pnpm or yarn.", err.Error())
}

// yarnless is a failed install of p because the profile installs with yarn and the computer does not have it.
func (p *Package) yarnless() *InstallError {
	say := "Install yarn and ensure it is on your PATH."
	if p.Via.ManagerKey != "" {
		say = "Install yarn, or set the installer to npm in /settings " + p.Section + "."
	}
	return p.managerFailure(yarnManager, p.Name+" installs with yarn, which is not on PATH.", say)
}

// helpers returns the managed programs that p's installer needs in cfg's profile beside what p itself needs: npm, or pnpm when the
// computer has none of its own on the PATH in env. It fails when p installs with yarn and that PATH does not have it, so nothing p needs is
// downloaded for an install that cannot succeed.
func (h *Packages) helpers(cfg *config.Config, p *Package, env map[string]string) ([]string, error) {
	if p.Via == nil || p.Via.With != ViaNode {
		return nil, nil
	}
	manager, err := p.Via.manager(cfg)
	if err != nil {
		return nil, p.unmanaged(err)
	}
	switch {
	case manager == npmManager:
		return []string{NPM}, nil
	case manager == yarnManager && Which(yarnManager, env[pathKey(env)]) == "":
		return nil, p.yarnless()
	case manager == pnpmManager && Which(pnpmManager, env[pathKey(env)]) == "":
		return []string{PNPM}, nil
	}
	return nil, nil
}

// viaFailure is a failed install of p through its package manager, with the output of the run kept in a log.
func (b *Build) viaFailure(p *Package, manager, cause, remedy, output string) *InstallError {
	failure := Failure(p.Name, cause, remedy)
	failure.Log = keepLog(b.logs, manager+"-"+p.Name, output)
	return failure
}

// build installs p into b.Dir through its package manager. Everything that the manager needs from the store is installed already.
func (b *Build) build(p *Package) error {
	if err := os.MkdirAll(b.Dir, 0o777); err != nil {
		return err
	}
	told(b.report, Advance{Stage: StageStep, Program: p.Name, Text: "Installing " + p.Name + " with " + p.Via.Installer(b.cfg) + "..."})
	var err error
	switch {
	case p.Via.Project != nil:
		err = b.nodeProject(p)
	case p.Via.With == ViaNode:
		err = b.nodePackage(p)
	case p.Via.With == ViaPython:
		err = b.pythonPackage(p)
	case p.Via.With == ViaGo:
		err = b.goProgram(p)
	default:
		err = fmt.Errorf("%s uses a package manager that icebath does not know (%q)", p.Name, p.Via.With)
	}
	if err != nil || p.Stage == nil {
		return err
	}
	return p.Stage(b)
}

// Node runs a script from the unfinished entry with the managed Node and passes args to it.
func (b *Build) Node(script string, args ...string) error {
	node, err := b.Binary(Node)
	if err != nil {
		return err
	}
	out, err := run(b.Ctx, command{argv: append([]string{node, filepath.Join(b.Dir, script)}, args...), dir: b.Dir, env: b.nodeEnv(Node),
		timeout: viaLimit})
	if err != nil {
		return fmt.Errorf("%s did not run: %w", script, err)
	}
	if out.code != 0 {
		return fmt.Errorf("%s ended with exit code %d: %s", script, out.code, strs.Line(out.stderr+out.stdout))
	}
	return nil
}

// manage runs a package manager in b.Dir and turns a run that failed into an InstallError about p. explain says why the manager refused
// from its output, or returns "" to leave it to the exit code.
func (b *Build) manage(p *Package, manager string, argv []string, env map[string]string, limit time.Duration,
	explain func(output string) string) error {
	out, err := run(b.Ctx, command{argv: argv, dir: b.Dir, env: env, timeout: limit})
	switch {
	case err == errTimedOut:
		return Failure(p.Name, "Installing with "+manager+" took longer than "+strs.Span(limit)+", so it was stopped.", "")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case err != nil:
		return Failure(p.Name, manager+" could not be started. "+strs.Full(err.Error()), "")
	case out.code == 0:
		return nil
	}
	output := out.stdout + out.stderr
	if why := explain(output); why != "" {
		return b.viaFailure(p, manager, why, "none", output)
	}
	return b.viaFailure(p, manager, fmt.Sprintf("%s ended with exit code %d.", manager, out.code),
		"Check network access to the package registry, then install it again with /programs install "+p.Name+".", output)
}

// nodeEnv returns the environment for a Node package manager. It puts the tools' directories first on PATH and uses the profile's npm
// settings and registry.
func (b *Build) nodeEnv(tools ...string) map[string]string {
	env := npmEnv(filepath.Join(b.host.storeRoot(), ".npm-cache"), b.host.dir(), b.host.EnvFor(tools, b.env))
	if registry := npmRegistry(b.cfg.Getenv, b.host.dir()); registry != npmPublic {
		env["npm_config_registry"] = registry
	}
	return env
}

// nodeArgs returns the arguments with which manager installs into dir. The files are laid out flat and copied, so the finished entry can
// move from its staging folder into the store and does not share files with a cache.
func nodeArgs(manager, dir string) []string {
	switch manager {
	case pnpmManager:
		return []string{"add", "--dir", dir, "--config.node-linker=hoisted", "--config.package-import-method=copy"}
	case yarnManager:
		return []string{"--cwd", dir, "add"}
	}
	return []string{"install", "--prefix", dir, "--loglevel=error", "--no-fund", "--no-audit"}
}

// nodeTool returns the program that runs manager and the environment for it. npm is icebath's own copy. pnpm comes from PATH when it is
// there, and is icebath's own copy otherwise. yarn comes only from PATH, because icebath does not install yarn.
func (b *Build) nodeTool(p *Package, manager string) (string, map[string]string, error) {
	path := b.env[pathKey(b.env)]
	switch manager {
	case pnpmManager:
		if own := Which(pnpmManager, path); own != "" {
			return own, b.nodeEnv(Node), nil
		}
		tool, err := b.Binary(PNPM)
		return tool, b.nodeEnv(PNPM), err
	case yarnManager:
		if own := Which(yarnManager, path); own != "" {
			return own, b.nodeEnv(Node), nil
		}
		return "", nil, p.yarnless()
	}
	tool, err := b.Binary(NPM)
	return tool, b.nodeEnv(NPM), err
}

// nodePackage installs p's Node package at the pinned version, with the packages beside it, into b.Dir.
func (b *Build) nodePackage(p *Package) error {
	manager, err := p.Via.manager(b.cfg)
	if err != nil {
		return p.unmanaged(err)
	}
	tool, env, err := b.nodeTool(p, manager)
	if err != nil {
		return err
	}
	runner := &Runner{Name: manager, Env: env}
	specs := append([]string{p.Via.Module + "@" + b.Version}, p.Via.Beside...)
	hold, held := b.releaseHold(runner, manager, tool, specs)
	args := append(append(nodeArgs(manager, b.Dir), specs...), hold...)
	b.report.Line("Running "+manager+" "+strings.Join(args, " "), ToneDetail)
	if err := b.manage(p, manager, append([]string{tool}, args...), env, viaLimit, func(output string) string {
		return heldBack(b.Ctx, runner, tool, b.Dir, output)
	}); err != nil {
		return err
	}
	if held == nil {
		return nil
	}
	// A release age exception covers only its own exact versions: anything else younger than the hold that came in with it is refused.
	if young := held.check(b.Ctx, b.cfg, runner, tool); len(young) > 0 {
		return Failure(p.Name, "It was not installed: its release age exception would also bring in "+strs.And(young)+
			", newer than the minimum release age.", "Add them to Release age exceptions in /config to allow them as well.")
	}
	return nil
}

// releaseHold returns the arguments that make manager hold back Node package versions younger than the profile's minimum release age, or
// nil when the hold is off or the manager has no such option. npm takes a date. When a release age exception lists one of specs at a
// version younger than that age, releaseHold also returns the nodeHold that checks the finished npm install. pnpm takes the age in minutes
// and the exempt specs as exclusions, which cover only those exact versions.
func (b *Build) releaseHold(runner *Runner, manager, tool string, specs []string) ([]string, *nodeHold) {
	switch manager {
	case npmManager:
		return holdNode(b.Ctx, b.cfg, runner, tool, b.Dir, specs)
	case pnpmManager:
		days := max(b.cfg.GetInt(packagesconfig.ReleaseAge), 0)
		out := []string{fmt.Sprintf("--config.minimum-release-age=%d", days*24*60)}
		if days == 0 {
			return out, nil
		}
		for _, spec := range specs {
			if at := strings.LastIndex(spec, "@"); at > 0 && exempt(b.cfg, spec[:at], spec[at+1:]) {
				out = append(out, "--config.minimum-release-age-exclude="+spec)
			}
		}
		return out, nil
	}
	return nil, nil
}

// nodeProject writes p's Node project into b.Dir and installs its locked dependencies with npm, falling back to an install that may move
// the lock when the registry no longer serves what it names.
func (b *Build) nodeProject(p *Package) error {
	err := fs.WalkDir(p.Via.Project, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(b.Dir, filepath.FromSlash(name))
		if d.IsDir() {
			return os.MkdirAll(target, 0o777)
		}
		data, err := fs.ReadFile(p.Via.Project, name)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		return err
	}
	tool, env, err := b.nodeTool(p, npmManager)
	if err != nil {
		return err
	}
	for _, verb := range []string{"ci", "install"} {
		err = b.manage(p, npmManager, []string{tool, verb, "--loglevel=error", "--no-fund", "--no-audit"}, env, viaProjectLimit,
			func(string) string { return "" })
		if err == nil || b.Ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return err
	}
	if bin := p.binary(b.Dir, b.Target); bin != "" && runtime.GOOS != "windows" {
		return os.Chmod(bin, 0o755)
	}
	return nil
}

// pythonPackage installs p's Python package at the pinned version into a virtual environment under b.Dir. The environment is
// relocatable, so the finished entry can move from its staging folder into the store.
func (b *Build) pythonPackage(p *Package) error {
	uv, err := b.Binary(UV)
	if err != nil {
		return err
	}
	python, err := b.Binary(Python)
	if err != nil {
		return err
	}
	python = fsx.Resolved(python)
	if err := b.host.headroom(filepath.Join(b.host.storeRoot(), p.Name), p.Name, b.report); err != nil {
		return err
	}
	env, err := uvBase(b.env, python)
	if err != nil {
		return err
	}
	for k, v := range buildDefaults(python, env) {
		if _, set := env[k]; !set {
			env[k] = v
		}
	}
	b.host.prependGit(env)
	e := &pyenv{uv: uv, python: python, dest: filepath.Join(b.Dir, "venv"), cache: b.host.uvCache(), env: env, report: b.report, logs: b.logs,
		verbose: verbose(b.cfg)}
	requirements := append([]string{p.Via.Module + "==" + b.Version}, p.Via.Beside...)
	if err := os.WriteFile(filepath.Join(b.Dir, "pyproject.toml"), sideProject(requirements), 0o666); err != nil {
		return err
	}
	if err := e.create(b.Ctx); err != nil {
		return err
	}
	if err := e.lock(b.Ctx, b.Dir, false, viaLimit); err != nil {
		return err
	}
	if err := e.sync(b.Ctx, b.Dir, viaLimit); err != nil {
		return err
	}
	return e.check(b.Ctx)
}

// goProgram builds p's Go program at the pinned version with the computer's own Go into b.Dir.
func (b *Build) goProgram(p *Package) error {
	tool := Which("go", b.env[pathKey(b.env)])
	if tool == "" {
		say := "Install Go and ensure it is on your PATH."
		failure := Failure(p.Name, p.Name+" is built with Go, which is not on PATH.", say)
		failure.Lack = &Lack{What: "Go", Say: say}
		return failure
	}
	env := map[string]string{}
	for k, v := range b.env {
		env[k] = v
	}
	env["GOBIN"] = filepath.Join(b.Dir, "bin")
	spec := p.Via.Module + "@v" + b.Version
	b.report.Line("Running go install "+spec, ToneDetail)
	return b.manage(p, "go", []string{tool, "install", spec}, env, viaGoLimit, func(string) string { return "" })
}

// follows reports whether an update from locked may move to version: never to a prerelease unless locked is one of the same release, and
// within locked's major version when major is set.
func follows(version, locked string, major bool) bool {
	core := func(v string) (string, string) {
		v, _, _ = strings.Cut(v, "+")
		release, pre, _ := strings.Cut(v, "-")
		return release, pre
	}
	release, pre := core(version)
	from, was := core(locked)
	if pre != "" && (was == "" || release != from) {
		return false
	}
	if !major || locked == "" {
		return true
	}
	to, _, _ := strings.Cut(release, ".")
	in, _, _ := strings.Cut(from, ".")
	return to == in
}

// published is a registry's versions for one package, each with its publish time when the registry reports it.
type published struct {
	versions map[string]time.Time
	// Versions the author withdrew: deprecated on npm, yanked on PyPI
	withdrawn map[string]bool
}

// registry reads what the package manager's registry serves of v. A Go module answers its newest version alone.
func (v *Via) registry(cfg *config.Config) (published, error) {
	out := published{versions: map[string]time.Time{}, withdrawn: map[string]bool{}}
	switch v.With {
	case ViaNode:
		var doc struct {
			Versions map[string]struct {
				Deprecated any `json:"deprecated"`
			} `json:"versions"`
			Time map[string]string `json:"time"`
		}
		if err := fetchJSON(cfg, npmRegistry(cfg.Getenv, cfg.Dir())+v.Module, &doc); err != nil {
			return out, err
		}
		for version, about := range doc.Versions {
			at, _ := time.Parse(time.RFC3339, doc.Time[version])
			out.versions[version] = at
			said, _ := about.Deprecated.(string)
			out.withdrawn[version] = said != "" || about.Deprecated == true
		}
	case ViaPython:
		var doc struct {
			Releases map[string][]struct {
				Uploaded string `json:"upload_time_iso_8601"`
				Yanked   bool   `json:"yanked"`
			} `json:"releases"`
		}
		if err := fetchJSON(cfg, "https://pypi.org/pypi/"+v.Module+"/json", &doc); err != nil {
			return out, err
		}
		for version, files := range doc.Releases {
			if len(files) == 0 {
				continue
			}
			at, _ := time.Parse(time.RFC3339, files[0].Uploaded)
			out.versions[version] = at
			out.withdrawn[version] = files[0].Yanked
		}
	case ViaGo:
		proxy := goProxy(cfg)
		if proxy == "" {
			return out, nil
		}
		var latest struct {
			Version string
			Time    time.Time
		}
		if err := fetchJSON(cfg, proxy+"/"+goEscaped(v.Module)+"/@latest", &latest); err != nil {
			return out, err
		}
		if version := strings.TrimPrefix(latest.Version, "v"); version != "" {
			out.versions[version] = latest.Time
		}
	}
	return out, nil
}

// goProxy returns the first Go module proxy in the profile's GOPROXY. It returns Go's own proxy when GOPROXY is not set, and "" when
// GOPROXY does not list a proxy address.
func goProxy(cfg *config.Config) string {
	set := strings.TrimSpace(cfg.Getenv("GOPROXY"))
	if set == "" {
		return "https://proxy.golang.org"
	}
	for _, entry := range strings.FieldsFunc(set, func(r rune) bool { return r == ',' || r == '|' }) {
		if entry = strings.TrimSpace(entry); strings.HasPrefix(entry, "https://") || strings.HasPrefix(entry, "http://") {
			return strings.TrimRight(entry, "/")
		}
	}
	return ""
}

// goEscaped escapes a Go module path for a module proxy, which writes each capital letter as an exclamation mark and the small letter.
func goEscaped(module string) string {
	var b strings.Builder
	for _, r := range module {
		if unicode.IsUpper(r) {
			b.WriteByte('!')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// newest returns the newest version an update of v from locked moves to, and a newer one that the profile's minimum release age holds
// back, each "" when there is none. The hold covers Node packages.
func (v *Via) newest(cfg *config.Config, locked string) (version, held string, err error) {
	served, err := v.registry(cfg)
	if err != nil {
		return "", "", err
	}
	cutoff := time.Time{}
	if v.With == ViaNode {
		cutoff = releaseCutoff(cfg, time.Now())
	}
	newer := func(a, b string) bool { return b == "" || strs.CompareVersions(a, b) > 0 }
	for candidate, at := range served.versions {
		// PyPI writes prereleases as letters in the version, such as 1.0rc1 or 1.0.dev1.
		if served.withdrawn[candidate] || !follows(candidate, locked, v.SameMajor) ||
			v.With == ViaPython && strings.ContainsAny(candidate, "abcdr") {
			continue
		}
		if !cutoff.IsZero() && (at.IsZero() || at.After(cutoff)) && !exempt(cfg, v.Module, candidate) {
			if newer(candidate, held) {
				held = candidate
			}
			continue
		}
		if newer(candidate, version) {
			version = candidate
		}
	}
	if held != "" && (!newer(held, version) || !newer(held, locked)) {
		held = ""
	}
	return version, held, nil
}

// resolveVia works out what an update of p from locked moves to, from what its package manager's registry serves.
func resolveVia(cfg *config.Config, p *Package, _ string, locked *string, _ Archives) (*decision, error) {
	d := &decision{name: p.Name, locked: locked, style: p.style()}
	if p.Via.Project != nil {
		return d, nil
	}
	version, held, err := p.Via.newest(cfg, strs.Deref(locked))
	if err != nil {
		return nil, err
	}
	if held != "" {
		d.held = p.Via.Module + "@" + held
	}
	if version != "" {
		d.version, d.build = &version, version
	}
	return d, nil
}

// serves refuses to pin p to a version its package manager's registry does not have.
func (p *Package) serves(cfg *config.Config, version string) error {
	missing := fmt.Errorf("%s has no version %s.", p.Via.Module, version)
	switch {
	case p.Via.Project != nil:
		return errors.New("It comes with icebath, which updates it.")
	case p.Via.With == ViaGo:
		proxy := goProxy(cfg)
		if proxy == "" {
			return nil
		}
		if _, err := fetch(cfg, proxy+"/"+path.Join(goEscaped(p.Via.Module), "@v", "v"+version+".info")); err != nil {
			if refused, ok := errors.AsType[*HTTPError](err); ok && (refused.Code == 404 || refused.Code == 410) {
				return missing
			}
			return err
		}
		return nil
	}
	served, err := p.Via.registry(cfg)
	if err != nil {
		return err
	}
	if _, ok := served.versions[version]; !ok {
		return missing
	}
	return nil
}
