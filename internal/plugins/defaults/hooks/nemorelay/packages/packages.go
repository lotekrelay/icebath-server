package packages

import (
	"context"
	_ "embed"

	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	nemorelayconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
)

//go:embed extras.json
var extras []byte

// declared is the pinned Python package set the NeMo Relay runtimes run in.
type declared struct {
	packages.Declared
	runtimes *runtimes.Runtimes
}

// Pause stops the runtimes while their Python package set is replaced.
func (d declared) Pause(ctx context.Context, name string) func() {
	if name != nemorelayconfig.Extra {
		return nil
	}
	return d.runtimes.Pause(ctx)
}

// Register declares the pinned Python package set the runtimes of rt run in.
func Register(registry *packages.Registry, rt *runtimes.Runtimes) {
	registry.Register(declared{runtimes: rt, Declared: packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		nemorelayconfig.Extra: {Title: "NeMo Relay", About: "Runs NeMo Relay plugins on agent activity", Feature: "Plugins", Section: nemorelayconfig.Key},
	})}})
}
