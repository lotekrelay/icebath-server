// Package packages declares the sidecar that connects icebath to iMessage through Photon, a Node project icebath ships.
package packages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"

	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	photonconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/photon/gateway"
)

// declared is the sidecar, with the running ones that are stopped while it is replaced.
type declared struct {
	packages.Declared
	sidecars *gateway.Sidecars
}

// Pause stops the running sidecars while their program is replaced.
func (d declared) Pause(_ context.Context, name string) func() { return d.sidecars.Pause(name) }

func Register(registry *packages.Registry, sidecars *gateway.Sidecars) {
	project := gateway.Sidecar()
	registry.Register(declared{sidecars: sidecars, Declared: packages.Declared{Tools: []packages.Package{{
		Name: photonconfig.Program, About: "Connects iMessage through Photon", Feature: "Chat apps", Section: photonconfig.Key, Optional: true,
		OffPath: true, NoProbe: true, Pin: packages.Pin{Version: version(project)},
		Binary: map[string]string{"posix": "index.mjs", "win32": "index.mjs"},
		Via:    &packages.Via{With: packages.ViaNode, Project: project},
		Stage:  gateway.Patch,
	}}}})
}

// version returns the version in the project's package.json with a digest of its files, so a changed script or lock is another version.
func version(project fs.FS) string {
	sum := sha256.New()
	err := fs.WalkDir(project, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(project, name)
		if err != nil {
			return err
		}
		sum.Write([]byte(name + "\x00"))
		sum.Write(data)
		return nil
	})
	manifest, read := fs.ReadFile(project, "package.json")
	var about struct {
		Version string `json:"version"`
	}
	if err != nil || read != nil || json.Unmarshal(manifest, &about) != nil || about.Version == "" {
		panic("photon: the embedded sidecar has no readable package.json")
	}
	return about.Version + "+" + hex.EncodeToString(sum.Sum(nil))[:8]
}
