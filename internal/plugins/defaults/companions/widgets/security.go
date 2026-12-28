package widgets

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	widgetsconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/store"
	"github.com/lotekrelay/icebath-server/v2/internal/security"
	"github.com/lotekrelay/icebath-server/v2/pkg/pet"
)

type checks struct{}

func registerSecurity(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "widgets.pet_index", Title: "Pet download source", Run: index}}
}

// index flags a pet catalog URL using plain HTTP, which allows network tampering with downloaded pets.
func index(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	address := store.IndexOf(cfg)
	if !security.Cleartext(address) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Pet index uses plain HTTP",
		About: "An attacker on the network between this computer and " + security.Shown(address) + " could modify the catalog and serve " +
			"untrusted pets.",
		Fix:     "Set an https:// URL with /settings " + widgetsconfig.PetIndex + ".",
		Repairs: "Resets Pet index to " + pet.Index + ".",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(widgetsconfig.PetIndex, nil); err != nil {
				return "", err
			}
			return "Reset Pet index to " + pet.Index + ".", nil
		}}}, nil
}
