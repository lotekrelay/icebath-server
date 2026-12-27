// Package mood keeps what each profile's agent is doing, so the pet widget plays the animation that fits it.
package mood

import (
	"maps"
	"slices"
	"sync"
	"time"
)

// Mood says what a profile's agent is doing, so that a pet can show it.
type Mood string

const (
	// Nothing runs.
	Idle Mood = "idle"
	// The agent works on a reply.
	Working Mood = "working"
	// The agent waits for a person: an approval, a question, a password or a secret.
	Asking Mood = "asking"
	// The last reply finished a moment ago.
	Done Mood = "done"
	// The last reply failed a moment ago.
	Failed Mood = "failed"
	// Nothing ran for a long while.
	Asleep Mood = "asleep"
)

// How long a reply that finished or failed stays the mood, and how long nothing has to run before the pet sleeps.
const (
	Lingers = 20 * time.Second
	Naps    = 10 * time.Minute
)

// remembered is how many ended replies a profile remembers by turn ID.
const remembered = 256

// Moods keeps each profile's running replies and open questions, which the agent's hooks report. It is safe for use by several goroutines.
type Moods struct {
	mu       sync.Mutex
	profiles map[string]*activity
}

// activity is what one profile's agent is doing: the running replies by turn ID, the unanswered questions by request ID with the turn each
// belongs to, how the last reply ended (Done, Failed or Idle), and when anything last happened. ended lists the turns that ended most
// recently, oldest first and at most remembered, so a tool call that finishes after its reply was stopped does not bring the reply back.
type activity struct {
	turns map[string]bool
	asks  map[string]string
	ended []string
	last  Mood
	at    time.Time
}

func New() *Moods {
	return &Moods{profiles: map[string]*activity{}}
}

// of returns the activity of profile, made on first use. The caller holds mu.
func (m *Moods) of(profile string) *activity {
	a := m.profiles[profile]
	if a == nil {
		a = &activity{turns: map[string]bool{}, asks: map[string]string{}, last: Idle, at: time.Now()}
		m.profiles[profile] = a
	}
	return a
}

// Began records that the reply of turn is being worked on in profile. A turn already known stays one, and a turn that ended stays
// ended.
func (m *Moods) Began(profile, turn string) {
	if turn == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.of(profile)
	if slices.Contains(a.ended, turn) {
		return
	}
	a.turns[turn], a.at = true, time.Now()
}

// Ended records that the reply for turn ended in profile. outcome says how: Done, Failed, or Idle when someone stopped the reply. The
// turn's open questions end with it.
func (m *Moods) Ended(profile, turn string, outcome Mood) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.of(profile)
	delete(a.turns, turn)
	if turn != "" {
		maps.DeleteFunc(a.asks, func(_, of string) bool { return of == turn })
		if a.ended = append(a.ended, turn); len(a.ended) > remembered {
			a.ended = slices.Delete(a.ended, 0, len(a.ended)-remembered)
		}
	}
	a.last, a.at = outcome, time.Now()
}

// Asked records that the agent of profile waits for a person to answer the request id, raised in turn.
func (m *Moods) Asked(profile, id, turn string) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.of(profile)
	a.asks[id], a.at = turn, time.Now()
}

// Answered records that the request id of profile was answered, or given up.
func (m *Moods) Answered(profile, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.of(profile)
	delete(a.asks, id)
	a.at = time.Now()
}

// Returns the mood of profile's agent at now. An open question gives Asking, and otherwise a running reply gives Working. A last reply that
// was Done or Failed keeps that mood for Lingers. After that the mood is Idle, and once nothing has happened for Naps it is Asleep.
func (m *Moods) Of(profile string, now time.Time) Mood {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.of(profile)
	quiet := now.Sub(a.at)
	switch {
	case len(a.asks) > 0:
		return Asking
	case len(a.turns) > 0:
		return Working
	case (a.last == Done || a.last == Failed) && quiet < Lingers:
		return a.last
	case quiet >= Naps:
		return Asleep
	}
	return Idle
}

// Rename moves everything known about the profile old to renamed, the profile's new name.
func (m *Moods) Rename(old, renamed string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.profiles[old]; ok {
		m.profiles[renamed] = a
		delete(m.profiles, old)
	}
}

// Forget drops what is kept of profile, which no longer exists.
func (m *Moods) Forget(profile string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.profiles, profile)
}
