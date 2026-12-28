// Package packages declares the Impeccable engine, the program the Impeccable skill and its design checks run.
package packages

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	designconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/engine"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
)

// Impeccable is the package and command name of the Impeccable engine. It stays on PATH, where the skill's own launcher looks for it
// before it would download an engine itself.
const Impeccable = "impeccable"

// checksums is the skill's own list of the engine digests it accepts.
const checksums = payload.ImpeccableSkill + "/scripts/engine-checksums.txt"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{impeccable(packages.Pins(lock)[Impeccable])}})
}

// asset returns the release file that serves target. Windows on ARM runs the x64 build, the only one there is for Windows.
func asset(target string) (string, error) {
	switch strings.TrimSuffix(target, "-musl") {
	case "darwin-arm64", "darwin-x64", "linux-arm64", "linux-x64":
		return "impeccable-" + strings.TrimSuffix(target, "-musl"), nil
	case "win32-x64", "win32-arm64":
		return "impeccable-windows-x64.exe", nil
	}
	return "", fmt.Errorf("Impeccable does not publish an engine for %s.", target)
}

func impeccable(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: Impeccable, About: "Checks and refines interfaces for the Impeccable skill", Feature: "Design skills", Section: designconfig.Key,
		Optional: true, Pin: pin,
		Gaps:     map[string]string{packages.Android: "Impeccable does not publish an engine for Android"},
		Emulated: []string{"win32-arm64"},
		Binary:   map[string]string{"posix": "impeccable", "win32": "impeccable.exe"},
		URLs: func(version, target string) ([]string, error) {
			name, err := asset(target)
			if err != nil {
				return nil, err
			}
			return []string{engine.Releases + "/engine-v" + version + "/" + name}, nil
		},
		// The skill that comes with icebath pins its engine version, so an update goes back to that version.
		Latest: func(*config.Config, string, string) ([]string, error) { return []string{pin.Version}, nil },
		// Only an engine the skill lists a digest for may run, never one judged by what its download happens to be.
		Digest: func(_ *config.Config, version, url string) (string, error) {
			data, err := payload.File(checksums)
			if err != nil {
				return "", err
			}
			digest := engine.Digest(bytes.NewReader(data), version, path.Base(url))
			if digest == "" {
				return "", fmt.Errorf("The Impeccable skill has no checksum for engine %s (%s).", version, path.Base(url))
			}
			return digest, nil
		},
		Source: func(env httpx.Env, url string) string {
			base := strings.TrimRight(strings.TrimSpace(env(engine.BaseEnv)), "/")
			if rest, ok := strings.CutPrefix(url, engine.Releases); ok && base != "" {
				return base + rest
			}
			return url
		},
		// The download is the program itself rather than an archive.
		Unpack: func(b *packages.Build, archive string) error {
			if err := os.MkdirAll(b.Dir, 0o777); err != nil {
				return err
			}
			program := filepath.Join(b.Dir, "impeccable")
			if strings.HasPrefix(b.Target, "win32") {
				program += ".exe"
			}
			if err := fsx.Copy(archive, program); err != nil {
				return err
			}
			return os.Chmod(program, 0o755)
		},
		// The pinned digest vouches for the program. The skill's own launcher trusts it the same way.
		NoProbe: true,
	}
}
