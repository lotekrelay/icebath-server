package sessions

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
)

// TestUploadsNothingUsedLeaveTheDisk verifies that a sweep removes an upload, and the part of one that never ended, once it received
// nothing for UploadLife, keeps an upload still within its life and sets a timer to come back for it, and that Close stops that timer
// and no sweep after it sets another.
func TestUploadsNothingUsedLeaveTheDisk(t *testing.T) {
	cfg, _ := filesIn(t)
	host := New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	sent := false
	stored, err := host.Upload(func() ([]byte, error) {
		if sent {
			return nil, io.EOF
		}
		sent = true
		return []byte("{}\n"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.Dir(), UploadsFolder)
	kept := filepath.Join(dir, stored.ID)
	old := filepath.Join(dir, "0123456789abcdef0123456789abcdef")
	part := filepath.Join(dir, "fedcba9876543210fedcba9876543210"+uploadPart)
	long := time.Now().Add(-UploadLife - time.Minute)
	for _, path := range []string{old, part} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, long, long); err != nil {
			t.Fatal(err)
		}
	}
	host.sweepUploads()
	for _, path := range []string{old, part} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there after a sweep, want it removed: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the upload within its life is gone after a sweep: %v", err)
	}
	host.sweeping.Lock()
	waits := host.sweep != nil
	host.sweeping.Unlock()
	if !waits {
		t.Error("no timer waits for the upload that is left, want one that removes it when its life is over")
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	host.sweepUploads()
	host.sweeping.Lock()
	waits = host.sweep != nil
	host.sweeping.Unlock()
	if waits {
		t.Error("a timer waits for an upload after Close, want none")
	}
	if _, err := host.Uploaded(filepath.Base(old)); err == nil {
		t.Error("Uploaded of a removed upload = nil, want the refusal of an upload that is gone")
	}
}

// destined is a place to upload to that takes every file, named name and described by about.
type destined struct{ name, about string }

func (destined) Stores() map[string]Store { return nil }

func (d destined) Destination() Destination {
	return Destination{Name: d.name, About: d.about, Kinds: []string{KindTrace}}
}

func (d destined) Upload(context.Context, *config.Config, Sending) (Sent, error) {
	return Sent{Destination: d.name}, nil
}

// storeless is a registrant that is no place to upload to.
type storeless struct{}

func (storeless) Stores() map[string]Store { return nil }

// TestTheFirstPlaceOfANameTakesTheUploads verifies that the places to upload to are listed in registration order through nested registries,
// with the first of each name alone, and that one is found by its name in any letter case, by no name when it is the only one, and
// refused with the names there are otherwise.
func TestTheFirstPlaceOfANameTakesTheUploads(t *testing.T) {
	places, nested := &Registry{}, &Registry{}
	if got := places.Uploadings(); len(got) != 0 {
		t.Errorf("Uploadings of an empty registry = %v, want none", got)
	}
	refused := func(name, want string) {
		t.Helper()
		if place, err := places.Uploading(name); place != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Uploading(%q) = %v, %v, want it refused with %q", name, place, err, want)
		}
	}
	refused("", "There is no place to upload")
	refused("place-a", "There is no place to upload")

	places.Register(storeless{})
	places.Register(nested)
	nested.Register(destined{"place-a", "the first"})
	if place, err := places.Uploading(""); err != nil || place.Destination().Name != "place-a" {
		t.Errorf("Uploading of the only place = %v, %v, want place-a", place, err)
	}
	places.Register(destined{"place-b", "the only one"})
	places.Register(destined{"place-a", "the second"})
	var listed []string
	for _, place := range places.Uploadings() {
		listed = append(listed, place.Destination().Name+" "+place.Destination().About)
	}
	if !slices.Equal(listed, []string{"place-a the first", "place-b the only one"}) {
		t.Errorf("Uploadings = %q, want the first place of each name in order", listed)
	}
	if place, err := places.Uploading(" PLACE-A "); err != nil || place.Destination().About != "the first" {
		t.Errorf("Uploading(PLACE-A) = %v, %v, want the first place-a", place, err)
	}
	refused("", "Choose a place to upload to: place-a or place-b.")
	refused("place-c", "no upload destination named place-c. Choose place-a or place-b.")
}
