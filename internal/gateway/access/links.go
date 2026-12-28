package access

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// linkWait bounds how long reading or removing the accounts one chat app links takes, since its record may be on another computer.
const linkWait = 15 * time.Second

// Linker is implemented by registrants of chat apps that keep their own record of who reaches the agent, such as the accounts people linked
// with a code the app made. Those accounts are listed beside the approved people and revoked with them.
type Linker interface {
	// Keeper returns the name of the chat app that keeps the record.
	Keeper() string
	// Linked returns the accounts linked to cfg's profile. Platform is the chat app the account is on, and At is when it was linked, or
	// the zero time when the record does not say. An app returns an empty list when it is off or does not link any accounts.
	Linked(ctx context.Context, cfg *config.Config) ([]Person, error)
	// Unlink removes the account user has on platform from the record and raises hooks.ChangedPairing for the profile.
	Unlink(ctx context.Context, cfg *config.Config, platform, user string) error
}

// LinkFault says how a chat app that links accounts failed.
type LinkFault int

const (
	// The app is not ready to be asked, such as one that is not set up.
	LinkUnready LinkFault = iota
	// The record cannot be reached at the moment.
	LinkAway
	// The record refuses this agent's credentials.
	LinkForbidden
	// The app does not link accounts on the chat app that was named.
	LinkUnknown
)

// LinkError is returned when a chat app that links accounts refuses a request. Why is a sentence for the user who asked.
type LinkError struct {
	Fault LinkFault
	Why   string
}

func (e *LinkError) Error() string { return e.Why }

// Linking sets the function that returns the registered chat apps that keep their own record of who reaches the agent.
func (a *Access) Linking(linkers func() []Linker) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.linkers = linkers
}

// linking returns the chat apps that keep their own record, or nil before Linking is called.
func (a *Access) linking() []Linker {
	a.mu.Lock()
	linkers := a.linkers
	a.mu.Unlock()
	if linkers == nil {
		return nil
	}
	return linkers()
}

// Linked returns the accounts chat apps link to cfg's profile, sorted by platform and name, and an error for each app with a record that
// could not be read. Through is the app that links an account.
func (a *Access) Linked(ctx context.Context, cfg *config.Config) ([]Person, []*LinkError) {
	lists := map[string][]Person{}
	var problems []*LinkError
	for _, linker := range a.linking() {
		limited, cancel := context.WithTimeout(ctx, linkWait)
		people, err := linker.Linked(limited, cfg)
		cancel()
		if err != nil {
			problem := &LinkError{Fault: LinkAway}
			if failed, ok := errors.AsType[*LinkError](err); ok {
				problem.Fault = failed.Fault
			}
			problem.Why = a.Title(cfg, linker.Keeper()) + " could not say which accounts it links. " + strs.Full(err.Error())
			problems = append(problems, problem)
			continue
		}
		for _, person := range people {
			if cmp.Or(person.User, person.Name) == "" {
				continue
			}
			app := normal(person.Platform)
			person.Name, person.Through = tidy(person.Name), linker.Keeper()
			lists[app] = append(lists[app], person)
		}
	}
	return flat(lists), problems
}

// unlink asks the chat app that links the account person to remove it from its record.
func (a *Access) unlink(ctx context.Context, cfg *config.Config, person Person) error {
	for _, linker := range a.linking() {
		if linker.Keeper() == person.Through {
			limited, cancel := context.WithTimeout(ctx, linkWait)
			defer cancel()
			return linker.Unlink(limited, cfg, person.Platform, person.User)
		}
	}
	return &LinkError{Fault: LinkUnready, Why: a.Title(cfg, person.Through) + " no longer links accounts in this profile."}
}
