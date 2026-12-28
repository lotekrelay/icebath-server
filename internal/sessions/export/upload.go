package export

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// uploads is the upload history filename inside the exports directory.
const uploads = "uploads.json"

// Upload is where an upload of cfg's profile goes and with which values, checked against what the destination asks for.
type Upload struct {
	cfg    *config.Config
	to     sessions.Uploading
	at     sessions.Destination
	values map[string]string
}

// UploadTo checks that the destination named name, or the only one when it is empty, takes files of kind with values by field key, and
// returns the upload. It refuses in a sentence, before anything is sent or saved.
func UploadTo(cfg *config.Config, registry *sessions.Registry, name, kind string, values map[string]string) (*Upload, error) {
	to, err := registry.Uploading(name)
	if err != nil {
		return nil, err
	}
	u := &Upload{cfg: cfg, to: to, at: to.Destination(), values: map[string]string{}}
	if !slices.Contains(u.at.Kinds, kind) {
		return nil, errors.New(u.at.Title + " takes only " + strs.Or(u.at.Kinds) + " uploads.")
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		field, ok := u.at.Field(key)
		if !ok {
			keys := make([]string, len(u.at.Fields))
			for i, known := range u.at.Fields {
				keys[i] = known.Key
			}
			return nil, errors.New("An upload to " + u.at.Title + " does not take " + strs.Typed(key) + ". It takes " +
				strs.Filled(strs.And(keys), "no values") + ".")
		}
		value := strings.TrimSpace(values[key])
		if field.Toggle {
			on, known := toggled(value)
			switch {
			case !known:
				return nil, errors.New(field.Title + " of an upload to " + u.at.Title + " is yes or no.")
			case !on:
				continue
			}
			value = "true"
		}
		if value != "" {
			u.values[key] = value
		}
	}
	return u, nil
}

// toggled reads the value of a toggle field, and false when it is neither on nor off.
func toggled(value string) (on, known bool) {
	switch strings.ToLower(value) {
	case "true", "yes", "on", "1":
		return true, true
	case "", "false", "no", "off", "0":
		return false, true
	}
	return false, false
}

// Secret reports whether any of keys is a secret field in the destination named name. A chat would keep such a value in its history.
func Secret(registry *sessions.Registry, name string, keys []string) bool {
	to, err := registry.Uploading(name)
	if err != nil {
		return false
	}
	at := to.Destination()
	return slices.ContainsFunc(keys, func(key string) bool {
		field, ok := at.Field(key)
		return ok && field.Secret
	})
}

// Keep saves the upload's values to the profile's keys file when the destination reads them from there. Later uploads can then leave them
// out.
func (u *Upload) Keep() error {
	kept := false
	for _, field := range u.at.Fields {
		value := u.values[field.Key]
		if value == "" || len(field.Variables) == 0 {
			continue
		}
		if err := u.cfg.SaveEnv(field.Variables[0], value); err != nil {
			return errors.New(field.Title + " could not be kept in the profile's keys file, so nothing was uploaded. " + strs.Full(err.Error()))
		}
		kept = true
	}
	if !kept {
		return errors.New("Give the value to keep for uploads to " + u.at.Title + ".")
	}
	return nil
}

// Send uploads sending, records it in the profile's exports folder, and returns what to tell a person. A field without a value uses the
// value that the profile keeps.
func (u *Upload) Send(ctx context.Context, sending sessions.Sending) (string, sessions.Tone, error) {
	sending.Values = maps.Clone(u.values)
	for _, field := range u.at.Fields {
		if sending.Values[field.Key] == "" {
			if saved := field.Saved(u.cfg); saved != "" {
				sending.Values[field.Key] = saved
			}
		}
		if field.Need && sending.Values[field.Key] == "" {
			missing := "Nothing was uploaded, because " + u.at.Title + " needs a value for " + field.Title + ". " + field.About
			if len(field.Variables) > 0 {
				missing += " Give it with the upload, or save it as " + field.Variables[0] + " in the profile's keys file."
			}
			return "", 0, errors.New(missing)
		}
	}
	if len(sending.Data) == 0 {
		return "Nothing to upload.", sessions.ToneSaid, nil
	}
	sent, err := u.to.Upload(ctx, u.cfg, sending)
	if err != nil {
		return "", 0, err
	}
	sent.Destination, sent.Path, sent.At = u.at.Name, sending.Path, time.Now()
	if err := remember(Exports(u.cfg.ProfileDir(u.cfg.Profile())), sent); err != nil {
		log.Warn().Err(err).Str("destination", u.at.Name).Msg("Failed to record an upload in the exports directory")
	}
	if sent.Same {
		return sent.Said, sessions.ToneSaid, nil
	}
	return sent.Said, sessions.ToneGood, nil
}

// Uploads returns recorded uploads from folder, oldest first.
func Uploads(folder string) []sessions.Sent {
	var out []sessions.Sent
	if data, err := os.ReadFile(filepath.Join(folder, uploads)); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

// remember records an upload in uploads.json. It replaces any earlier entry for the same file in the same place.
func remember(folder string, sent sessions.Sent) error {
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return err
	}
	path := filepath.Join(folder, uploads)
	release, err := fsx.Lock(context.Background(), path+".lock", 10*time.Second)
	if err != nil {
		return err
	}
	defer release()
	kept := slices.DeleteFunc(Uploads(folder), func(u sessions.Sent) bool { return samePlace(u, sent) && u.Path == sent.Path })
	data, err := json.MarshalIndent(append(kept, sent), "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(path, append(data, '\n'), 0o600)
}

// samePlace reports whether two uploads went to one place.
func samePlace(a, b sessions.Sent) bool {
	return a.Destination == b.Destination && a.Place == b.Place && a.Address == b.Address
}

// Hidden makes the place in sent private when its destination can do that. It then marks every recorded upload to that place as private.
func Hidden(ctx context.Context, cfg *config.Config, registry *sessions.Registry, sent sessions.Sent) error {
	to, err := registry.Uploading(sent.Destination)
	if err != nil {
		return err
	}
	hiding, ok := to.(sessions.Hiding)
	if !ok {
		return errors.New(to.Destination().Title + " cannot make " + sent.Place + " private from here.")
	}
	if err := hiding.Hide(ctx, cfg, sent); err != nil {
		return err
	}
	folder := Exports(cfg.ProfileDir(cfg.Profile()))
	for _, upload := range Uploads(folder) {
		if samePlace(upload, sent) && upload.Public {
			upload.Public = false
			if err := remember(folder, upload); err != nil {
				return err
			}
		}
	}
	return nil
}
