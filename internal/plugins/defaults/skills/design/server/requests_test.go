package server

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	packagesconfig "github.com/lotekrelay/icebath-server/v2/internal/packages/config"
	designconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/engine"
	designpackages "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath-server/v2/internal/skills/config"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	designv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/design/v1"
)

// designed returns DesignService over a fresh settings folder whose default profile is active.
func designed(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	designconfig.Register(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	tm := terminal.New(cfg, nil)
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	pm := packages.New(cfg)
	designpackages.Register(&pm.Registry)
	p := packs.New(tm, pm, &skills.Registry{})
	return &service{config: cfg, packs: p, verbs: &Verbs{config: cfg, packs: p}}, cfg
}

// TestADesignLineTurnsThePackItNamesOnAndOff verifies that /design on and /design off, given as the whole line /design and the install
// commands share, turn the pack they name on and off for the caller's profile and say so.
func TestADesignLineTurnsThePackItNamesOnAndOff(t *testing.T) {
	svc, cfg := designed(t)
	egm, ok := packs.Find("egm")
	if !ok {
		t.Fatal("no design pack is called egm")
	}
	for _, verb := range []string{"off", "on", "off", "on"} {
		said, err := svc.verbs.Line(context.Background(), From{Profile: "default"}, "/design "+verb+" egm")
		if err != nil || said != egm.Title+" is now "+verb+" for this profile." {
			t.Errorf("/design %s egm = %q, %v, want it said turned %s", verb, said, err, verb)
		}
		if on := cfg.GetBool(egm.Key); on != (verb == "on") {
			t.Errorf("after /design %s egm the pack is on %v", verb, on)
		}
	}
}

// TestStatusLooksForTheEngineWhereItIsKept verifies that the engine DesignService.Status reports says where Impeccable's own launcher keeps
// it, the version the skill pins and the release file, and is looked for in the engine folder set now rather than an earlier one.
func TestStatusLooksForTheEngineWhereItIsKept(t *testing.T) {
	svc, cfg := designed(t)
	read := func() *designv1.Engine {
		t.Helper()
		report, err := svc.verbs.Engine(context.Background(), cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		return engineMessage(report)
	}
	first := read()
	if first.GetCache() == "" || first.GetPinned() == "" || first.GetAsset() == "" {
		t.Fatalf("engine = %v, want where it is kept, its pinned version and its release file", first)
	}
	folder := filepath.Join(t.TempDir(), "engines")
	if err := cfg.Set(designconfig.ImpeccableHome, folder); err != nil {
		t.Fatal(err)
	}
	if moved := read(); filepath.Dir(filepath.Dir(filepath.Dir(moved.GetCache()))) != folder {
		t.Errorf("engine is kept at %s after its folder changed, want it in %s", moved.GetCache(), folder)
	}
}

// TestTheEnginePackageIsTheOneTheSkillPins verifies that the managed engine is pinned at the version and digests the skill's own launcher
// accepts, so an updated skill never runs with an engine it does not know.
func TestTheEnginePackageIsTheOneTheSkillPins(t *testing.T) {
	svc, cfg := designed(t)
	resolver, err := svc.packs.Resolver(cfg)
	if err != nil {
		t.Fatal(err)
	}
	pm := packages.New(config.New(t.TempDir()))
	designpackages.Register(&pm.Registry)
	p, err := pm.Package(designpackages.Impeccable)
	if err != nil {
		t.Fatal(err)
	}
	if p.Pin.Version != resolver.Pinned() {
		t.Errorf("the engine package is pinned at %s, want %s, which the skill pins", p.Pin.Version, resolver.Pinned())
	}
	for target, archives := range p.Pin.Artifacts {
		urls, err := p.URLs(p.Pin.Version, target)
		if err != nil || len(archives) != 1 || len(urls) != 1 || archives[0].URL != urls[0] {
			t.Errorf("engine for %s is pinned to %v, want the release file %v, %v", target, archives, urls, err)
			continue
		}
		f, err := os.Open(filepath.Join(resolver.Scripts, "engine-checksums.txt"))
		if err != nil {
			t.Fatal(err)
		}
		listed := engine.Digest(f, p.Pin.Version, path.Base(urls[0]))
		f.Close()
		if archives[0].SHA256 != listed {
			t.Errorf("engine for %s has digest %s, want %s, which the skill lists", target, archives[0].SHA256, listed)
		}
	}
	mirror := func(name string) string {
		if name == engine.BaseEnv {
			return "https://mirror.example.com/engines/"
		}
		return ""
	}
	if got := p.Source(mirror, engine.Releases+"/engine-v1/file"); got != "https://mirror.example.com/engines/engine-v1/file" {
		t.Errorf("engine source with %s set = %s, want the mirror", engine.BaseEnv, got)
	}
	if _, err := p.Digest(cfg, "0.0.0", engine.Releases+"/engine-v0.0.0/impeccable-linux-x64"); err == nil {
		t.Error("an engine version the skill does not list has a digest, want it refused")
	}
}

// TestHallmarkInstallsNodeOnlyForACallerWhoMay verifies that /hallmark-install --dry-run does not count as a request to install Node, so it
// stops where the profile turns downloads on demand off. It also verifies that /hallmark-install-hook saves its lint setting but does not
// install Node for a chat sender, or for a connection with a ticket that does not allow lowering a protection, and says why.
func TestHallmarkInstallsNodeOnlyForACallerWhoMay(t *testing.T) {
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(t.TempDir(), "runtime"))
	t.Setenv("PATH", t.TempDir())
	svc, cfg := designed(t)
	if _, ok := svc.packs.Node(); ok {
		t.Fatal("Node is installed in a store of the test's own")
	}
	if err := cfg.Set(packagesconfig.LazyInstalls, false); err != nil {
		t.Fatal(err)
	}
	from := From{Profile: "default"}
	if said, err := svc.verbs.Install(t.Context(), from, "--dry-run"); err == nil || !strings.Contains(err.Error(), "on-demand downloads are disabled") {
		t.Errorf("/hallmark-install --dry-run without Node = %q, %v, want it to stop at the download setting", said, err)
	}
	if err := cfg.Set(packagesconfig.LazyInstalls, true); err != nil {
		t.Fatal(err)
	}
	hook := func(ctx context.Context, project, why string) {
		t.Helper()
		said, err := svc.verbs.InstallHook(ctx, From{Profile: "default", Cwd: project}, "")
		if err != nil || !strings.Contains(said, "Node could not be installed for Hallmark lint") || !strings.Contains(said, why) {
			t.Errorf("/hallmark-install-hook = %q, %v, want Node kept back with %q", said, err, why)
		}
		if !slices.Contains(cfg.In("default").GetStringSlice(designconfig.HallmarkLintProjects), project) {
			t.Errorf("/hallmark-install-hook did not turn linting on for %s", project)
		}
		if _, ok := svc.packs.Node(); ok {
			t.Error("Node was installed for a caller who may not install programs")
		}
	}
	hook(tools.WithAuthor(t.Context(), tools.Author{ID: "u1", Name: "Ann"}), t.TempDir(), "not from a chat app")
	project := t.TempDir()
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		hook(ctx, project, "does not allow")
	})
}

