package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Unit states.
const (
	UnitStopped  = "stopped"
	UnitStarting = "starting"
	UnitRunning  = "running"
	// UnitWaiting is a unit that ended and restarts automatically.
	UnitWaiting = "waiting"
	// UnitFailed is a unit that cannot start until something changes.
	UnitFailed = "failed"
)

// unitSettle is how long the runner waits after it hears that units moved before it reads them again, so changes that come together are
// read once.
const unitSettle = 100 * time.Millisecond

// Unit is one process that a service runs for one profile or for all profiles. It can be started, stopped and restarted separately from the
// service.
type Unit struct {
	// Name is the word that names the unit within its service, and Title is for a person.
	Name  string `json:"name"`
	Title string `json:"title"`
	// Profile is the unit's profile, or empty when all profiles share the unit.
	Profile string    `json:"profile,omitempty"`
	State   string    `json:"state"`
	Since   time.Time `json:"since,omitzero"`
	PID     int       `json:"pid,omitempty"`
	// Said is the state for a person, and Unwell is why the unit does not work as wanted, or empty.
	Said   string `json:"said,omitempty"`
	Unwell string `json:"unwell,omitempty"`
	// Verbs lists the control verbs that the unit accepts in its current state.
	Verbs []string `json:"verbs,omitempty"`
}

// Message returns u as clients get it.
func (u Unit) Message() *runnerv1.Unit {
	return &runnerv1.Unit{Name: u.Name, Title: u.Title, Profile: u.Profile, State: u.State, Since: stamped(u.Since), Pid: int32(u.PID),
		Said: u.Said, Unwell: u.Unwell, Verbs: u.Verbs}
}

// same reports whether u and other are one unit in one state.
func (u Unit) same(other Unit) bool {
	return u.Name == other.Name && u.Title == other.Title && u.Profile == other.Profile && u.State == other.State &&
		u.Since.Equal(other.Since) && u.PID == other.PID && u.Said == other.Said && u.Unwell == other.Unwell &&
		slices.Equal(u.Verbs, other.Verbs)
}

// Acted is what a control verb did to a unit.
type Acted struct {
	// Done says what happened in a sentence, empty when Refusal says why nothing did.
	Done string
	// Refusal is why the service's checks did not let the unit start, and Hint is what to do about it.
	Refusal, Hint string
	// Notes are what a person should know about how the unit started.
	Notes []string
	// Task is the background job that does the work, nil when the work was done as the verb returned.
	Task *Task
	// Unit is the unit after the verb. The runner sets it, and it is nil when this process does not run the unit.
	Unit *Unit
}

// Said puts what the verb did, its notes and its refusal into one text for a slash command. A refusal becomes an error, which starts with
// the work done before it.
func (a Acted) Said() (string, error) {
	lines := slices.Clone(a.Notes)
	if a.Done != "" {
		lines = append(lines, a.Done)
	}
	if a.Refusal != "" {
		return "", errors.New(strings.Join(append(lines, strings.TrimSpace(a.Refusal+" "+a.Hint)), "\n"))
	}
	return strings.Join(lines, "\n"), nil
}

// Keeper is an optional Starter ability for a service that runs separate processes for profiles.
type Keeper interface {
	Starter
	// Units returns the processes that cfg's profile has, running or not. The runner calls it after every change, so it reads only data on
	// this computer.
	Units(ctx context.Context, cfg *config.Config) []Unit
	// HoldsUnit reports whether verb on unit lowers a protection, so only a caller who may lower one runs it.
	HoldsUnit(unit, verb string) bool
	// ControlUnit runs verb on the unit of cfg's profile and returns when it is done, or when a background job does it. It refuses a unit
	// the service does not have with NoUnit and a verb the unit does not take with NoVerb.
	ControlUnit(ctx context.Context, cfg *config.Config, unit, verb string) (Acted, error)
	// FollowUnits calls moved each time the result from Units may have changed for some profile, until ctx ends. It does not have to call
	// moved when settings change. moved returns at once.
	FollowUnits(ctx context.Context, moved func())
}

