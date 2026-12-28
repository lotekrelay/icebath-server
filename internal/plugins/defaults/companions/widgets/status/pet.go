package status

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/hatchery"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/store"
	"github.com/lotekrelay/icebath-server/v2/internal/status"
	"github.com/lotekrelay/icebath-server/v2/pkg/pet"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// states maps hatchery states to display labels, built on first use.
var states = sync.OnceValue(func() map[string]string {
	return map[string]string{hatchery.Drawing: "drawing looks", hatchery.Picking: "waiting for a pick", hatchery.Hatching: "drawing moves",
		hatchery.Ready: "waiting to be kept", hatchery.Stopped: "stopped"}
})

// pet reports which pet /pet shows, with the installed pets under it. In full mode it adds the pets that cannot be loaded, the folder, the
// index and the unfinished hatches.
func (r report) pet(ask status.Ask) status.Row {
	cfg := ask.Config
	row := status.Row{Label: "Pet", Value: "None installed", Mark: status.Off}
	installed := status.Row{Label: "Installed pets", Value: "None", Mark: status.Off}
	pets, broken, err := r.pets.List()
	switch {
	case err != nil:
		row.Value, row.Mark = "Can't be shown", status.Bad
		installed.Value, installed.Mark, installed.Notes = "Can't be read", status.Bad, []string{strs.Full(err.Error())}
	case len(pets) > 0:
		hatched, downloaded := 0, 0
		for _, p := range pets {
			switch {
			case p.Hatched():
				hatched++
			case p.Downloaded:
				downloaded++
			}
		}
		parts := []string{strs.Count(len(pets), "pet")}
		if hatched > 0 {
			parts = append(parts, strs.Number(float64(hatched))+" hatched")
		}
		if downloaded > 0 {
			parts = append(parts, strs.Number(float64(downloaded))+" downloaded")
		}
		installed.Value, installed.Mark = strings.Join(parts, ", "), status.Plain
		if shown, err := r.pets.Shown(cfg, ""); err != nil {
			row.Value, row.Mark, row.Notes = "The pet each /pet names", status.Plain, nil
			if named := store.Named(cfg); named != "" {
				row.Value, row.Mark, row.Notes = named+" is not installed", status.Warn, []string{strs.Full(err.Error())}
				if slices.ContainsFunc(broken, func(b pet.Broken) bool { return b.Name == named || b.Name == pet.Slug(named) }) {
					row.Value = named + " can't be loaded"
				}
			}
		} else {
			row.Value, row.Mark = cmp.Or(shown.Title, shown.Name), status.Good
		}
	}
	if ask.Depth != status.Brief {
		for _, b := range broken {
			installed.Rows = append(installed.Rows, status.Row{Label: b.Name, Value: "Can't be loaded", Mark: status.Warn,
				Notes: []string{strs.Full(b.Why)}})
		}
	}
	row.Rows = append(row.Rows, installed)
	if ask.Depth == status.Brief {
		return row
	}
	row.Rows = append(row.Rows, status.Row{Label: "Folder", Value: r.pets.Dir()}, status.Row{Label: "Index", Value: store.IndexOf(cfg)})
	going := status.Row{Label: "Hatches"}
	labels := states()
	for _, it := range r.hatches.List(cfg.Profile()) {
		if it.Ended() {
			continue
		}
		hatch := status.Row{Label: it.Title, Value: cmp.Or(labels[it.State], it.State) + ", " + strs.Count(it.Images, "image") + " drawn"}
		switch it.State {
		case hatchery.Stopped:
			hatch.Mark = status.Warn
		case hatchery.Drawing, hatchery.Hatching:
			hatch.Mark = status.Good
		}
		going.Rows = append(going.Rows, hatch)
	}
	// Omit the hatches row when no hatches are active.
	if len(going.Rows) > 0 {
		going.Value = strs.Number(float64(len(going.Rows))) + " not finished"
		row.Rows = append(row.Rows, going)
	}
	return row
}
