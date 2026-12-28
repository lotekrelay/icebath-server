// Package engine locates and verifies the Impeccable engine binary.
package engine

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	"github.com/lotekrelay/icebath-server/v2/pkg/proc"
)

// Releases is the base URL for engine releases, and BaseEnv is the variable that sets another base URL for the downloads.
const (
	Releases = "https://github.com/pbakaus/impeccable/releases/download"
	BaseEnv  = "IMPECCABLE_DOWNLOAD_BASE"
)

// probeLimit bounds how long an engine may take to say what it is.
const probeLimit = 15 * time.Second

// Engine resolution sources.
const (
	// Configured in settings or IMPECCABLE_BIN.
	Named = "named"
	// Installed in the user's home folder by Impeccable's installer.
	Home = "home"
	// Downloaded by Impeccable's own launcher, and verified against the pinned checksum.
	Cached = "cached"
	// Installed by icebath as a managed program.
	Managed = "managed"
	// Found on PATH.
	Path = "path"
)

// Engine describes a resolved Impeccable engine binary.
type Engine struct {
	Program string
	Version string
	Source  string
}

// Error stores user-facing diagnostic lines when no engine is available.
type Error struct {
	Lines []string
}

func (e *Error) Error() string { return strings.Join(e.Lines, "\n") }

// Resolver locates and probes the Impeccable engine matching launcher rules.
type Resolver struct {
	// Launcher folder containing VERSION and engine-checksums.txt.
	Scripts string
	// Process environment containing HOME, PATH, and IMPECCABLE_* variables.
	Env map[string]string
	// Configured binary path from settings or IMPECCABLE_BIN.
	Named string
	// Cache root folder for Impeccable's own launchers, from settings, IMPECCABLE_HOME, or ~/.impeccable.
	Folder string
	// The engine icebath installed as a managed program, and its version. Both are empty when it is not installed.
	Program, Version string
	// Target OS and architecture; defaults to runtime values when empty.
	GOOS, GOARCH string
}

func (r *Resolver) goos() string {
	if r.GOOS != "" {
		return r.GOOS
	}
	return runtime.GOOS
}

// platform maps GOOS and GOARCH to release asset OS and architecture names.
// On Windows, processor environment variables select ARM64 even under x64 emulation.
func (r *Resolver) platform() (string, string) {
	system := "unknown"
	switch r.goos() {
	case "darwin", "linux", "windows":
		system = r.goos()
	}
	goarch := r.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	arch := "unknown"
	switch goarch {
	case "arm64":
		arch = "arm64"
	case "amd64":
		arch = "x64"
	}
	if system == "windows" {
		arch = "x64"
		if goarch == "arm64" || strings.EqualFold(r.Env["PROCESSOR_ARCHITECTURE"], "ARM64") ||
			strings.EqualFold(r.Env["PROCESSOR_ARCHITEW6432"], "ARM64") {
			arch = "arm64"
		}
	}
	return system, arch
}

func (r *Resolver) exe() string {
	if r.goos() == "windows" {
		return ".exe"
	}
	return ""
}

// home returns the user's home folder from the configured environment.
func (r *Resolver) home() string {
	if r.goos() == "windows" {
		if home := r.Env["USERPROFILE"]; home != "" {
			return home
		}
	}
	if home := r.Env["HOME"]; home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return home
}

// root returns the base folder in which Impeccable's own launchers keep their engine downloads.
func (r *Resolver) root() string {
	if r.Folder != "" {
		return fsx.ExpandHome(r.Folder)
	}
	return filepath.Join(r.home(), ".impeccable")
}

// Pinned returns the engine version pinned in VERSION.
func (r *Resolver) Pinned() string {
	data, err := os.ReadFile(filepath.Join(r.Scripts, "VERSION"))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.ReplaceAll(string(data), "\r", ""), "\n")
	return strings.TrimSpace(line)
}

// Asset returns the release asset filename for the target platform.
func (r *Resolver) Asset() string {
	system, arch := r.platform()
	return "impeccable-" + system + "-" + arch + r.exe()
}

// Cache returns where Impeccable's own launchers keep the pinned engine binary.
func (r *Resolver) Cache() string {
	return filepath.Join(r.root(), "bin", r.Pinned(), "impeccable"+r.exe())
}

// launcher returns the launcher script path passed to the engine.
func (r *Resolver) launcher() string {
	if r.goos() == "windows" {
		return filepath.Join(r.Scripts, "impeccable.cmd")
	}
	return filepath.Join(r.Scripts, "impeccable")
}

// exports returns the IMPECCABLE_* environment variables required by the engine.
func (r *Resolver) exports() map[string]string {
	out := map[string]string{"IMPECCABLE_SKILL_DIR": r.Env["IMPECCABLE_SKILL_DIR"], "IMPECCABLE_SELF": r.Env["IMPECCABLE_SELF"],
		"IMPECCABLE_HOME": r.root(), BaseEnv: r.base()}
	if out["IMPECCABLE_SKILL_DIR"] == "" {
		out["IMPECCABLE_SKILL_DIR"] = filepath.Dir(r.Scripts)
	}
	if out["IMPECCABLE_SELF"] == "" {
		out["IMPECCABLE_SELF"] = r.launcher()
	}
	return out
}

func (r *Resolver) base() string {
	if base := strings.TrimRight(r.Env[BaseEnv], "/"); base != "" {
		return base
	}
	return Releases
}

