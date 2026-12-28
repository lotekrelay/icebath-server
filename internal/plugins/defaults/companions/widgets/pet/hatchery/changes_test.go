package hatchery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/generation"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	widgetsconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/store"
)

// keep writes the record of a hatch of the default profile into h's folder.
func keep(t *testing.T, h *Hatchery, it Hatch) {
	t.Helper()
	it.Profile = "default"
	if err := os.MkdirAll(h.folder(it.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.folder(it.ID), record), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestOnlyStateMovesAreTold checks that progress within a state raises no hatch change, a move to another state does, a swept hatch
// is told as gone, and no hatch starts once the hatchery closed.
func TestOnlyStateMovesAreTold(t *testing.T) {
	changes := hooks.NewChanges()
	var told []hooks.Change
	stop := changes.Listen(func(change hooks.Change) { told = append(told, change) })
	defer stop()
	h := &Hatchery{dir: t.TempDir(), changes: changes, runs: map[string]*run{}, changed: make(chan struct{}), lost: map[string]string{}}
	const id, old = "0123456789abcdef", "fedcba9876543210"
	keep(t, h, Hatch{ID: id, Title: "Fox", State: Picking, Drawn: []int{0}, Picked: -1, Updated: time.Now()})
	if _, err := h.change(id, func(it *Hatch) { it.Images++; it.Step = "Drew one more picture." }); err != nil || len(told) != 0 {
		t.Fatalf("progress within a state: %v, told %v, want nothing told", err, told)
	}
	if _, err := h.change(id, func(it *Hatch) { it.State = Ready }); err != nil || len(told) != 1 {
		t.Fatalf("a move to ready: %v, told %v, want one hatch change", err, told)
	}
	if told[0].Topic != Changed || told[0].Profile != "default" || strings.Join(told[0].IDs, ",") != id {
		t.Errorf("the move was told as %+v, want the hatches topic, profile default and the hatch's ID", told[0])
	}
	keep(t, h, Hatch{ID: old, Title: "Owl", State: Kept, Picked: 0, Updated: time.Now().Add(-2 * endedKept)})
	h.List("default")
	if len(told) != 2 || told[1].Topic != Changed || strings.Join(told[1].IDs, ",") != old {
		t.Errorf("after the sweep told %v, want the swept hatch told", told)
	}
	h.Close()
	if _, err := h.run(nil, id, func() (Hatch, error) { return Hatch{}, nil }, nil); err == nil {
		t.Error("a hatch started after Close")
	}
}

// TestSaidNamesWhatComesNext checks the sentence and the phase progress of a hatch in each state that waits for the person.
func TestSaidNamesWhatComesNext(t *testing.T) {
	for _, c := range []struct {
		it          Hatch
		said        string
		done, total int
	}{
		{Hatch{Title: "Fox", State: Drawing, Looks: 3, Drawn: []int{0}, Picked: -1}, "Drawing looks for Fox: 1 of 3.", 1, 3},
		{Hatch{Title: "Fox", State: Picking, Looks: 1, Drawn: []int{2}, Picked: -1},
			"A look for Fox is ready. Hatch it with /hatch pick 3, or draw another with /hatch another.", 1, 1},
		{Hatch{Title: "Fox", State: Hatching, Picked: 0, Done: 2, Total: 9}, "Drawing moves for Fox: 2 of 9.", 2, 9},
		{Hatch{Title: "Fox", State: Ready, Picked: 0, Done: 9, Total: 9},
			"Fox hatched. Keep it with /hatch keep, or discard it with /hatch discard.", 9, 9},
		{Hatch{Title: "Fox", State: Failed, Picked: 0, Error: "the service refused"},
			"Hatching Fox failed: The service refused. Continue it with /hatch resume, or discard it with /hatch discard.", 0, 0},
		{Hatch{Title: "Fox", State: Kept, Pet: "fox", Picked: 0}, "Fox hatched and was kept as the pet fox.", 0, 0},
	} {
		if got := c.it.Said(); got != c.said {
			t.Errorf("Said in %s = %q, want %q", c.it.State, got, c.said)
		}
		if done, total := c.it.Progress(); done != c.done || total != c.total {
			t.Errorf("Progress in %s = %d of %d, want %d of %d", c.it.State, done, total, c.done, c.total)
		}
	}
	if got := (Hatch{Title: "Fox", State: Ready, Images: 1}).Summary(); !strings.HasSuffix(got, " 1 picture drawn.") {
		t.Errorf("Summary = %q, want the pictures drawn at its end", got)
	}
}

// easel is an image service that takes a reference image and draws every picture until the hatch gives it up, saying on drawing that one
// began, so a test holds a hatch while it draws.
type easel struct{ drawing chan struct{} }

func (e easel) Services(*config.Config) []generation.Service {
	return []generation.Service{{Name: "easel", Title: "Easel", Ready: func(*config.Config) bool { return true },
		Images: &generation.Images{Section: "easel", Model: "easel.model",
			Takes: func(*config.Config) generation.ImageTakes { return generation.ImageTakes{References: 1} },
			Generate: func(ctx context.Context, _ *generation.Job, _ generation.ImageRequest) generation.Result {
				e.drawing <- struct{}{}
				<-ctx.Done()
				return generation.Result{Error: "The picture was given up.", Type: "provider_error"}
			},
		}}}
}

// Sections declares the setting easel keeps its model in, which every image service has.
func (easel) Sections(*config.Config) []config.Section {
	return []config.Section{{Key: "easel", Title: "Easel", About: "Settings for the image service in the tests",
		Settings: []config.Setting{{Key: "easel.model", Title: "Model", About: "Model easel draws with.", Default: ""}}}}
}

// drawn is a hatchery that draws its hatches with easel, and every hatch change it told.
type drawn struct {
	*Hatchery
	cfg     *config.Config
	drawing chan struct{}
	mu      sync.Mutex
	told    []hooks.Change
}

// drawing returns a hatchery over its own settings folder. Its hatches draw until they are stopped.
func drawing(t *testing.T) *drawn {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	d := &drawn{cfg: cfg, drawing: make(chan struct{}, 64)}
	services := generation.New(cfg)
	services.Register(easel{drawing: d.drawing})
	cfg.Register(easel{})
	pets := store.New(cfg)
	widgetsconfig.Register(cfg, services, pets.Options)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	changes := hooks.NewChanges()
	stop := changes.Listen(func(change hooks.Change) {
		d.mu.Lock()
		d.told = append(d.told, change)
		d.mu.Unlock()
	})
	d.Hatchery = New(pets, services, nil, changes, nil)
	t.Cleanup(func() {
		d.Close()
		stop()
		cfg.Close()
	})
	return d
}

// begun waits until a hatch draws a picture.
func (d *drawn) begun(t *testing.T) {
	t.Helper()
	select {
	case <-d.drawing:
	case <-time.After(30 * time.Second):
		t.Fatal("no hatch began to draw")
	}
}

// start starts hatching a pet titled title for the default profile and waits until it draws.
func (d *drawn) start(t *testing.T, title string) Hatch {
	t.Helper()
	it, err := d.Start(t.Context(), d.cfg, "a sleepy animal in a scarf", "", 1, title, false)
	if err != nil {
		t.Fatal(err)
	}
	d.begun(t)
	return it
}

// moves counts the changes told to profile that name the hatch id.
func (d *drawn) moves(profile, id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, change := range d.told {
		if change.Topic == Changed && change.Profile == profile && strings.Join(change.IDs, ",") == id {
			n++
		}
	}
	return n
}

// TestHatchesFollowTheirProfile holds a hatch while it draws and checks that halting another profile leaves it drawing, that halting its
// own leaves it stopped and resumable, and that it moves with its profile renamed. It also checks that a deleted profile takes its hatches
// along, including the running one, and tells the profile, while another profile's hatch keeps drawing.
func TestHatchesFollowTheirProfile(t *testing.T) {
	d := drawing(t)
	fox := d.start(t, "Fox")
	if err := d.Halt("work"); err != nil || d.Drawing("default") != 1 || d.Drawing("work") != 0 {
		t.Fatalf("Halt for another profile = %v with %d hatches drawing for default, want the one still drawing", err, d.Drawing("default"))
	}
	if _, err := d.Start(t.Context(), d.cfg, "an owl", "", 1, "Owl", false); err == nil ||
		!strings.Contains(err.Error(), "Fox is still hatching") {
		t.Errorf("a second hatch in the profile = %v, want it refused while Fox hatches", err)
	}
	if err := d.Halt("default"); err != nil || d.Drawing("default") != 0 {
		t.Fatalf("Halt = %v with %d hatches drawing, want 0", err, d.Drawing("default"))
	}
	if it, err := d.Get(fox.ID); err != nil || it.State != Stopped || it.Ended() {
		t.Fatalf("the halted hatch = %+v, %v, want it stopped", it, err)
	}
	if it, err := d.Resume(d.cfg, fox.ID); err != nil || it.State != Drawing {
		t.Fatalf("Resume for the halted hatch = %+v, %v, want it drawing", it, err)
	}
	d.begun(t)
	if moved, err := d.Rename("default", "work"); err != nil || moved != 1 || d.Drawing("work") != 1 || d.Drawing("default") != 0 {
		t.Fatalf("Rename = %d, %v with %d hatches drawing for work, want the hatch moved", moved, err, d.Drawing("work"))
	}
	if listed := d.List("work"); len(listed) != 1 || listed[0].ID != fox.ID || len(d.List("default")) != 0 {
		t.Errorf("the renamed profile's hatches = %v, want only Fox", listed)
	}
	if moved, err := d.Rename("default", "work"); err != nil || moved != 0 {
		t.Errorf("Rename for a profile with no hatch = %d, %v, want 0 moved", moved, err)
	}
	owl := d.start(t, "Owl")
	if err := d.Forget("work"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Get(fox.ID); !errors.Is(err, ErrNoHatch) || d.Drawing("work") != 0 {
		t.Errorf("the deleted profile's hatch = %v with %d drawing, want it gone", err, d.Drawing("work"))
	}
	if _, err := os.Stat(d.folder(fox.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder for the deleted profile's hatch = %v, want it removed", err)
	}
	// The rename, the running hatch's cancel and its removal each tell the profile once.
	if n := d.moves("work", fox.ID); n != 3 {
		t.Errorf("the profile received %d changes for its hatch, want 3", n)
	}
	if it, err := d.Get(owl.ID); err != nil || it.State != Drawing || d.Drawing("default") != 1 {
		t.Errorf("another profile's hatch = %+v, %v, want it still drawing", it, err)
	}
	if err := d.Forget("nobody"); err != nil {
		t.Errorf("Forget for a profile with no hatch = %v", err)
	}
}

// TestCancelStopsAHatchForGood cancels a hatch while it draws and checks that it reads as cancelled, that its pictures are deleted and its
// record stays for the clients that follow it, that cancelling again changes nothing, that it cannot be resumed, and that an unknown ID is
// refused.
func TestCancelStopsAHatchForGood(t *testing.T) {
	d := drawing(t)
	fox := d.start(t, "Fox")
	picture := filepath.Join(d.folder(fox.ID), lookFile(0))
	if err := os.WriteFile(picture, []byte("a picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone, err := d.Cancel(fox.ID)
	if err != nil || gone.State != Cancelled || !gone.Ended() || d.Drawing("default") != 0 {
		t.Fatalf("Cancel = %+v, %v with %d drawing, want it cancelled and none drawing", gone, err, d.Drawing("default"))
	}
	if _, err := os.Stat(picture); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a picture of the cancelled hatch = %v, want it deleted", err)
	}
	again, err := d.Cancel(fox.ID)
	if err != nil || again.State != Cancelled || !again.Updated.Equal(gone.Updated) {
		t.Errorf("Cancel again = %+v, %v, want the ended hatch unchanged", again, err)
	}
	if _, err := d.Resume(d.cfg, fox.ID); err == nil || !strings.Contains(err.Error(), "Only stopped or failed hatches") {
		t.Errorf("Resume for a cancelled hatch = %v, want it refused", err)
	}
	for _, id := range []string{"ffffffffffffffff", "../../elsewhere"} {
		if _, err := d.Cancel(id); !errors.Is(err, ErrNoHatch) {
			t.Errorf("Cancel(%q) = %v, want ErrNoHatch", id, err)
		}
	}
}

// TestWatchFollowsAHatchToItsEnd checks that a watch sends the hatch at once, again for progress within a state and for each move to
// another, and returns once the hatch ended. It also checks that the watch returns without an error when its context ends, that it returns
// the error when a send fails, and that a hatch that does not exist is refused.
func TestWatchFollowsAHatchToItsEnd(t *testing.T) {
	h := &Hatchery{dir: t.TempDir(), changes: hooks.NewChanges(), runs: map[string]*run{}, changed: make(chan struct{}),
		lost: map[string]string{}}
	const id, other = "0123456789abcdef", "fedcba9876543210"
	for _, each := range []string{id, other} {
		keep(t, h, Hatch{ID: each, Title: "Fox", State: Picking, Drawn: []int{0}, Picked: -1, Updated: time.Now()})
	}
	seen, ended := make(chan Hatch, 16), make(chan error, 1)
	watch := func(ctx context.Context, id string) {
		ended <- h.Watch(ctx, id, func(it Hatch) error {
			seen <- it
			return nil
		})
	}
	next := func(state string) Hatch {
		t.Helper()
		select {
		case it := <-seen:
			if it.State != state {
				t.Fatalf("the watch sent the hatch %s, want %s", it.State, state)
			}
			return it
		case <-time.After(30 * time.Second):
			t.Fatalf("the watch did not send a hatch %s", state)
		}
		return Hatch{}
	}
	over := func() error {
		t.Helper()
		select {
		case err := <-ended:
			return err
		case <-time.After(30 * time.Second):
			t.Fatal("the watch did not return")
		}
		return nil
	}
	go watch(t.Context(), id)
	next(Picking)
	if _, err := h.change(id, func(it *Hatch) { it.Images++ }); err != nil {
		t.Fatal(err)
	}
	if it := next(Picking); it.Images != 1 {
		t.Errorf("progress within a state was sent with %d pictures, want 1", it.Images)
	}
	if _, err := h.change(id, func(it *Hatch) { it.State = Ready }); err != nil {
		t.Fatal(err)
	}
	next(Ready)
	if _, err := h.Discard(id); err != nil {
		t.Fatal(err)
	}
	next(Discarded)
	if err := over(); err != nil {
		t.Errorf("the watch for a hatch that ended = %v, want nil", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go watch(ctx, other)
	next(Picking)
	cancel()
	if err := over(); err != nil {
		t.Errorf("the watch after its client left = %v, want nil", err)
	}
	refused := errors.New("the client is gone")
	if err := h.Watch(t.Context(), other, func(Hatch) error { return refused }); !errors.Is(err, refused) {
		t.Errorf("the watch whose send failed = %v, want the send's error", err)
	}
	if err := h.Watch(t.Context(), "ffffffffffffffff", func(Hatch) error { return nil }); !errors.Is(err, ErrNoHatch) {
		t.Errorf("the watch for an unknown hatch = %v, want ErrNoHatch", err)
	}
}