// TestTheEngineIsDeclaredForEveryComputer verifies that the engine has a download on every system Impeccable publishes one for and says why
// there is none on the others, that an update goes back to the version the skill ships with, that a download is fetched from its own address
// without a mirror, and that it is installed as one program under the name its system runs.
func TestTheEngineIsDeclaredForEveryComputer(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	pm := packages.New(cfg)
	designpackages.Register(&pm.Registry)
	p, err := pm.Package(designpackages.Impeccable)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Optional || p.OffPath || p.Internal || p.Section != designconfig.Key || !slices.Equal(p.Emulated, []string{"win32-arm64"}) {
		t.Errorf("engine = %+v, want an optional program on PATH that Windows on ARM runs under emulation", p)
	}
	for _, target := range append(slices.Clone(packages.Targets), packages.AndroidTargets...) {
		urls, err := p.URLs(p.Pin.Version, target)
		if packages.OnAndroid(target) {
			if err == nil || !strings.Contains(err.Error(), target) || len(p.Pin.For(target)) > 0 ||
				p.Missing(target) != "Impeccable does not publish an engine for Android" {
				t.Errorf("engine for %s = %v, %v, missing because %q, want it missing on Android", target, urls, err, p.Missing(target))
			}
			continue
		}
		if err != nil || len(urls) != 1 || len(p.Pin.For(target)) != 1 || p.Missing(target) != "" {
			t.Errorf("engine for %s = %v, %v, missing because %q, want one pinned download", target, urls, err, p.Missing(target))
		}
	}
	if urls, err := p.URLs(p.Pin.Version, "linux-riscv64"); err == nil {
		t.Errorf("engine for an unknown system = %v, want it refused", urls)
	}
	if latest, err := p.Latest(cfg, "linux-x64", "0.0.1"); err != nil || !slices.Equal(latest, []string{p.Pin.Version}) {
		t.Errorf("newer engines = %v, %v, want the one the skill ships with alone", latest, err)
	}
	unset := func(string) string { return "" }
	if got := p.Source(unset, engine.Releases+"/engine-v1/file"); got != engine.Releases+"/engine-v1/file" {
		t.Errorf("engine source without a mirror = %s, want the release itself", got)
	}
	elsewhere := func(string) string { return "https://mirror.example.com" }
	if got := p.Source(elsewhere, "https://example.com/file"); got != "https://example.com/file" {
		t.Errorf("source of a file that is no engine release = %s, want it left", got)
	}

	download := filepath.Join(t.TempDir(), "impeccable-download")
	if err := os.WriteFile(download, []byte("the engine"), 0o600); err != nil {
		t.Fatal(err)
	}
	for target, system := range map[string]string{"linux-arm64-musl": "posix", "darwin-x64": "posix", "win32-x64": "win32"} {
		build := &packages.Build{Dir: filepath.Join(t.TempDir(), "entry"), Target: target}
		if err := p.Unpack(build, download); err != nil {
			t.Fatal(err)
		}
		program := filepath.Join(build.Dir, p.Binary[system])
		if data, err := os.ReadFile(program); err != nil || string(data) != "the engine" {
			t.Errorf("engine for %s at %s = %q, %v, want the download", target, program, data, err)
		}
		if info, err := os.Stat(program); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
			t.Errorf("engine for %s = %v, %v, want it executable", target, info, err)
		}
	}
}