// environ merges r.Env, r.exports, and extra into a process environment slice.
func (r *Resolver) environ(extra map[string]string) []string {
	env := map[string]string{}
	for k, v := range r.Env {
		env[k] = v
	}
	for k, v := range r.exports() {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	return proc.Environ(env)
}

// Command builds an exec.Cmd to run the engine with the launcher environment.
func (r *Resolver) Command(ctx context.Context, engine Engine, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, engine.Program, args...)
	cmd.Env = r.environ(nil)
	proc.HideWindow(cmd)
	return cmd
}

// probe runs engine-probe on program and returns its reported version and whether it responded as the Impeccable engine.
func (r *Resolver) probe(ctx context.Context, program string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "engine-probe")
	cmd.Env = r.environ(map[string]string{"IMPECCABLE_LAUNCHER_PROBE": "1"})
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "impeccable-engine") {
			continue
		}
		if fields := strings.Fields(line); len(fields) >= 2 {
			return fields[1], true
		}
		return "", true
	}
	return "", false
}

// digest returns the pinned SHA-256 hex digest for version and asset, or empty if unpinned.
func (r *Resolver) digest(version, asset string) string {
	f, err := os.Open(filepath.Join(r.Scripts, "engine-checksums.txt"))
	if err != nil {
		return ""
	}
	defer f.Close()
	return Digest(f, version, asset)
}

// Digest returns the SHA-256 hex digest that the skill's checksum list gives for version and asset, or an empty string when they are not in
// the list.
func Digest(list io.Reader, version, asset string) string {
	scanner := bufio.NewScanner(list)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") || strings.HasPrefix(fields[0], ";") {
			continue
		}
		if len(fields) >= 3 && fields[0] == version && strings.EqualFold(fields[1], asset) {
			return strings.ToLower(fields[2])
		}
	}
	return ""
}

// digests returns the expected SHA-256 digests for the host platform, including x64 on Windows ARM64.
func (r *Resolver) digests() (string, string) {
	version := r.Pinned()
	system, arch := r.platform()
	x64 := ""
	if system == "windows" && arch == "arm64" {
		x64 = r.digest(version, "impeccable-windows-x64.exe")
	}
	return r.digest(version, r.Asset()), x64
}

func vouches(digest, own, x64 string) bool {
	digest = strings.ToLower(digest)
	return digest != "" && (digest == own || digest == x64)
}

func hash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return ""
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// stamp reads the digest and file version from a .verified stamp file.
func stamp(path string) (string, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	digest, version := "", ""
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r", ""), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		digest, version = fields[0], ""
		if len(fields) > 1 {
			version = fields[1]
		}
	}
	return digest, version
}

// seal writes a .verified stamp alongside path with its SHA-256 digest and fsx.Version.
func (r *Resolver) seal(path, digest, version string) {
	end := "\n"
	if r.goos() == "windows" {
		end = "\r\n"
	}
	_ = os.WriteFile(path+".verified", []byte(digest+" "+version+end), 0o644)
}

// verified reports whether path matches a valid .verified stamp or the pinned SHA-256 digest, sealing settled files after verification.
func (r *Resolver) verified(path string) bool {
	own, x64 := r.digests()
	version, settled := fsx.Settled(path)
	sealed, at := stamp(path + ".verified")
	if sealed != "" && settled && version != "" && at == version && vouches(sealed, own, x64) {
		return true
	}
	if actual := hash(path); vouches(actual, own, x64) {
		if settled && version != "" && fsx.Version(path) == version {
			r.seal(path, actual, version)
		}
		return true
	}
	return false
}

func executable(path string) bool {
	return path != "" && fsx.Executable(path)
}

// Find searches the configured, home, cached, managed, and PATH locations for a usable Impeccable engine and returns skipped candidates.
func (r *Resolver) Find(ctx context.Context) (Engine, []string, error) {
	var passed []string
	if r.Named != "" {
		named := fsx.ExpandHome(r.Named)
		if executable(named) {
			version, _ := r.probe(ctx, named)
			return Engine{Program: named, Version: version, Source: Named}, passed, nil
		}
		passed = append(passed, fmt.Sprintf("Configured engine path %s is not executable.", named))
	}
	version := r.Pinned()
	home := filepath.Join(r.home(), ".impeccable", "bin", "impeccable"+r.exe())
	if executable(home) {
		if probed, ok := r.probe(ctx, home); ok {
			return Engine{Program: home, Version: probed, Source: Home}, passed, nil
		}
		passed = append(passed, home+" did not respond as the Impeccable engine.")
	}
	if cached := r.Cache(); version != "" && executable(cached) {
		if r.verified(cached) {
			return Engine{Program: cached, Version: version, Source: Cached}, passed, nil
		}
		passed = append(passed, fmt.Sprintf("%s does not match the pinned checksum for engine %s and will not run.", cached, version))
	}
	if executable(r.Program) {
		return Engine{Program: r.Program, Version: r.Version, Source: Managed}, passed, nil
	}
	found := packages.Lookup("impeccable", r.Env)
	if found == "impeccable" {
		found, _ = exec.LookPath("impeccable")
	}
	if found != "" {
		if probed, ok := r.probe(ctx, found); ok {
			return Engine{Program: found, Version: probed, Source: Path}, passed, nil
		}
		passed = append(passed, found+" on PATH did not respond as the Impeccable engine.")
	}
	return Engine{}, passed, &Error{Lines: append(passed, engineOf(version)+" is not installed.")}
}

// engineOf formats the engine name with an optional version.
func engineOf(version string) string {
	if version == "" {
		return "The Impeccable engine"
	}
	return "Impeccable engine " + version
}
