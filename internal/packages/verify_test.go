package packages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
)

// TestVerifyRepairStaysReadOnly verifies Verify(repair=true) removes corrupt uv cache entries without downloading uv or Python.
func TestVerifyRepairStaysReadOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(RuntimeDirEnv, filepath.Join(dir, "runtime"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	h := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	// Restrict spawned PATH so h.provided never inspects ambient system binaries.
	h.Spawning(func(*config.Config, map[string]string) map[string]string { return map[string]string{"PATH": ""} })

	distInfoDir := filepath.Join(h.uvCache(), "archive-v0", "bucket1", "demo_pkg-1.0.0.dist-info")
	if err := os.MkdirAll(distInfoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Empty WHEEL triggers corruptCached without requiring uv or Python to be installed.
	if err := os.WriteFile(filepath.Join(distInfoDir, "WHEEL"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := h.Verify(context.Background(), cfg, true)
	if err != nil {
		t.Fatalf("Verify(repair=true): %v", err)
	}
	if got.CacheError != "" {
		t.Fatalf("Verify CacheError = %q", got.CacheError)
	}
	if entries, err := os.ReadDir(h.store().root); err == nil && len(entries) != 0 {
		t.Fatalf("Verify(repair=true) created store entries: %v", entries)
	}
	if runtime.GOOS != "windows" {
		if !slices.Equal(got.Repaired, []string{"demo-pkg"}) || len(got.Corrupt) != 0 {
			t.Errorf("Verify repaired=%v corrupt=%v, want [demo-pkg] and []", got.Repaired, got.Corrupt)
		}
	}
}

// TestTheComputersOwnGitIsNotUnsupported verifies that git, which icebath runs from the computer itself everywhere but on Windows, is
// listed and verified as the computer's own program with where it is, and that a computer without one is told how to install it.
func TestTheComputersOwnGitIsNotUnsupported(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(RuntimeDirEnv, filepath.Join(dir, "runtime"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	h := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(bin, "git")
	if err := os.WriteFile(own, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := bin
	h.Spawning(func(*config.Config, map[string]string) map[string]string { return map[string]string{"PATH": path} })
	git := func() Program {
		t.Helper()
		listed, err := h.List(cfg)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(listed, func(p Program) bool { return p.Name == Git })
		if i < 0 {
			t.Fatal("List does not list git")
		}
		return listed[i]
	}
	p, err := h.Package(Git)
	if err != nil {
		t.Fatal(err)
	}
	target := CurrentTarget()
	f, err := readFacts(h.store().root, false)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if got := git(); got.Standing == FromSystem || got.Standing == Unsupported {
			t.Errorf("git on Windows is %v, want the PortableGit icebath installs", got.Standing)
		}
		return
	}
	if got := git(); got.Standing != FromSystem || got.System != own || got.Unsupported != "" || got.Lacking != "" {
		t.Errorf("git = %+v, want the computer's own at %s", got, own)
	}
	if row := h.verifyOne(cfg, p, h.lock(), f, h.store(), target); row.Verdict != VerifiedSystem ||
		row.Detail != "icebath uses the git installed on this computer at "+own+"." {
		t.Errorf("verifying git = %+v, want the computer's own at %s", row, own)
	}
	path = ""
	if got := git(); got.Standing != FromSystem || got.System != "" || got.Lacking != p.lacking() {
		t.Errorf("git on a computer without one = %+v, want how to install it", got)
	}
	if row := h.verifyOne(cfg, p, h.lock(), f, h.store(), target); row.Verdict != VerifiedAbsent ||
		row.Detail != "This computer does not have git, and icebath does not install its own copy. "+p.lacking() {
		t.Errorf("verifying git on a computer without one = %+v, want it absent with how to install it", row)
	}
	if how, system := h.Lacking(Git); !system || how != p.lacking() {
		t.Errorf("Lacking(git) = %q, %v, want how to install the computer's own", how, system)
	}
}

// TestPackageFullNameAndAliasRouting verifies Windows package path classification and per-package alias path derivation.
func TestPackageFullNameAndAliasRouting(t *testing.T) {
	const full = "Contoso.SampleTool_1.2.3.0_x64__8wekyb3d8bbwe"
	env := map[string]string{
		"ProgramFiles": `C:\Program Files`,
		"ProgramW6432": `C:\Program Files`,
		"LOCALAPPDATA": `C:\Users\ada\AppData\Local`,
	}
	getenv := func(key string) string { return env[key] }
	exe := `C:\Program Files\WindowsApps\` + full + `\sample.exe`
	if got := PackageFullName(exe, getenv); got != full {
		t.Fatalf("PackageFullName(%q) = %q, want %q", exe, got, full)
	}
	wantAlias := `C:\Users\ada\AppData\Local\Microsoft\WindowsApps\Contoso.SampleTool_8wekyb3d8bbwe\sample.exe`
	if got := AppExecutionAlias("sample", full, getenv); got != wantAlias {
		t.Fatalf("AppExecutionAlias = %q, want %q", got, wantAlias)
	}
	if runtime.GOOS == "windows" {
		t.Setenv("ProgramFiles", env["ProgramFiles"])
		t.Setenv("ProgramW6432", env["ProgramW6432"])
		t.Setenv("LOCALAPPDATA", env["LOCALAPPDATA"])
		checked := windowsApp(Candidate{Value: exe, Source: "explicit", Present: true}, getenv)
		if len(checked) != 2 || checked[0].Excluded == "" || checked[1].Value != wantAlias {
			t.Fatalf("windowsApp explicit candidate = %+v", checked)
		}
	}
}

// TestTreeDigestSkipsDirectoryLinksAndJunctions verifies treeDigest records directory links by target without descending into them.
func TestTreeDigestSkipsDirectoryLinksAndJunctions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "entry")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "keep.txt"), []byte("stable"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "payload.txt"), []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linked")
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J: %v (%s)", err, out)
		}
		// Self-pointing junction must not trigger infinite recursion during WalkDir.
		selfLink := filepath.Join(root, "cycle")
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", selfLink, root).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J cycle: %v (%s)", err, out)
		}
	} else {
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
	}
	// Sibling sorting past "linked" confirms WalkDir did not skip remaining siblings in root.
	if err := os.WriteFile(filepath.Join(root, "zzz.txt"), []byte("after-link"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := treeDigest(root)
	if err != nil {
		t.Fatalf("treeDigest first: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "payload.txt"), []byte("changed-outside-tree"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := treeDigest(root)
	if err != nil {
		t.Fatalf("treeDigest second: %v", err)
	}
	if first != second {
		t.Errorf("treeDigest descended into linked directory: %s != %s", first, second)
	}
}

// demoHost returns a packages host for a new temporary settings folder. Its commands run with path as PATH.
func demoHost(t *testing.T, path string) (*Packages, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(RuntimeDirEnv, filepath.Join(dir, "runtime"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	h := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	h.Spawning(func(*config.Config, map[string]string) map[string]string { return map[string]string{"PATH": path} })
	return h, cfg
}

// keptRunning is a feature that keeps the program demo running. It records each stop and start request from the host.
type keptRunning struct {
	Declared
	asked []string
}

func (k *keptRunning) Pause(_ context.Context, name string) func() {
	if name != "demo" {
		return nil
	}
	k.asked = append(k.asked, "stop")
	return func() { k.asked = append(k.asked, "start") }
}

// TestAProgramIsInstalledAgainWithWhatRunsItStopped verifies that installing an installed program changes nothing. When the program is
// installed again, the host stops what runs it, replaces its files and starts it again. The program can also refuse a caller.
func TestAProgramIsInstalledAgainWithWhatRunsItStopped(t *testing.T) {
	h, cfg := demoHost(t, "")
	source := []byte("the program")
	sum := sha256.Sum256(source)
	digest := hex.EncodeToString(sum[:])
	downloads := t.TempDir()
	t.Setenv(DownloadsEnv, downloads)
	if err := os.WriteFile(filepath.Join(downloads, digest), source, 0o600); err != nil {
		t.Fatal(err)
	}
	held := errors.New("Only a client on the server's computer changes demo.")
	feature := &keptRunning{Declared: Declared{Tools: []Package{{Name: "demo", About: "Shows an install", Feature: "Tests", Optional: true,
		NoProbe: true, Pin: Pin{Version: "1.0", Artifacts: map[string]Archives{"any": {{URL: "https://example.invalid/demo", SHA256: digest}}}},
		Binary: map[string]string{"posix": "demo", "win32": "demo"},
		Unpack: func(b *Build, archive string) error {
			if err := os.MkdirAll(b.Dir, 0o700); err != nil {
				return err
			}
			data, err := os.ReadFile(archive)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(b.Dir, "demo"), data, 0o700)
		},
		Holds: func(context.Context, *config.Config) error { return held }}}}}
	h.Register(feature)
	install := func(again bool) {
		t.Helper()
		if ok, err := h.Install(t.Context(), cfg, InstallArgs{Names: []string{"demo"}, Again: again}, nil); err != nil || !ok {
			t.Fatalf("Install(again=%v) = %v, %v", again, ok, err)
		}
	}
	install(false)
	got, err := h.Installed("demo", false)
	if err != nil || got == nil {
		t.Fatalf("Installed = %+v, %v, want demo installed", got, err)
	}
	before, err := os.Stat(got.Binary)
	if err != nil {
		t.Fatal(err)
	}
	install(false)
	if len(feature.asked) != 0 {
		t.Fatalf("installing an installed program asked its feature to %v, want nothing", feature.asked)
	}
	install(true)
	if !slices.Equal(feature.asked, []string{"stop", "start"}) {
		t.Fatalf("installing the program again asked its feature to %v, want it stopped, then started", feature.asked)
	}
	if after, err := os.Stat(got.Binary); err != nil || os.SameFile(before, after) {
		t.Errorf("the program is the same file after it was installed again (%v), want it replaced", err)
	}
	if ok, _ := h.Install(t.Context(), cfg, InstallArgs{Again: true}, nil); ok {
		t.Error("installing again without naming a program succeeded, want it refused")
	}
	if err := h.Allowed(t.Context(), cfg, []string{Node, "demo"}); !errors.Is(err, held) {
		t.Errorf("Allowed(node, demo) = %v, want demo's own refusal", err)
	}
	if err := h.Allowed(t.Context(), cfg, []string{Node, "no-such-program"}); err != nil {
		t.Errorf("Allowed(node) = %v, want it allowed", err)
	}
}

// TestAPackageManagerBuildsAProgram verifies that a program installed through a package manager is built into the store at its pinned
// version, listed and found by its command, and never put on PATH when it keeps off it, and that it says what the computer lacks to build it.
func TestAPackageManagerBuildsAProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in Go is a shell script")
	}
	bin := t.TempDir()
	h, cfg := demoHost(t, strings.Join([]string{bin, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	script := "#!/bin/sh\nmkdir -p \"$GOBIN\"\nprintf '#!/bin/sh\\n# %s\\n' \"$2\" > \"$GOBIN/demo-ls\"\nchmod 755 \"$GOBIN/demo-ls\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	h.Register(Declared{Tools: []Package{{Name: "demo", About: "Shows a build", Feature: "Tests", Optional: true, OffPath: true, NoProbe: true,
		Pin: Pin{Version: "1.2.3"}, Via: &Via{With: ViaGo, Module: "example.com/demo", Program: "demo-ls"}}}})
	run := &recording{}
	if ok, err := h.Install(t.Context(), cfg, InstallArgs{Names: []string{"demo"}}, run); err != nil || !ok {
		t.Fatalf("Install = %v, %v: %s", ok, err, strings.Join(run.lines, " "))
	}
	found, err := h.Resolve(cfg, "", "demo")
	if err != nil || found.Found != FoundStore || filepath.Base(found.Path()) != "demo-ls" {
		t.Fatalf("Resolve(demo) = %+v, %v, want demo-ls in the store", found, err)
	}
	if built, err := os.ReadFile(found.Path()); err != nil || !strings.Contains(string(built), "example.com/demo@v1.2.3") {
		t.Errorf("the built program is %q, %v, want it built from the pinned version", built, err)
	}
	if path := h.Path(bin); path != bin {
		t.Errorf("Path = %q, want a program off PATH left out", path)
	}
	if ok, err := h.Install(t.Context(), cfg, InstallArgs{Names: []string{"demo"}, Target: "darwin-riscv"}, nil); ok || err != nil {
		t.Errorf("staging for an unknown target = %v, %v, want it refused", ok, err)
	}
	if err := os.Remove(filepath.Join(bin, "go")); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("/usr/bin/go"); err == nil {
		return
	}
	again := &recording{}
	if ok, err := h.Install(t.Context(), cfg, InstallArgs{Names: []string{"demo"}, Again: true}, again); ok || err != nil || !again.wrote("Install Go") {
		t.Errorf("Install without Go = %v, %v: %s, want it said that Go is missing", ok, err, strings.Join(again.lines, " "))
	}
	if got, err := h.Installed("demo", false); err != nil || got == nil {
		t.Errorf("Installed after a failed install = %+v, %v, want the working copy kept", got, err)
	}
}

// TestPackageManagersGetTheirArguments verifies the arguments each Node package manager installs into a folder with, that an install through
// one lays its files out flat, which command a package manager leaves on each system, and what an update may move to.
func TestPackageManagersGetTheirArguments(t *testing.T) {
	for manager, want := range map[string][]string{
		"npm":  {"install", "--prefix", "/srv/entry", "--loglevel=error", "--no-fund", "--no-audit"},
		"pnpm": {"add", "--dir", "/srv/entry", "--config.node-linker=hoisted", "--config.package-import-method=copy"},
		"yarn": {"--cwd", "/srv/entry", "add"},
	} {
		if got := nodeArgs(manager, "/srv/entry"); !slices.Equal(got, want) {
			t.Errorf("%s install arguments = %v, want %v", manager, got, want)
		}
	}
	for _, c := range []struct {
		with, target, want string
	}{
		{ViaNode, "linux-x64", "node_modules/.bin/demo"}, {ViaNode, "win32-x64", "node_modules/.bin/demo.cmd"},
		{ViaPython, "darwin-arm64", "venv/bin/demo"}, {ViaPython, "win32-arm64", "venv/Scripts/demo.exe"},
		{ViaGo, "linux-arm64", "bin/demo"}, {ViaGo, "win32-x64", "bin/demo.exe"},
	} {
		if got := (&Via{With: c.with, Program: "demo"}).binary("entry", c.target); got != filepath.Join("entry", filepath.FromSlash(c.want)) {
			t.Errorf("command for a %s package on %s = %q, want %s", c.with, c.target, got, c.want)
		}
	}
	for _, c := range []struct {
		version, locked string
		major, want     bool
	}{
		{"2.3.0", "2.2.12", true, true}, {"3.0.0", "2.2.12", true, false}, {"3.0.0", "2.2.12", false, true},
		{"2.3.0-beta.1", "2.2.12", true, false}, {"7.1.0-beta.4", "7.1.0-beta.3", true, true}, {"7.2.0-beta.1", "7.1.0-beta.3", true, false},
		{"7.1.0", "7.1.0-beta.3", true, true}, {"1.0.0", "", true, true},
	} {
		if got := follows(c.version, c.locked, c.major); got != c.want {
			t.Errorf("follows(%s, %s, %v) = %v, want %v", c.version, c.locked, c.major, got, c.want)
		}
	}
}

// TestARunOverEveryProgramLeavesOutTheHeldOnes verifies that a check and an update for all programs leave out a program when its owner
// keeps it from the caller (Package.Holds). They do not report or repair it when it is damaged, and they do not look up its newest version.
// Both include it for a caller that may change it.
func TestARunOverEveryProgramLeavesOutTheHeldOnes(t *testing.T) {
	h, cfg := demoHost(t, "")
	source := []byte("the program")
	sum := sha256.Sum256(source)
	digest := hex.EncodeToString(sum[:])
	downloads := t.TempDir()
	t.Setenv(DownloadsEnv, downloads)
	// The other programs ask for their newest versions here, where nothing listens, instead of upstream.
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, "http://127.0.0.1:1")
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	if err := os.WriteFile(filepath.Join(downloads, digest), source, 0o600); err != nil {
		t.Fatal(err)
	}
	var held error
	var looked atomic.Int32
	h.Register(Declared{Tools: []Package{{Name: "demo", About: "Shows a refusal", Feature: "Tests", Optional: true, NoProbe: true,
		Pin:    Pin{Version: "1.0", Artifacts: map[string]Archives{"any": {{URL: "https://example.invalid/demo", SHA256: digest}}}},
		Binary: map[string]string{"posix": "demo", "win32": "demo"},
		Unpack: func(b *Build, archive string) error {
			if err := os.MkdirAll(b.Dir, 0o700); err != nil {
				return err
			}
			data, err := os.ReadFile(archive)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(b.Dir, "demo"), data, 0o700)
		},
		Latest: func(*config.Config, string, string) ([]string, error) {
			looked.Add(1)
			return []string{"1.0"}, nil
		},
		Holds: func(context.Context, *config.Config) error { return held }}}})
	if ok, err := h.Install(t.Context(), cfg, InstallArgs{Names: []string{"demo"}}, nil); err != nil || !ok {
		t.Fatalf("Install = %v, %v", ok, err)
	}
	got, err := h.Installed("demo", false)
	if err != nil || got == nil {
		t.Fatalf("Installed = %+v, %v, want demo installed", got, err)
	}
	if err := os.Remove(got.Binary); err != nil {
		t.Fatal(err)
	}
	// The context is already over, so the lookups for the other programs end at once. demo's own lookup does not use the context.
	over, end := context.WithCancel(t.Context())
	end()
	for _, c := range []struct {
		held  error
		takes bool
	}{{errors.New("Only a client on the server's computer changes demo."), false}, {nil, true}} {
		held = c.held
		run := &recording{}
		if _, err := h.Check(t.Context(), cfg, nil, run); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(got.Binary); (err == nil) != c.takes || run.wrote("demo ") != c.takes {
			t.Errorf("a check of every program with demo held %t: repaired %t, said %q, want it taken up %t", c.held != nil, err == nil, run.lines, c.takes)
		}
		looked.Store(0)
		if _, err := h.Update(over, cfg, nil, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("Update under a context that is over = %v, want it canceled", err)
		}
		if (looked.Load() > 0) != c.takes {
			t.Errorf("an update of every program with demo held %t looked its version up %d times, want it taken up %t", c.held != nil,
				looked.Load(), c.takes)
		}
	}
}
