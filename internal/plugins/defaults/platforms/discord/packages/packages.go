// Package packages declares libdave, the library that encrypts Discord voice calls.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	discordconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/discord/config"
)

// Libdave is the package name of Discord's end-to-end encryption library.
const Libdave = "libdave"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{libdave(packages.Pins(lock)[Libdave])}})
}

// libdave defines the library icebath loads for voice calls. icebath knows the C interface for this version only, so libdave does not offer
// other upstream versions.
func libdave(pin packages.Pin) packages.Package {
	return packages.Loaded(packages.Package{
		Name: Libdave, About: "Encrypts Discord voice calls", Feature: "Chat apps", Section: discordconfig.Key, Optional: true, OffPath: true,
		NoProbe: true, Nested: true, Pin: pin,
		Gaps: map[string]string{packages.Android: "Discord does not publish libdave for Android",
			"win32-arm64": "Discord does not publish libdave for Windows on ARM"},
		Binary: map[string]string{"darwin-arm64": "lib/libdave.dylib", "darwin-x64": "lib/libdave.dylib", "win32": "bin/libdave.dll",
			"posix": "lib/libdave.so"},
	})
}
