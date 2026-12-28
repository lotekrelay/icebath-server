package sessions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// The kinds of files a Destination takes.
const (
	// A session's transcript as an agent trace.
	KindTrace = "trace"
	// Training trajectories.
	KindTrajectory = "trajectory"
)

// Uploading is implemented by registrants that send sessions or trajectories to their own place, such as a dataset on a model hub.
type Uploading interface {
	// Destination describes the place.
	Destination() Destination
	// Upload sends one file there for cfg's profile. Every value in sending.Values was checked against the declared fields before the call.
	Upload(ctx context.Context, cfg *config.Config, sending Sending) (Sent, error)
}

// Hiding is an optional Uploading interface for places that can make public uploads private afterward.
type Hiding interface {
	// Hide makes the place in sent private, with the credential that the profile keeps.
	Hide(ctx context.Context, cfg *config.Config, sent Sent) error
}

// Destination describes a place sessions or trajectories can be uploaded to.
type Destination struct {
	// Name is the word that names the place in requests and commands, and Title and About describe it to a person.
	Name, Title, About string
	// Kinds are the kinds of files it takes.
	Kinds []string
	// Fields are what an upload there asks for, in the order a client asks for them.
	Fields []UploadField
}

// Field returns the field of d named key.
func (d Destination) Field(key string) (UploadField, bool) {
	at := slices.IndexFunc(d.Fields, func(field UploadField) bool { return field.Key == key })
	if at < 0 {
		return UploadField{}, false
	}
	return d.Fields[at], true
}

// UploadField is one thing an upload asks for, such as a credential or whether what it makes is public.
type UploadField struct {
	// Key identifies the value in a request.
	Key, Title, About string
	// Secret marks a value that is never shown, Toggle marks a value that is on or off, and Need marks a value that every upload needs.
	Secret, Toggle, Need bool
	// Variables are the environment variables the value is read from when none is given, first match first. A value that is kept is saved
	// in the profile's keys file as the first. A field without any is not kept.
	Variables []string
}

// Saved returns the value the profile keeps for the field, or "".
func (f UploadField) Saved(cfg *config.Config) string {
	for _, name := range f.Variables {
		if value := strings.TrimSpace(cfg.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

// Sending is one file to upload.
type Sending struct {
	// Kind is KindTrace or KindTrajectory.
	Kind string
	// Path is where the file goes inside the place, with forward slashes, and Summary says in a few words what is added.
	Path, Summary string
	Data          []byte
	// Values are the destination's field values, by key. A toggle has the value "true" or is left out.
	Values map[string]string
}

// On reports whether the toggle field key is on.
func (s Sending) On(key string) bool { return s.Values[key] == "true" }

// Sent describes a file in an upload place, and what its upload reported.
type Sent struct {
	// Destination is the destination's name. Place is where the file went there, such as a dataset, and Address is the service's address.
	Destination string `json:"destination"`
	Place       string `json:"place"`
	Address     string `json:"address,omitempty"`
	Path        string `json:"path"`
	// Public reports that anyone can read the place.
	Public bool      `json:"public"`
	At     time.Time `json:"at"`
	// Same reports that the place already held this file, so nothing was sent.
	Same bool `json:"-"`
	// Said tells a person where the file is.
	Said string `json:"-"`
}

// Uploadings returns the registered places sessions and trajectories can be uploaded to, the first of each name.
func (r *Registry) Uploadings() []Uploading {
	var out []Uploading
	r.each(func(registrant Registrant) {
		if place, ok := registrant.(Uploading); ok && !slices.ContainsFunc(out, func(known Uploading) bool {
			return known.Destination().Name == place.Destination().Name
		}) {
			out = append(out, place)
		}
	})
	return out
}

// Uploading returns the place named name in any letter case. When name is empty and there is only one place, it returns that place. The
// error lists the available places.
func (r *Registry) Uploading(name string) (Uploading, error) {
	places := r.Uploadings()
	name = strings.TrimSpace(name)
	names := make([]string, len(places))
	for i, place := range places {
		if names[i] = place.Destination().Name; strings.EqualFold(names[i], name) {
			return place, nil
		}
	}
	switch {
	case len(places) == 0:
		return nil, errors.New("There is no place to upload sessions or trajectories to.")
	case name == "" && len(places) == 1:
		return places[0], nil
	case name == "":
		return nil, errors.New("Choose a place to upload to: " + strs.Or(names) + ".")
	}
	return nil, errors.New("There is no upload destination named " + strs.Typed(name) + ". Choose " + strs.Or(names) + ".")
}