// NoUnit is the error for a unit service does not have, where names are the ones it has.
func NoUnit(service, unit string, names ...string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Sprintf("%s has no unit named %s. It has %s.", service, strs.Typed(unit), strs.And(names)))
}

// NoVerb is the error for a verb the unit titled title does not take, where takes are the ones it does.
func NoVerb(title, verb string, takes ...string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s takes %s, not %s.", title, strs.Or(takes), strs.Typed(verb)))
}

// keeping returns the service named name when it runs separate units.
func (r *Runner) keeping(name string) (Keeper, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	var known []Standing
	for _, starter := range r.starters() {
		service := starter.Service()
		if service.Name != name {
			known = append(known, Standing{Service: service})
			continue
		}
		if keeper, ok := starter.(Keeper); ok {
			return keeper, nil
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, service.Title+" does not run any units. Leave the unit out to control the "+
			"whole service.")
	}
	return nil, connect.NewError(connect.CodeNotFound, unknownService(name, known).Error())
}

// HoldsUnit reports whether verb on a unit in the service named name lowers a protection. When this process does not know the service,
// every verb counts as one that lowers a protection, because only the process that runs the service has the answer.
func (r *Runner) HoldsUnit(name, unit, verb string) bool {
	keeper, err := r.keeping(name)
	return err != nil || keeper.HoldsUnit(strings.ToLower(strings.TrimSpace(unit)), strings.ToLower(strings.TrimSpace(verb)))
}

// ControlUnit runs verb on a unit in the service named name for cfg's profile and returns what it did. When pid is another icebath process,
// it asks that process to run the verb.
func (r *Runner) ControlUnit(ctx context.Context, cfg *config.Config, name, unit, verb string, pid int) (Acted, error) {
	unit, verb = strings.ToLower(strings.TrimSpace(unit)), strings.ToLower(strings.TrimSpace(verb))
	if !slices.Contains(Verbs, verb) {
		return Acted{}, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Valid service actions are %s, not %q.", strs.Or(Verbs), verb))
	}
	if pid != 0 && pid != os.Getpid() {
		return r.askUnit(pid, cfg.Profile(), name, unit, verb)
	}
	keeper, err := r.keeping(name)
	if err != nil {
		return Acted{}, err
	}
	acted, err := keeper.ControlUnit(ctx, cfg, unit, verb)
	// Read the units again first, so the services show the unit's new state by the time the caller hears that the verb is done.
	r.services.mu.Lock()
	t := r.find(name)
	r.services.mu.Unlock()
	if t != nil {
		r.count(context.WithoutCancel(ctx), t, keeper)
	}
	if err != nil {
		return Acted{}, err
	}
	units := keeper.Units(context.WithoutCancel(ctx), cfg)
	if at := slices.IndexFunc(units, func(u Unit) bool { return u.Name == unit }); at >= 0 {
		acted.Unit = &units[at]
	}
	return acted, nil
}

