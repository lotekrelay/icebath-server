package store

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	widgetsconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/pet"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Options lists the installed pets as choices for a setting: each pet's name, with its title.
func (s *Store) Options() []config.Option {
	installed, _, err := s.List()
	if err != nil {
		return nil
	}
	out := make([]config.Option, 0, len(installed))
	for _, p := range installed {
		out = append(out, config.Option{Value: p.Name, Title: cmp.Or(p.Title, p.Name)})
	}
	return out
}

// Named returns the Pet setting in cfg, which picks the pet for /pet, or "" when the setting is blank.
func Named(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(widgetsconfig.PetName))
}

// Shown returns the installed pet that /pet shows for named: the pet with that name or title. When named is blank it is the pet in the Pet
// setting, and when that is blank too, the only installed pet. Its error says what to do when there is no such pet.
func (s *Store) Shown(cfg *config.Config, named string) (Installed, error) {
	if named = strings.TrimSpace(named); named != "" {
		found, err := s.called(named)
		if errors.Is(err, ErrNoPet) {
			return Installed{}, fmt.Errorf("No pet named %s is installed. /pets list shows the installed pets.", named)
		}
		return found, err
	}
	if set := Named(cfg); set != "" {
		found, err := s.called(set)
		if errors.Is(err, ErrNoPet) {
			return Installed{}, fmt.Errorf("The pet %s that %s names is not installed. Choose another with /settings %s.", set,
				widgetsconfig.PetName, widgetsconfig.PetName)
		}
		return found, err
	}
	installed, _, err := s.List()
	switch {
	case err != nil:
		return Installed{}, fmt.Errorf("The installed pets could not be read: %s", strs.Full(err.Error()))
	case len(installed) == 0:
		return Installed{}, errors.New("No pet is installed yet. /pets install <name> installs a pet from /pets index, and /hatch draws your own.")
	case len(installed) > 1:
		return Installed{}, fmt.Errorf("Say which pet to show, such as /pet %s, or set it with /settings %s: %s are installed, and "+
			"/pets list shows them.", installed[0].Name, widgetsconfig.PetName, strs.Count(len(installed), "pet"))
	}
	return installed[0], nil
}

// called returns the installed pet that text names: by its name, by the name text slugs to, or by its title in any letter case.
func (s *Store) called(text string) (Installed, error) {
	for _, name := range []string{text, pet.Slug(text)} {
		found, err := s.Find(name)
		if err == nil || !errors.Is(err, ErrNoPet) {
			return found, err
		}
	}
	installed, _, err := s.List()
	if err != nil {
		return Installed{}, err
	}
	for _, p := range installed {
		if strings.EqualFold(strings.TrimSpace(p.Title), text) {
			return p, nil
		}
	}
	return Installed{}, ErrNoPet
}
