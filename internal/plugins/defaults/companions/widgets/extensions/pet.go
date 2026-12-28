package extensions

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/feeds"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/mood"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/store"
	protocolv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/pet"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// petID is the pet widget's ID, which is also the slash command that opens it.
const petID = "pet"

// recheck is how long the pet widget trusts its last read before it reads an installed pet's folder again.
const recheck = time.Second

// companion serves the built-in pet widget: an installed pet, shown one frame per tick, that plays the animation for what the profile's
// agent is doing.
type companion struct {
	pets  *store.Store
	moods *mood.Moods
	// mu guards reels. For each pet a widget shows, reels keeps what was last read, under the pet name.
	mu    sync.Mutex
	reels map[string]reel
}

// reel is what the widget read for one installed pet: the pet, its sprite sheet's revision, when both were read, and the frames cut from
// that revision.
type reel struct {
	pet      store.Installed
	revision string
	read     time.Time
	film     *film
}

// film keeps one sprite sheet revision's frames as PNGs cropped to the sheet's opaque box, by the state that plays them. They are cut on
// first use.
type film struct {
	once   sync.Once
	frames map[pet.State][][]byte
	err    error
}

// of returns the frames that play state. A state without frames in the sheet gets the idle frames.
func (f *film) of(state pet.State) [][]byte {
	if frames := f.frames[state]; len(frames) > 0 {
		return frames
	}
	return f.frames[pet.Idle]
}

// petState is the pet widget's state the client holds between calls.
type petState struct {
	// Name of the installed pet, with the title and the sheet revision the last tick read, so a pet renamed or drawn again is a new state
	Name     string `json:"name"`
	Title    string `json:"title,omitempty"`
	Revision string `json:"revision,omitempty"`
	// Mood is what the agent was doing at the last tick. The pet loops the animation for it
	Mood mood.Mood `json:"mood,omitempty"`
	// Once is the animation that plays through one time before the mood's animation: the wave for a newly opened pet, the jump after a
	// finished reply
	Once pet.State `json:"once,omitempty"`
	// Frame is the number of frames played so far in the current animation
	Frame int `json:"frame,omitempty"`
	// Failure says why the pet could not be read at the last tick
	Failure string `json:"failure,omitempty"`
}

func newCompanion(pets *store.Store, moods *mood.Moods) *companion {
	return &companion{pets: pets, moods: moods, reels: map[string]reel{}}
}

// builtin returns the pet widget. It ticks once per sprite sheet frame, and takes the name of the pet to show.
func (c *companion) builtin() extensions.Builtin {
	return extensions.Builtin{Spec: &protocolv1.Widget{Id: petID, Help: "A companion pet that shows what the agent is doing", Usage: "[name]",
		Mode: protocolv1.Mode_MODE_AMBIENT, Refresh: durationpb.New(pet.Frame), Tick: true}, Serve: c.serve}
}

// serve handles WidgetOpen, WidgetTick and WidgetRender for the pet widget. It does not take keys. A tick closes the widget once its pet is
// no longer installed.
func (c *companion) serve(_ context.Context, cfg *config.Config, request proto.Message) (proto.Message, error) {
	switch asked := request.(type) {
	case *protocolv1.WidgetOpen:
		shown, err := c.pets.Shown(cfg, asked.GetArgument())
		if err != nil {
			return nil, err
		}
		return kept(petState{Name: shown.Name, Title: cmp.Or(shown.Title, shown.Name), Revision: store.Revision(shown.Pet),
			Mood: c.moods.Of(cfg.Profile(), time.Now()), Once: pet.Wave})
	case *protocolv1.WidgetTick:
		s, err := held(asked.GetState())
		if err != nil {
			return nil, err
		}
		shown, err := c.reel(s.Name)
		switch {
		case errors.Is(err, store.ErrNoPet):
			return &protocolv1.WidgetState{}, nil
		case err != nil:
			s.Failure = err.Error()
			return kept(s)
		}
		s.Title, s.Revision, s.Failure = cmp.Or(shown.pet.Title, shown.pet.Name), shown.revision, ""
		s.advance(c.moods.Of(cfg.Profile(), time.Now()), shown.film)
		return kept(s)
	case *protocolv1.WidgetRender:
		s, err := held(asked.GetState())
		if err != nil {
			return nil, err
		}
		shown, err := c.reel(s.Name)
		if err != nil {
			return view(feeds.Failed(err.Error())), nil
		}
		frames := shown.film.of(s.playing())
		out := &protocolv1.WidgetView{Lines: []*protocolv1.WidgetLine{{Picture: frames[s.Frame%len(frames)], PictureMime: "image/png"}}}
		// A view one row tall leaves out the words under the pet and shows only the pet.
		if asked.GetRows() >= 2 {
			out.Lines = append(out.Lines, &protocolv1.WidgetLine{Spans: []*protocolv1.Span{
				{Text: cmp.Or(s.Title, s.Name), Role: protocolv1.Role_ROLE_PRIMARY, Bold: true},
				{Text: " " + doing(s.Mood), Role: protocolv1.Role_ROLE_MUTED}}})
		}
		return out, nil
	}
	return nil, fmt.Errorf("Built-in widget %s does not handle %s.", petID, extensions.KindOf(request))
}