// askUnit asks the icebath process pid to run verb on a unit in its service named name for profile.
func (r *Runner) askUnit(pid int, profile, name, unit, verb string) (Acted, error) {
	found, id, ok := r.pageOf(pid)
	if !ok {
		return Acted{}, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Sprintf("No running icebath process with PID %d has active services on this machine.", pid))
	}
	standings := found.standings()
	at := slices.IndexFunc(standings, func(s Standing) bool { return s.Name == strings.ToLower(strings.TrimSpace(name)) })
	if at < 0 {
		return Acted{}, connect.NewError(connect.CodeNotFound, unknownService(name, standings).Error())
	}
	units := standings[at].Units
	i := slices.IndexFunc(units, func(u Unit) bool { return u.Name == unit && (u.Profile == "" || u.Profile == profile) })
	if i < 0 {
		return Acted{}, connect.NewError(connect.CodeNotFound, fmt.Sprintf("%s in process %d has no unit named %s for profile %s.",
			standings[at].Title, pid, strs.Typed(unit), profile))
	}
	if !slices.Contains(units[i].Verbs, verb) {
		return Acted{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("%s in process %d does not take %s in its current state.",
			units[i].Title, pid, verb))
	}
	data, err := json.Marshal(wish{Name: standings[at].Name, Verb: verb, Unit: unit, Profile: profile, At: time.Now()})
	if err != nil {
		return Acted{}, err
	}
	if err := fsx.Write(r.askPath(id, strs.Random(8)), data, 0o600); err != nil {
		return Acted{}, fmt.Errorf("Failed to send service request to process %d: %v.", pid, err)
	}
	action := map[string]string{VerbUp: "start", VerbDown: "stop", VerbOnce: "run once", VerbRestart: "restart"}[verb]
	return Acted{Done: fmt.Sprintf("Asked process %d to %s %s. It will take effect within a few seconds.", pid, action, units[i].Title)}, nil
}

// answerUnit handles a unit request from another icebath process. It runs outside the service watch loop, because a start would hold up
// that loop.
func (r *Runner) answerUnit(asked wish) {
	r.background(func() {
		acted, err := r.ControlUnit(r.ctx, r.config.In(asked.Profile), asked.Name, asked.Unit, asked.Verb, 0)
		event := log.Info()
		if err != nil || acted.Refusal != "" {
			event = log.Warn().Err(err).Str("refusal", acted.Refusal)
		}
		event.Str("service", asked.Name).Str("unit", asked.Unit).Str("profile", asked.Profile).Str("verb", asked.Verb).Str("done", acted.Done).
			Msg("Handled a unit request from another icebath process")
	})
}

// count reads the units again that t's service runs for every profile. When a unit differs, it wakes everything that follows the services.
func (r *Runner) count(ctx context.Context, t *tended, keeper Keeper) {
	t.counting.Lock()
	defer t.counting.Unlock()
	names, err := profile.Names(r.config)
	if err != nil {
		log.Warn().Err(err).Str("service", t.name).Msg("Failed to read the profiles, so the service's units were not updated")
		return
	}
	var units []Unit
	for _, name := range names {
		cfg := r.config.In(name)
		// Settings that are read over the network are not read for a listing.
		if !cfg.Local() {
			continue
		}
		for _, unit := range keeper.Units(ctx, cfg) {
			// A unit is listed once when all profiles share it.
			if unit.Profile == "" && slices.ContainsFunc(units, func(u Unit) bool { return u.Profile == "" && u.Name == unit.Name }) {
				continue
			}
			units = append(units, unit)
		}
	}
	// A read cut short by the end of the watch says nothing about the units.
	if ctx.Err() != nil {
		return
	}
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.EqualFunc(t.units, units, Unit.same) {
		t.units = units
		r.changed()
	}
}

// followUnits keeps t.units current until ctx ends. It reads the units at once. It reads them again each time the service says they may
// have changed, and each time a setting or the list of profiles changes.
func (r *Runner) followUnits(ctx context.Context, t *tended, keeper Keeper) {
	moved := make(chan struct{}, 1)
	stop := r.config.FollowProfiles(func() { told(moved) })
	defer stop()
	var following sync.WaitGroup
	defer following.Wait()
	following.Go(func() { keeper.FollowUnits(ctx, func() { told(moved) }) })
	for {
		r.count(ctx, t, keeper)
		select {
		case <-ctx.Done():
			return
		case <-moved:
		}
		settle := time.NewTimer(unitSettle)
		select {
		case <-ctx.Done():
		case <-settle.C:
		}
		settle.Stop()
		if ctx.Err() != nil {
			return
		}
		// What moved while the changes settled is read with them.
		select {
		case <-moved:
		default:
		}
	}
}