// playing returns the animation the state shows. The wave or the jump that plays once comes first while it lasts, and the mood's animation
// follows.
func (s petState) playing() pet.State {
	if s.Once == pet.Wave || s.Once == pet.Jump {
		return s.Once
	}
	switch s.Mood {
	case mood.Working:
		return pet.Run
	case mood.Asking:
		return pet.Waiting
	case mood.Done:
		return pet.Review
	case mood.Failed:
		return pet.Failed
	case mood.Asleep:
		return pet.Asleep
	}
	return pet.Idle
}

// advance moves the state one frame on. When the mood changes, the new mood's animation starts at its first frame, and after a finished
// reply the pet jumps once before it. Otherwise the next frame plays. An animation that plays once gives way to the mood's animation after
// its last frame, and a looping animation starts over.
func (s *petState) advance(now mood.Mood, f *film) {
	if now != s.Mood {
		s.Mood, s.Once, s.Frame = now, "", 0
		if now == mood.Done {
			s.Once = pet.Jump
		}
		return
	}
	s.Frame++
	if s.Once != "" && s.Frame >= len(f.of(s.playing())) {
		s.Once, s.Frame = "", 0
		return
	}
	s.Frame %= len(f.of(s.playing()))
}

// doing says what the agent does in a mood, as the words that follow the pet's name.
func doing(m mood.Mood) string {
	switch m {
	case mood.Working:
		return "is working"
	case mood.Asking:
		return "waits for your answer"
	case mood.Done:
		return "finished"
	case mood.Failed:
		return "ran into a failure"
	case mood.Asleep:
		return "is asleep"
	}
	return "is idle"
}

// reel returns what the widget knows about the installed pet name. It reads the pet's folder again once its last read is older than
// recheck, and cuts the frames for a sheet revision it has not cut. Its error is store.ErrNoPet when that pet is not installed, and
// otherwise a sentence saying why the pet cannot be shown.
func (c *companion) reel(name string) (reel, error) {
	c.mu.Lock()
	known, ok := c.reels[name]
	c.mu.Unlock()
	if !ok || time.Since(known.read) >= recheck {
		found, err := c.pets.Find(name)
		if err != nil {
			c.mu.Lock()
			delete(c.reels, name)
			c.mu.Unlock()
			if errors.Is(err, store.ErrNoPet) {
				return reel{}, err
			}
			return reel{}, fmt.Errorf("The pet %s could not be read: %s", name, strs.Full(err.Error()))
		}
		fresh := reel{pet: found, revision: store.Revision(found.Pet), read: time.Now(), film: &film{}}
		c.mu.Lock()
		// The frames already cut stay in use until the sheet on disk changes.
		if held, ok := c.reels[name]; ok && held.pet.Sheet == fresh.pet.Sheet && held.revision == fresh.revision {
			fresh.film = held.film
		}
		c.reels[name] = fresh
		c.mu.Unlock()
		known = fresh
	}
	known.film.once.Do(func() { known.film.cut(known.pet.Sheet) })
	if known.film.err != nil {
		return reel{}, fmt.Errorf("The sprite sheet for %s could not be read: %s", cmp.Or(known.pet.Title, name), strs.Full(known.film.err.Error()))
	}
	return known, nil
}

// cut reads the sprite sheet at path and keeps every state's frames as PNGs cropped to the sheet's opaque box.
func (f *film) cut(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		f.err = err
		return
	}
	sheet, err := pet.Decode(data)
	if err == nil {
		err = sheet.Check()
	}
	if err != nil {
		f.err = err
		return
	}
	box := sheet.Bounds()
	frames := map[pet.State][][]byte{}
	for _, state := range pet.States {
		for _, frame := range sheet.Frames(state) {
			var out bytes.Buffer
			if err := png.Encode(&out, frame.SubImage(box)); err != nil {
				f.err = err
				return
			}
			frames[state] = append(frames[state], out.Bytes())
		}
	}
	f.frames = frames
}

// kept returns the state for the client to keep, with the widget open.
func kept(s petState) (*protocolv1.WidgetState, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return &protocolv1.WidgetState{State: data, Open: true}, nil
}

// held reads the state a client held. The state crossed the client, so a frame count below zero reads as the first frame.
func held(data []byte) (petState, error) {
	var s petState
	if err := json.Unmarshal(data, &s); err != nil || s.Name == "" {
		return s, errors.New("The pet widget's state could not be read. Open the pet again with /pet.")
	}
	s.Frame = max(s.Frame, 0)
	return s, nil
}
