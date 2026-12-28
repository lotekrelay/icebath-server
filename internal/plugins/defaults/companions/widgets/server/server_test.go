package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/doctor"
	"github.com/lotekrelay/icebath-server/v2/internal/extensions"
	"github.com/lotekrelay/icebath-server/v2/internal/generation"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/images/imagestest"
	"github.com/lotekrelay/icebath-server/v2/internal/monitoring"
	widgetsconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/config"
	widgetsdoctor "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/doctor"
	widgetsextensions "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/extensions"
	widgetshooks "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/hooks"
	widgetsmonitoring "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/monitoring"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/hatchery"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/mood"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/pet/store"
	widgetsservice "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/service"
	widgetsstatus "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/companions/widgets/status"
	"github.com/lotekrelay/icebath-server/v2/internal/status"
	webconfig "github.com/lotekrelay/icebath-server/v2/internal/web/config"
	protocolv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/protocol/v1"
	petv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
	"github.com/lotekrelay/icebath-server/v2/pkg/pet"
	"github.com/lotekrelay/icebath-server/v2/pkg/pet/hatch"
)

// served returns a pet service over its own settings folder, and a channel that receives every change the service raises. The settings also
// include what sections declare.
func served(t *testing.T, sections ...config.Section) (*service, <-chan hooks.Change) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	services := generation.New(cfg)
	widgetsconfig.Register(cfg, services, store.New(cfg).Options)
	cfg.Register(config.Sections(sections))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	changes := hooks.NewChanges()
	heard := make(chan hooks.Change, 64)
	stop := changes.Listen(func(change hooks.Change) {
		select {
		case heard <- change:
		default:
		}
	})
	pets := store.New(cfg)
	s := &service{config: cfg, store: pets, hatches: hatchery.New(pets, services, nil, changes, nil), layouts: map[string]layout{},
		changes: changes, revs: map[string]string{}}
	t.Cleanup(func() {
		s.Close()
		stop()
		cfg.Close()
	})
	return s, heard
}

// encoded returns img as PNG bytes.
func encoded(t *testing.T, img image.Image) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// sheetOfTwo returns a sprite sheet of two cells with an opaque idle frame in the first, painted red.
func sheetOfTwo(t *testing.T, red uint8) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2*pet.FrameW, pet.FrameH))
	for y := 20; y < 180; y++ {
		for x := 30; x < 150; x++ {
			img.Set(x, y, color.NRGBA{R: red, A: 255})
		}
	}
	return encoded(t, img)
}

// changeNaming waits up to wait for a pet change naming name.
func changeNaming(heard <-chan hooks.Change, name string, wait time.Duration) bool {
	timeout := time.After(wait)
	for {
		select {
		case change := <-heard:
			if change.Topic == store.Changed && len(change.IDs) == 1 && change.IDs[0] == name {
				return true
			}
		case <-timeout:
			return false
		}
	}
}

// TestInstalledPetsCarryTheirLayout installs a sheet from bytes and checks the layout facts the pet carries, the change told, the
// refusal of a file past the limit, and the sheet read by name with and without the revision the client has.
func TestInstalledPetsCarryTheirLayout(t *testing.T) {
	s, heard := served(t)
	ctx := t.Context()
	if _, err := s.Install(ctx, &petv1.InstallRequest{Data: make([]byte, store.SheetMost+1), File: "big.zip"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Install of a file past the limit = %v, want InvalidArgument", err)
	}
	installed, err := s.Install(ctx, &petv1.InstallRequest{Data: sheetOfTwo(t, 200), File: "fox.png"})
	if err != nil {
		t.Fatal(err)
	}
	got := installed.GetPet()
	if got.GetName() != "fox" || got.GetFrameWidth() != pet.FrameW || got.GetFrameHeight() != pet.FrameH || got.GetColumns() != 2 ||
		got.GetSheetRows() != 1 || got.GetFrameMs() != int32(pet.Frame.Milliseconds()) || got.GetLooks() || got.GetFront() {
		t.Errorf("Install = %v, want fox with its grid, cell size and frame time", got)
	}
	if b := got.GetBounds(); b.GetX() != 30 || b.GetY() != 20 || b.GetWidth() != 120 || b.GetHeight() != 160 {
		t.Errorf("bounds = %v, want 120x160 at 30, 20", b)
	}
	if states := got.GetStates(); len(states) != len(pet.States) || states["idle"] != 0 || states["wave"] != 0 {
		t.Errorf("states = %v, want every state on the idle row of a one-row sheet", states)
	}
	if !changeNaming(heard, "fox", time.Second) {
		t.Error("installing fox told no pet change naming it")
	}
	if _, err := s.Sheet(ctx, &petv1.SheetRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Sheet with no name = %v, want InvalidArgument", err)
	}
	sheet, err := s.Sheet(ctx, &petv1.SheetRequest{Name: "fox"})
	if err != nil || len(sheet.GetData()) == 0 {
		t.Fatalf("Sheet(fox) = %d bytes, %v", len(sheet.GetData()), err)
	}
	if again, err := s.Sheet(ctx, &petv1.SheetRequest{Name: "fox", Known: sheet.GetPet().GetRevision()}); err != nil || len(again.GetData()) != 0 {
		t.Errorf("Sheet(fox) at the known revision = %d bytes, %v, want none", len(again.GetData()), err)
	}
}

// TestASheetChangedOnDiskIsTold starts the sheet watcher, replaces an installed pet's sheet by hand, and expects a pet change naming it.
func TestASheetChangedOnDiskIsTold(t *testing.T) {
	s, heard := served(t)
	installed, err := s.Install(t.Context(), &petv1.InstallRequest{Data: sheetOfTwo(t, 200), File: "fox.png"})
	if err != nil {
		t.Fatal(err)
	}
	changeNaming(heard, "fox", time.Second)
	found, err := s.store.Find(installed.GetPet().GetName())
	if err != nil {
		t.Fatal(err)
	}
	// A sheet written moments ago reads as changing until it settles, and the watcher starts from the settled revision.
	for settle := time.Now().Add(10 * time.Second); strings.HasSuffix(store.Revision(found.Pet), ":changing") && time.Now().Before(settle); {
		time.Sleep(100 * time.Millisecond)
	}
	s.watch()
	if err := os.WriteFile(found.Sheet, sheetOfTwo(t, 90), 0o644); err != nil {
		t.Fatal(err)
	}
	if !changeNaming(heard, "fox", 10*time.Second) {
		t.Error("a sheet replaced on disk told no pet change naming its pet")
	}
}

// look writes the record of a hatch waiting for a pick, with a valid first look and a second one whose header declares more pixels
// than pet.MaxPixels.
func look(t *testing.T, s *service, id, state string) {
	t.Helper()
	folder := filepath.Join(s.store.Hatching(), id)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(hatchery.Hatch{ID: id, Profile: "default", Title: "Fox", State: state, Drawn: []int{0, 1}, Picked: -1,
		Looks: 2, Created: time.Now(), Updated: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	drawn := image.NewNRGBA(image.Rect(0, 0, 10, 8))
	for y := 2; y < 5; y++ {
		for x := 3; x < 7; x++ {
			drawn.Set(x, y, color.NRGBA{G: 0xff, A: 0xff})
		}
	}
	for name, content := range map[string][]byte{"hatch.json": data, "look-0.png": encoded(t, drawn),
		"look-1.png": imagestest.PNGBomb(12000, 12000)} {
		if err := os.WriteFile(filepath.Join(folder, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestLooksComeWithTheirOpaquePart checks a candidate look whole with its opaque part, cropped to it, a look too large to read, a
// sheet not drawn yet, and the hatches listed with and without the ended ones.
func TestLooksComeWithTheirOpaquePart(t *testing.T) {
	s, _ := served(t)
	ctx := t.Context()
	const id, ended = "0123456789abcdef", "fedcba9876543210"
	look(t, s, id, hatchery.Picking)
	look(t, s, ended, hatchery.Kept)
	whole, err := s.Look(ctx, &petv1.LookRequest{Id: id, Look: 0})
	if err != nil {
		t.Fatal(err)
	}
	if o := whole.GetOpaque(); o.GetX() != 3 || o.GetY() != 2 || o.GetWidth() != 4 || o.GetHeight() != 3 || whole.GetWidth() != 10 ||
		whole.GetHeight() != 8 {
		t.Errorf("Look = %dx%d with opaque part %v, want 10x8 with 4x3 at 3, 2", whole.GetWidth(), whole.GetHeight(), o)
	}
	cropped, err := s.Look(ctx, &petv1.LookRequest{Id: id, Look: 0, Crop: true})
	if err != nil {
		t.Fatal(err)
	}
	size, err := png.DecodeConfig(bytes.NewReader(cropped.GetData()))
	if err != nil || size.Width != 4 || size.Height != 3 || cropped.GetWidth() != 4 || cropped.GetOpaque().GetWidth() != 4 {
		t.Errorf("Look cropped = %+v, %v, want a 4x3 PNG", size, err)
	}
	if _, err := s.Look(ctx, &petv1.LookRequest{Id: id, Look: 1}); connect.CodeOf(err) != connect.CodeDataLoss {
		t.Errorf("Look of a picture past the pixel bound = %v, want DataLoss", err)
	}
	if _, err := s.Look(ctx, &petv1.LookRequest{Id: id, Sheet: true}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Look of a sheet not drawn yet = %v, want NotFound", err)
	}
	all, err := s.Hatches(ctx, &petv1.HatchesRequest{})
	if err != nil || len(all.GetHatches()) != 2 {
		t.Fatalf("Hatches = %v, %v, want both", all, err)
	}
	active, err := s.Hatches(ctx, &petv1.HatchesRequest{Active: true})
	if err != nil || len(active.GetHatches()) != 1 || active.GetHatches()[0].GetId() != id || active.GetHatches()[0].GetEnded() {
		t.Errorf("Hatches active = %v, %v, want the one waiting for a pick", active, err)
	}
	if it := active.GetHatches()[0]; it.GetPhaseDone() != 2 || it.GetPhaseTotal() != 2 || it.GetSummary() == "" {
		t.Errorf("the hatch waiting for a pick = %v, want its phase at 2 of 2 and a summary", it)
	}
}

// catalog is a pet catalog on this computer: its index, one sprite sheet for every pet it lists, and how often each path was asked for.
type catalog struct {
	address string
	sheet   []byte
	mu      sync.Mutex
	asked   map[string]int
	// down makes the catalog refuse every request
	down bool
}

// catalogPets is a catalog index, with HOST for its own address: a pet submitted twice with a curated second copy, a pet without an author,
// a pet with its sheet on another host, and an entry with an invalid pet name.
const catalogPets = `{"pets": [
	{"slug": "fox", "displayName": "Red Fox", "kind": "animal", "submittedBy": "ann", "spritesheetUrl": "HOST/pets/fox/sheet.png"},
	{"slug": "fox-again", "displayName": "red fox", "kind": "animal", "submittedBy": "Ann",
		"spritesheetUrl": "HOST/curated/fox-again/sheet.png"},
	{"slug": "owl", "displayName": "Night Owl", "spritesheetUrl": "HOST/pets/owl/sheet.png"},
	{"slug": "stray", "displayName": "Stray", "spritesheetUrl": "http://elsewhere.invalid/pets/stray/sheet.png"},
	{"slug": "../outside", "displayName": "Outside", "spritesheetUrl": "HOST/pets/outside/sheet.png"}
]}`

func (c *catalog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.asked[r.URL.Path]++
	down := c.down
	c.mu.Unlock()
	switch {
	case down:
		http.Error(w, "the catalog is down", http.StatusInternalServerError)
	case r.URL.Path == "/index.json":
		io.WriteString(w, strings.ReplaceAll(catalogPets, "HOST", "http://"+r.Host))
	case strings.HasSuffix(r.URL.Path, "/sheet.png"):
		w.Write(c.sheet)
	default:
		http.NotFound(w, r)
	}
}

// times returns how often path was asked for.
func (c *catalog) times(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked[path]
}

// fall makes the catalog refuse every request, or answer again.
func (c *catalog) fall(down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down = down
}

// catalogued returns a pet service that may reach this computer, with a catalog on this computer in its Pet index setting.
func catalogued(t *testing.T) (*service, *catalog) {
	t.Helper()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, "")
	}
	c := &catalog{sheet: sheetOfTwo(t, 200), asked: map[string]int{}}
	host := httptest.NewServer(c)
	t.Cleanup(host.Close)
	c.address = host.URL
	s, _ := served(t, config.Section{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: true},
		{Key: webconfig.FakeIPRanges, Title: "Fake IP ranges", Default: []string{}},
	}})
	set(t, s, widgetsconfig.PetIndex, c.address+"/index.json/")
	return s, c
}

// set saves a setting in the default profile.
func set(t *testing.T, s *service, key string, value any) {
	t.Helper()
	if err := s.config.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

// installs installs a one-row sheet from bytes under file and returns the pet's name.
func installs(t *testing.T, s *service, file string) string {
	t.Helper()
	installed, err := s.Install(t.Context(), &petv1.InstallRequest{Data: sheetOfTwo(t, 200), File: file})
	if err != nil {
		t.Fatal(err)
	}
	return installed.GetPet().GetName()
}

// TestTheCatalogIsListedOnce verifies that the index in the Pet index setting lists a pet submitted twice as its curated entry only, leaves
// out an invalid pet name, and marks what is installed. It also verifies that a query keeps names and titles in any letter case, that a
// left-out entry still installs by its name, and that the refusals say what is wrong.
func TestTheCatalogIsListedOnce(t *testing.T) {
	s, c := catalogued(t)
	ctx := t.Context()
	if installed, err := s.Install(ctx, &petv1.InstallRequest{Entry: "OWL"}); err != nil || installed.GetPet().GetName() != "owl" ||
		installed.GetPet().GetTitle() != "Night Owl" || !installed.GetPet().GetDownloaded() ||
		installed.GetPet().GetFrom() != c.address+"/pets/owl/sheet.png" || installed.GetPet().GetEntry() != "owl" {
		t.Fatalf("Install of OWL = %v, %v, want the entry owl and its source address", installed, err)
	}
	listed, err := s.Index(ctx, &petv1.IndexRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range listed.GetEntries() {
		names = append(names, entry.GetName())
		if entry.GetInstalled() != (entry.GetName() == "owl") || entry.GetCurated() != (entry.GetName() == "fox-again") {
			t.Errorf("entry %s = %v, want only owl installed and only fox-again curated", entry.GetName(), entry)
		}
	}
	if !slices.Equal(names, []string{"fox-again", "owl", "stray"}) || listed.GetIndex() != c.address+"/index.json" {
		t.Errorf("Index = %v from %s, want fox-again, owl and stray from the set index", names, listed.GetIndex())
	}
	for query, want := range map[string]string{" NIGHT ": "owl", "Again": "fox-again", "nothing": ""} {
		found, err := s.Index(ctx, &petv1.IndexRequest{Query: query})
		if err != nil || len(found.GetEntries()) > 1 || want == "" && len(found.GetEntries()) != 0 ||
			want != "" && (len(found.GetEntries()) != 1 || found.GetEntries()[0].GetName() != want) {
			t.Errorf("Index of %q = %v, %v, want %q", query, found.GetEntries(), err, want)
		}
	}
	if installed, err := s.Install(ctx, &petv1.InstallRequest{Entry: "fox"}); err != nil || installed.GetPet().GetTitle() != "Red Fox" {
		t.Errorf("Install for the left-out entry fox = %v, %v, want it installed", installed, err)
	}
	for entry, want := range map[string]string{"stray": "outside the index domain", "ghost": "not in the index"} {
		if _, err := s.Install(ctx, &petv1.InstallRequest{Entry: entry}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("Install for %s = %v, want FailedPrecondition saying %q", entry, err, want)
		}
	}
}

// TestTheIndexIsKeptUntilItIsAskedFresh verifies that the index is fetched once and answered from memory after that, also while the catalog
// is down, that Fresh fetches it again and fails with Unavailable when it cannot, that another address is never answered from the first
// address's index, and that an unset address means the public catalog.
func TestTheIndexIsKeptUntilItIsAskedFresh(t *testing.T) {
	if s, _ := served(t); store.IndexOf(s.config) != pet.Index {
		t.Errorf("IndexOf with no setting = %s, want %s", store.IndexOf(s.config), pet.Index)
	}
	s, c := catalogued(t)
	ctx := t.Context()
	for range 2 {
		if _, err := s.Index(ctx, &petv1.IndexRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := c.times("/index.json"); n != 1 {
		t.Errorf("two lists fetched the index %d times, want once", n)
	}
	if _, err := s.Index(ctx, &petv1.IndexRequest{Fresh: true}); err != nil || c.times("/index.json") != 2 {
		t.Errorf("a fresh list = %v after %d fetches, want a second one", err, c.times("/index.json"))
	}
	c.fall(true)
	if _, err := s.Index(ctx, &petv1.IndexRequest{Fresh: true}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("a fresh list of a catalog that is down = %v, want Unavailable", err)
	}
	if kept, err := s.Index(ctx, &petv1.IndexRequest{}); err != nil || len(kept.GetEntries()) != 3 {
		t.Errorf("a list while the catalog is down = %v, %v, want the kept index", kept, err)
	}
	c.fall(false)
	for path, want := range map[string]string{"/gone.json": "404", "/pets/owl/sheet.png": "not valid JSON"} {
		set(t, s, widgetsconfig.PetIndex, c.address+path)
		if _, err := s.Index(ctx, &petv1.IndexRequest{}); connect.CodeOf(err) != connect.CodeUnavailable ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("Index at %s = %v, want Unavailable saying %q", path, err, want)
		}
	}
}

// thumbs returns the names of the cached thumbnails that match pattern.
func thumbs(t *testing.T, s *service, pattern string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(s.store.Dir(), store.Thumbs, pattern))
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range found {
		found[i] = filepath.Base(path)
	}
	return found
}

// TestThumbnailsAreDrawnOncePerSheet verifies that a thumbnail is a 96 pixel wide PNG that shows the first idle frame, drawn from the
// catalog's sheet once and from an installed pet's sheet again after it changed, that one picture is kept per pet, that removing a pet
// drops its own picture and keeps the picture for a pet with a name that starts alike, and that no other host is ever asked.
func TestThumbnailsAreDrawnOncePerSheet(t *testing.T) {
	s, c := catalogued(t)
	thumb := func(name, address string) *petv1.ThumbResponse {
		t.Helper()
		made, err := s.Thumb(t.Context(), &petv1.ThumbRequest{Name: name, Address: address})
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	red := func(made *petv1.ThumbResponse) uint8 {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(made.GetPng()))
		if err != nil {
			t.Fatalf("the thumbnail for %s (made %v) is not a PNG: %v", made.GetName(), made.GetOk(), err)
		}
		if size := img.Bounds(); size.Dx() != pet.ThumbW || size.Dy() != pet.ThumbW*pet.FrameH/pet.FrameW {
			t.Errorf("the thumbnail for %s is %v, want 96 pixels wide in a frame's shape", made.GetName(), size)
		}
		return color.NRGBAModel.Convert(img.At(45, 50)).(color.NRGBA).R
	}
	owl := c.address + "/pets/owl/sheet.png"
	for range 2 {
		if made := thumb(" owl ", owl); made.GetName() != "owl" || red(made) != 200 {
			t.Errorf("the thumbnail of owl = %s, want its first idle frame", made.GetName())
		}
	}
	if n := c.times("/pets/owl/sheet.png"); n != 1 {
		t.Errorf("two thumbnails fetched the sheet %d times, want once", n)
	}
	thumb("owl", c.address+"/curated/owl/sheet.png")
	if kept := thumbs(t, s, "owl.*.png"); len(kept) != 1 {
		t.Errorf("the thumbnails kept for owl = %v, want only the newest", kept)
	}
	for name, address := range map[string]string{"stray": "http://elsewhere.invalid/pets/stray/sheet.png", "ghost": "", "../owl": owl,
		"lost": c.address + "/lost.png"} {
		if made := thumb(name, address); made.GetOk() || len(made.GetPng()) != 0 || made.GetName() != name {
			t.Errorf("the thumbnail for %s at %q = %v, want an empty picture", name, address, made)
		}
	}
	installs(t, s, "fox.png")
	if got := red(thumb("fox", "")); got != 200 {
		t.Errorf("the thumbnail for the installed fox has red %d, want 200", got)
	}
	found, err := s.store.Find("fox")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(found.Sheet, sheetOfTwo(t, 90), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := red(thumb("fox", "")); got != 90 {
		t.Errorf("the thumbnail after the sheet changed has red %d, want 90", got)
	}
	if kept := thumbs(t, s, "fox.*.png"); len(kept) != 1 {
		t.Errorf("the thumbnails kept for fox = %v, want only the newest", kept)
	}
	const other = "fox.v2.0123456789ab.png"
	if err := os.WriteFile(filepath.Join(s.store.Dir(), store.Thumbs, other), []byte("a picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Remove(t.Context(), &petv1.NameRequest{Name: "fox"}); err != nil || !removed.GetRemoved() {
		t.Fatalf("Remove(fox) = %v, %v", removed, err)
	}
	if kept := thumbs(t, s, "fox.*.png"); !slices.Equal(kept, []string{other}) {
		t.Errorf("the thumbnails kept after fox was removed = %v, want only the picture for fox.v2", kept)
	}
}

// TestAnExportedPetInstallsAgain verifies that Export gives a zip that installs as the same pet under a free name, that a folder that
// cannot be loaded keeps its name from being taken, and that a sheet sent without a file name is titled Pet. It also verifies that a pet
// that is not installed, a zip without a sheet and bytes that are not a picture are refused.
func TestAnExportedPetInstallsAgain(t *testing.T) {
	s, _ := served(t)
	ctx := t.Context()
	installs(t, s, "fox.png")
	exported, err := s.Export(ctx, &petv1.NameRequest{Name: "fox"})
	if err != nil || exported.GetFile() != "fox.zip" || !pet.Zipped(exported.GetData()) {
		t.Fatalf("Export(fox) = %s with %d bytes, %v, want fox.zip", exported.GetFile(), len(exported.GetData()), err)
	}
	copied, err := s.Install(ctx, &petv1.InstallRequest{Data: exported.GetData(), File: exported.GetFile()})
	if err != nil || copied.GetPet().GetName() != "fox-2" || copied.GetPet().GetTitle() != "Fox" || copied.GetPet().GetDownloaded() {
		t.Fatalf("Install from the exported zip = %v, %v, want another pet titled Fox", copied, err)
	}
	first, err := s.Sheet(ctx, &petv1.SheetRequest{Name: "fox"})
	if err != nil {
		t.Fatal(err)
	}
	if second, err := s.Sheet(ctx, &petv1.SheetRequest{Name: "fox-2"}); err != nil || !bytes.Equal(second.GetData(), first.GetData()) {
		t.Errorf("the copy's sheet = %d bytes, %v, want %d like the exported pet", len(second.GetData()), err, len(first.GetData()))
	}
	if err := os.MkdirAll(filepath.Join(s.store.Dir(), store.Mine, "owl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !s.store.Taken("owl") || !s.store.Taken("fox") || s.store.Taken("wolf") {
		t.Error("Taken does not match the folders on disk")
	}
	if name := installs(t, s, "owl.png"); name != "owl-2" {
		t.Errorf("owl.png was installed as %s, want owl-2 beside the folder that cannot be loaded", name)
	}
	unnamed, err := s.Install(ctx, &petv1.InstallRequest{Data: sheetOfTwo(t, 200)})
	if err != nil || unnamed.GetPet().GetName() != "pet" || unnamed.GetPet().GetTitle() != "Pet" {
		t.Errorf("Install with no file name = %v, %v, want a pet titled Pet", unnamed, err)
	}
	if _, err := s.Export(ctx, &petv1.NameRequest{Name: "ghost"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Export for a pet that is not installed = %v, want FailedPrecondition", err)
	}
	for what, data := range map[string][]byte{"a cut zip": exported.GetData()[:40], "text": []byte("not a picture")} {
		if _, err := s.Install(ctx, &petv1.InstallRequest{Data: data, File: "wolf.png"}); connect.CodeOf(err) !=
			connect.CodeFailedPrecondition || s.store.Taken("wolf") {
			t.Errorf("Install from %s = %v, want FailedPrecondition and nothing installed", what, err)
		}
	}
}

// TestThePetShownIsNamedOrTheOnlyOne verifies which pet /pet shows. A given name matches the pet's name, what the name slugs to or the
// title in any letter case. A blank name picks the pet in the Pet setting, and when that is blank too, the only one installed. Each refusal
// says what to do.
func TestThePetShownIsNamedOrTheOnlyOne(t *testing.T) {
	s, _ := served(t)
	refused := func(named, want string) {
		t.Helper()
		if shown, err := s.store.Shown(s.config, named); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Shown(%q) = %s, %v, want a refusal saying %q", named, shown.Name, err, want)
		}
	}
	shows := func(named, want string) {
		t.Helper()
		if shown, err := s.store.Shown(s.config, named); err != nil || shown.Name != want {
			t.Errorf("Shown(%q) = %s, %v, want %s", named, shown.Name, err, want)
		}
	}
	refused("", "No pet is installed yet.")
	installs(t, s, "fox.png")
	shows("", "fox")
	shows(" fox ", "fox")
	installs(t, s, "night-owl.png")
	shows("Night Owl", "night-owl")
	refused("", "2 pets are installed")
	refused("ghost", "No pet named ghost is installed.")
	// The title's own name is taken, so the pet keeps its name under a title that names another folder.
	if name, err := s.store.Rename("fox", "Night Owl"); err != nil || name != "fox" {
		t.Fatalf("Rename to a title whose name is taken = %s, %v, want the name kept", name, err)
	}
	if removed, err := s.store.Remove("night-owl"); err != nil || !removed {
		t.Fatalf("Remove(night-owl) = %v, %v", removed, err)
	}
	shows("NIGHT OWL", "fox")
	if options := s.store.Options(); len(options) != 1 || options[0].Value != "fox" || options[0].Title != "Night Owl" {
		t.Errorf("Options = %v, want fox titled Night Owl", options)
	}
	installs(t, s, "wolf.png")
	set(t, s, widgetsconfig.PetName, "Night Owl")
	if named := store.Named(s.config); named != "Night Owl" {
		t.Errorf("Named = %q, want the pet in the setting", named)
	}
	shows("", "fox")
	shows("wolf", "wolf")
	set(t, s, widgetsconfig.PetName, "ghost")
	refused("", "The pet ghost that "+widgetsconfig.PetName+" names is not installed.")
}

// TestAQuoteCountsThePictures verifies that a quote gives the service, the model with its price and the fewest and most pictures for the
// looks and poses in the request, or for the settings when the request leaves them out, that looks stay within their limit, and that the
// count comes with the problem when no service can hatch.
func TestAQuoteCountsThePictures(t *testing.T) {
	s := painted(t)
	quoted := func(request *petv1.QuoteRequest, looks int, looking bool) *petv1.QuoteResponse {
		t.Helper()
		quote, err := s.Quote(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if least, most := hatch.Pictures(looks, looking); quote.GetLeast() != int32(least) || quote.GetMost() != int32(most) {
			t.Errorf("Quote(%v) = %d to %d pictures, want %d to %d", request, quote.GetLeast(), quote.GetMost(), least, most)
		}
		return quote
	}
	if quote := quoted(&petv1.QuoteRequest{}, 1, false); quote.GetService() != "painter" || quote.GetTitle() != "Painter" ||
		quote.GetProblem() != "" {
		t.Errorf("Quote = %v, want Painter with no problem", quote)
	}
	quoted(&petv1.QuoteRequest{Looks: 90, Looking: proto.Bool(true)}, widgetsconfig.MostLooks, true)
	set(t, s, "painter.model", "model-a")
	set(t, s, widgetsconfig.HatchLooks, 2)
	set(t, s, widgetsconfig.HatchLooking, true)
	if quote := quoted(&petv1.QuoteRequest{}, 2, true); quote.GetModel() != "Model A" || quote.GetPrice() != "$0.01 a picture" {
		t.Errorf("Quote = model %q at %q, want the set model with its price", quote.GetModel(), quote.GetPrice())
	}
	quoted(&petv1.QuoteRequest{Looks: 3, Looking: proto.Bool(false)}, 3, false)
	set(t, s, widgetsconfig.HatchService, "nosuch")
	if quote := quoted(&petv1.QuoteRequest{}, 2, true); quote.GetService() != "" ||
		!strings.Contains(quote.GetProblem(), "nosuch, set in "+widgetsconfig.HatchService) || !strings.Contains(quote.GetProblem(), "Painter") {
		t.Errorf("Quote with an unknown service = %v, want the problem naming it and the service that can hatch", quote)
	}
	s, _ = served(t)
	if quote := quoted(&petv1.QuoteRequest{}, 1, false); quote.GetService() != "" || !strings.Contains(quote.GetProblem(), "none is set up") {
		t.Errorf("Quote with no image service = %v, want the problem", quote)
	}
}

// TestFollowEndsWithItsHatch follows hatches over a connection and verifies that the state comes at once and again when the hatch is
// discarded, after which the stream ends, that removing a hatch's folder ends its stream with NotFound, and that Follow and Discard answer
// NotFound for another profile's hatch and for an unknown ID.
func TestFollowEndsWithItsHatch(t *testing.T) {
	s, _ := served(t)
	services := connect.NewServer()
	petv1connect.RegisterPetServiceHandler(services, s)
	client := petv1connect.NewPetServiceClient(connect.NewClient(connectinprocess.New(services)))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const id, other = "0123456789abcdef", "fedcba9876543210"
	// follow opens a hatch's stream and reads the state it starts with.
	follow := func(id string) petv1connect.PetServiceFollowClientStream {
		t.Helper()
		stream, err := client.Follow(ctx, &petv1.HatchIdRequest{Id: id})
		if err != nil {
			t.Fatal(err)
		}
		if first, err := stream.Receive(); err != nil || first.GetHatch().GetId() != id || first.GetHatch().GetState() != hatchery.Picking {
			t.Fatalf("the first message from Follow = %v, %v, want the hatch waiting for a pick", first, err)
		}
		return stream
	}
	look(t, s, id, hatchery.Picking)
	stream := follow(id)
	defer stream.Close()
	discarded, err := s.Discard(ctx, &petv1.HatchIdRequest{Id: id})
	if err != nil || discarded.GetHatch().GetState() != hatchery.Discarded || !discarded.GetHatch().GetEnded() {
		t.Fatalf("Discard = %v, %v, want the hatch discarded", discarded, err)
	}
	if next, err := stream.Receive(); err != nil || next.GetHatch().GetState() != hatchery.Discarded {
		t.Errorf("the message after the discard = %v, %v, want the hatch discarded", next, err)
	}
	if next, err := stream.Receive(); !errors.Is(err, io.EOF) {
		t.Errorf("Follow after the hatch ended = %v, %v, want the end of the stream", next, err)
	}
	if _, err := s.Look(ctx, &petv1.LookRequest{Id: id}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Look for a discarded hatch = %v, want its pictures deleted", err)
	}
	if again, err := s.Discard(ctx, &petv1.HatchIdRequest{Id: id}); err != nil || !proto.Equal(again, discarded) {
		t.Errorf("Discard again = %v, %v, want the first answer %v", again, err, discarded)
	}
	look(t, s, other, hatchery.Picking)
	gone := follow(other)
	defer gone.Close()
	if err := os.RemoveAll(filepath.Join(s.store.Hatching(), other)); err != nil {
		t.Fatal(err)
	}
	if next, err := gone.Receive(); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Follow for a hatch that was removed = %v, %v, want NotFound", next, err)
	}
	look(t, s, other, hatchery.Picking)
	if moved, err := s.hatches.Rename("default", "work"); err != nil || moved != 2 {
		t.Fatalf("Rename = %d, %v, want both hatches moved to another profile", moved, err)
	}
	for _, id := range []string{other, "ffffffffffffffff", ""} {
		if _, err := s.Discard(ctx, &petv1.HatchIdRequest{Id: id}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("Discard(%q) = %v, want NotFound", id, err)
		}
		// A refused stream reports the refusal in its first message.
		refused, err := client.Follow(ctx, &petv1.HatchIdRequest{Id: id})
		if err == nil {
			_, err = refused.Receive()
			refused.Close()
		}
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("Follow(%q) = %v, want NotFound", id, err)
		}
	}
	if it, err := s.hatches.Get(other); err != nil || it.State != hatchery.Picking {
		t.Errorf("the other profile's hatch = %+v, %v, want it untouched", it, err)
	}
}

// TestSheetsThatMovedBeforeTheWatchAreTold starts the sheet watcher with a pet on disk that is new to the watcher, like a pet that came
// while the watch opened, and expects a change for that pet. Then it removes the pet's folder by hand and expects another change.
func TestSheetsThatMovedBeforeTheWatchAreTold(t *testing.T) {
	s, heard := served(t)
	folder := filepath.Join(s.store.Dir(), store.Mine, "owl")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "spritesheet.png"), sheetOfTwo(t, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	s.watchMu.Lock()
	s.unwatch, s.watched = make(chan struct{}), make(chan struct{})
	go s.watchSheets(s.unwatch, s.watched)
	s.watchMu.Unlock()
	if !changeNaming(heard, "owl", 30*time.Second) {
		t.Fatal("a pet that came before the watch opened did not raise a change for it")
	}
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	// A change for the settling sheet may come in between, so the changes are read until the watcher no longer knows the pet.
	for known := true; known; {
		if !changeNaming(heard, "owl", 30*time.Second) {
			t.Fatal("a pet folder removed by hand did not raise a change for its pet")
		}
		s.revsMu.Lock()
		_, known = s.revs["owl"]
		s.revsMu.Unlock()
	}
}

// TestNoSheetWatcherStartsAfterClose verifies that a service that closed before clients could reach it does not start a sheet watcher.
func TestNoSheetWatcherStartsAfterClose(t *testing.T) {
	s, _ := served(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.watch()
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	if s.unwatch != nil {
		t.Error("a closed service started a sheet watcher")
	}
}

// followed returns the moods the pet hooks keep and a function that fires an event at those hooks for the default profile, failing the
// test when a hook answers anything, since an observer never does.
func followed(t *testing.T, cfg *config.Config) (*mood.Moods, func(event hooks.Event)) {
	t.Helper()
	moods, registry := mood.New(), &hooks.Registry{}
	widgetshooks.Register(registry, moods)
	return moods, func(event hooks.Event) {
		t.Helper()
		ran := 0
		for _, hook := range registry.Hooks(cfg) {
			if hook.Point != event.Point() {
				continue
			}
			ran++
			if result, err := hook.Run(t.Context(), event); result != nil || err != nil {
				t.Errorf("the hook %s answered %v, %v, want nothing", hook.Name, result, err)
			}
		}
		if ran != 1 {
			t.Errorf("%d pet hooks ran on %s, want 1", ran, event.Point())
		}
	}
}

// done returns the event for a tool call that finished in turn.
func done(turn string) hooks.ToolDone {
	return hooks.ToolDone{Outcome: hooks.Outcome{Call: hooks.Call{Tool: "read_file", Turn: turn}}}
}

// TestThePetFollowsTheAgent fires the reply events at the pet's hooks and verifies the mood after each: working from the message or from
// the first finished tool call, asking while a question is open, done or failed for a while after the reply ended and idle after a stopped
// one, asleep once nothing happened for long, and never working again for a reply that ended.
func TestThePetFollowsTheAgent(t *testing.T) {
	s, _ := served(t)
	moods, fire := followed(t, s.config)
	feels := func(when string, later time.Duration, want mood.Mood) {
		t.Helper()
		if got := moods.Of("default", time.Now().Add(later)); got != want {
			t.Errorf("the mood %s = %s, want %s", when, got, want)
		}
	}
	feels("before anything ran", 0, mood.Idle)
	feels("after nothing ran for long", mood.Naps, mood.Asleep)
	fire(hooks.Prompt{})
	feels("after a message with no turn", 0, mood.Idle)
	fire(hooks.Prompt{Turn: "one"})
	feels("in a reply", 0, mood.Working)
	feels("in a reply that takes long", mood.Naps, mood.Working)
	fire(hooks.HumanInput{ID: "ask", Turn: "one"})
	feels("with a question open", mood.Naps, mood.Asking)
	fire(hooks.HumanAnswered{HumanInput: hooks.HumanInput{ID: "ask", Turn: "one"}, Outcome: "once"})
	feels("after the answer", 0, mood.Working)
	fire(hooks.TurnEnded{Turn: "one", Completed: true})
	feels("after the reply finished", 0, mood.Done)
	feels("a while after the reply finished", mood.Lingers, mood.Idle)
	feels("long after the reply finished", mood.Naps, mood.Asleep)
	fire(done("one"))
	feels("after a late tool call from the finished reply", 0, mood.Done)
	fire(done("two"))
	feels("after the first tool call in a continued reply", 0, mood.Working)
	fire(hooks.TurnEnded{Turn: "two", Completed: true, Interrupted: true})
	feels("after the reply was stopped", 0, mood.Idle)
	fire(hooks.Prompt{Turn: "three"})
	fire(hooks.Prompt{Turn: "four"})
	fire(hooks.HumanInput{ID: "ask", Turn: "three"})
	fire(hooks.TurnEnded{Turn: "three", Failed: true})
	feels("while another reply still runs and the question ended with its own", 0, mood.Working)
	fire(hooks.TurnEnded{Turn: "four"})
	feels("after the reply failed", 0, mood.Failed)
	feels("a while after the reply failed", mood.Lingers, mood.Idle)
}

// TestMoodsBelongToAProfile verifies that a profile's mood moves with its name, that a deleted profile's mood is dropped, that no other
// profile sees it, and that a reply that ended stays ended after many others did.
func TestMoodsBelongToAProfile(t *testing.T) {
	moods := mood.New()
	feels := func(profile string, want mood.Mood) {
		t.Helper()
		if got := moods.Of(profile, time.Now()); got != want {
			t.Errorf("the mood for %s = %s, want %s", profile, got, want)
		}
	}
	moods.Began("default", "one")
	feels("default", mood.Working)
	feels("work", mood.Idle)
	moods.Rename("default", "studio")
	feels("studio", mood.Working)
	feels("default", mood.Idle)
	moods.Rename("nobody", "work")
	feels("work", mood.Idle)
	moods.Asked("studio", "", "one")
	feels("studio", mood.Working)
	moods.Forget("studio")
	feels("studio", mood.Idle)
	for i := range 200 {
		turn := fmt.Sprintf("turn-%d", i)
		moods.Began("default", turn)
		moods.Ended("default", turn, mood.Done)
	}
	moods.Began("default", "turn-0")
	feels("default", mood.Done)
}

// moving returns a sprite sheet with nine rows. The colors in each frame tell its place: red is ten times the row counted from 1, and green
// fifty times the column counted from 1. Every frame fills the same box.
func moving(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 3*pet.FrameW, len(pet.Rows)*pet.FrameH))
	for row, name := range pet.Rows {
		frames := map[string]int{"idle": 2, "waving": 3, "jumping": 2, "waiting": 2, "running": 2}[name]
		for col := range max(frames, 1) {
			for y := 20; y < 180; y++ {
				for x := 30; x < 150; x++ {
					img.Set(col*pet.FrameW+x, row*pet.FrameH+y, color.NRGBA{R: uint8(10 * (row + 1)), G: uint8(50 * (col + 1)), A: 255})
				}
			}
		}
	}
	return encoded(t, img)
}

// companion returns a function that sends a request to the built-in pet widget over the pets of s and the moods it follows.
func companion(t *testing.T, s *service, moods *mood.Moods) func(request proto.Message) (proto.Message, error) {
	t.Helper()
	registry := &extensions.Registry{}
	widgetsextensions.Register(registry, widgetsservice.New(), s.store, moods)
	widget, ok := registry.Builtin(s.config, "pet")
	if !ok {
		t.Fatal("no built-in widget is named pet")
	}
	if spec := widget.Spec; !spec.GetTick() || spec.GetRefresh().AsDuration() != pet.Frame {
		t.Errorf("the pet widget ticks every %s, want once per frame", spec.GetRefresh().AsDuration())
	}
	return func(request proto.Message) (proto.Message, error) {
		return widget.Serve(t.Context(), s.config, request)
	}
}

// TestTheCompanionPlaysTheMood opens the pet widget and verifies the frame each tick shows: one wave, the idle loop, each mood's animation
// from its first frame, one jump before the review for a finished reply, the words under the pet only where they have a row, and that a
// tick closes the widget once its pet is gone.
func TestTheCompanionPlaysTheMood(t *testing.T) {
	s, _ := served(t)
	if _, err := s.Install(t.Context(), &petv1.InstallRequest{Data: moving(t), File: "fox.png"}); err != nil {
		t.Fatal(err)
	}
	moods := mood.New()
	ask := companion(t, s, moods)
	var held []byte
	send := func(request proto.Message) *protocolv1.WidgetState {
		t.Helper()
		answer, err := ask(request)
		state, ok := answer.(*protocolv1.WidgetState)
		if err != nil || !ok {
			t.Fatalf("the pet widget answered %v, %v, want its state", answer, err)
		}
		held = state.GetState()
		return state
	}
	plays := func(when, row string, frame int, words string) {
		t.Helper()
		answer, err := ask(&protocolv1.WidgetRender{State: held, Cols: 40, Rows: 12})
		view, ok := answer.(*protocolv1.WidgetView)
		if err != nil || !ok || len(view.GetLines()) != 2 || view.GetLines()[0].GetPictureMime() != "image/png" {
			t.Fatalf("the pet widget %s showed %v, %v, want a picture over a line of words", when, answer, err)
		}
		img, err := png.Decode(bytes.NewReader(view.GetLines()[0].GetPicture()))
		if err != nil {
			t.Fatal(err)
		}
		if size := img.Bounds(); size.Dx() != 120 || size.Dy() != 160 {
			t.Errorf("the frame %s is %v, want the opaque box of 120x160", when, size)
		}
		at := color.NRGBAModel.Convert(img.At(60, 80)).(color.NRGBA)
		if r, col := int(at.R)/10-1, int(at.G)/50-1; r != slices.Index(pet.Rows, row) || col != frame {
			t.Errorf("the pet %s shows frame %d of row %d, want frame %d of %s", when, col, r, frame, row)
		}
		said := ""
		for _, span := range view.GetLines()[1].GetSpans() {
			said += span.GetText()
		}
		if said != "Fox "+words {
			t.Errorf("the words %s = %q, want %q", when, said, "Fox "+words)
		}
	}
	tick := func() *protocolv1.WidgetState {
		t.Helper()
		return send(&protocolv1.WidgetTick{State: held})
	}
	if state := send(&protocolv1.WidgetOpen{Argument: "fox"}); !state.GetOpen() {
		t.Fatal("the pet widget opened closed")
	}
	plays("just opened", "waving", 0, "is idle")
	for _, step := range []struct {
		row   string
		frame int
	}{{"waving", 1}, {"waving", 2}, {"idle", 0}, {"idle", 1}, {"idle", 0}} {
		tick()
		plays("after the wave began", step.row, step.frame, "is idle")
	}
	moods.Began("default", "one")
	tick()
	plays("in a reply", "running", 0, "is working")
	tick()
	plays("in a reply", "running", 1, "is working")
	moods.Asked("default", "ask", "one")
	tick()
	plays("with a question open", "waiting", 0, "waits for your answer")
	moods.Ended("default", "one", mood.Done)
	for _, step := range []struct {
		row   string
		frame int
	}{{"jumping", 0}, {"jumping", 1}, {"review", 0}, {"review", 0}} {
		tick()
		plays("after the reply finished", step.row, step.frame, "finished")
	}
	moods.Ended("default", "two", mood.Failed)
	tick()
	plays("after a reply failed", "failed", 0, "ran into a failure")
	if answer, err := ask(&protocolv1.WidgetRender{State: held, Cols: 40, Rows: 1}); err != nil ||
		len(answer.(*protocolv1.WidgetView).GetLines()) != 1 {
		t.Errorf("the pet widget in one row = %v, %v, want only the picture", answer, err)
	}
	if removed, err := s.store.Remove("fox"); err != nil || !removed {
		t.Fatalf("Remove(fox) = %v, %v", removed, err)
	}
	// The widget trusts what it read about the pet for a second, so it is ticked until it looks again.
	deadline := time.Now().Add(30 * time.Second)
	for tick().GetOpen() {
		if time.Now().After(deadline) {
			t.Fatal("the pet widget stayed open after its pet was removed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTheCompanionSaysWhatIsWrong verifies that the pet widget refuses to open without a pet and refuses a state it cannot read and a key,
// and that a pet with an unreadable sheet keeps the widget open and shows why.
func TestTheCompanionSaysWhatIsWrong(t *testing.T) {
	s, _ := served(t)
	ask := companion(t, s, mood.New())
	for want, request := range map[string]proto.Message{
		"No pet is installed yet.":      &protocolv1.WidgetOpen{},
		"No pet named ghost":            &protocolv1.WidgetOpen{Argument: "ghost"},
		"state could not be read":       &protocolv1.WidgetTick{State: []byte("{")},
		"Open the pet again with /pet.": &protocolv1.WidgetRender{State: []byte("{}"), Cols: 40, Rows: 12},
		"does not handle":               &protocolv1.WidgetInput{},
	} {
		if answer, err := ask(request); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%T = %v, %v, want a refusal saying %q", request, answer, err, want)
		}
	}
	installs(t, s, "fox.png")
	found, err := s.store.Find("fox")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(found.Sheet, []byte("not a picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	answer, err := ask(&protocolv1.WidgetOpen{})
	if err != nil {
		t.Fatal(err)
	}
	answer, err = ask(&protocolv1.WidgetTick{State: answer.(*protocolv1.WidgetState).GetState()})
	if err != nil || !answer.(*protocolv1.WidgetState).GetOpen() {
		t.Fatalf("a tick with a sheet that cannot be read = %v, %v, want the widget open", answer, err)
	}
	answer, err = ask(&protocolv1.WidgetRender{State: answer.(*protocolv1.WidgetState).GetState(), Cols: 40, Rows: 12})
	if err != nil {
		t.Fatal(err)
	}
	if lines := answer.(*protocolv1.WidgetView).GetLines(); len(lines) != 1 || len(lines[0].GetSpans()) != 1 ||
		!strings.Contains(lines[0].GetSpans()[0].GetText(), "The sprite sheet for Fox could not be read") {
		t.Errorf("the widget with a sheet that cannot be read shows %v, want why", lines)
	}
}

// examined returns the findings from one of the plugin's doctor checks by their keys.
func examined(t *testing.T, s *service, name string) map[string]doctor.Finding {
	t.Helper()
	registry := &doctor.Registry{}
	widgetsdoctor.Register(registry, widgetsservice.New(), s.store, s.hatches)
	for _, check := range registry.Checks(s.config) {
		if check.Name != name {
			continue
		}
		findings, err := check.Run(t.Context(), s.config)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]doctor.Finding{}
		for _, finding := range findings {
			out[finding.Named()] = finding
		}
		return out
	}
	t.Fatalf("the plugin has no doctor check %s", name)
	return nil
}

// TestDoctorNamesTheHatchesToFinish verifies that the doctor lists the hatches that wait for the user, a stopped one as a warning and a
// failed or hatched one as a note, and leaves out the ones that ended.
func TestDoctorNamesTheHatchesToFinish(t *testing.T) {
	s, _ := served(t)
	if found := examined(t, s, "widgets.hatches"); len(found) != 0 {
		t.Errorf("the findings with no hatch = %v, want an empty list", found)
	}
	want := map[string]doctor.Status{}
	for id, each := range map[string]struct {
		state  string
		status doctor.Status
	}{"0000000000000001": {hatchery.Stopped, doctor.Warn}, "0000000000000002": {hatchery.Failed, doctor.Note},
		"0000000000000003": {hatchery.Ready, doctor.Note}} {
		look(t, s, id, each.state)
		want["hatch/"+id] = each.status
	}
	look(t, s, "0000000000000004", hatchery.Kept)
	found := examined(t, s, "widgets.hatches")
	if len(found) != len(want) {
		t.Errorf("the findings = %v, want a finding for each hatch that waits", found)
	}
	for key, status := range want {
		if finding, ok := found[key]; !ok || finding.Status != status || !strings.Contains(finding.Detail, "Fox") ||
			!strings.Contains(finding.Fix, "/hatch") {
			t.Errorf("the finding %s = %+v, want status %v with the pet and the command that finishes it", key, finding, status)
		}
	}
}

// TestDoctorRepairsThePets verifies that the doctor passes sound pets and reports a pet it cannot load or decode. It downloads such a pet
// again when it was downloaded, and never offers that for the user's own pet. It brings back a downloaded pet that is gone, and says why
// when the catalog is down. It clears a Pet setting that does not match any pet, but keeps the setting when it can bring that pet back, and
// reports a folder it cannot read.
func TestDoctorRepairsThePets(t *testing.T) {
	s, c := catalogued(t)
	if found := examined(t, s, "widgets.pets"); len(found) != 1 || found["Installed pets are valid"].Status != doctor.Good {
		t.Errorf("the findings with no pet = %v, want one good one", found)
	}
	installs(t, s, "fox.png")
	if _, err := s.Install(t.Context(), &petv1.InstallRequest{Entry: "owl"}); err != nil {
		t.Fatal(err)
	}
	fox, err := s.store.Find("fox")
	if err != nil {
		t.Fatal(err)
	}
	owl, err := s.store.Find("owl")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(fox.Sheet, []byte("not a picture"), 0o600), os.Remove(owl.Sheet)); err != nil {
		t.Fatal(err)
	}
	set(t, s, widgetsconfig.PetName, "owl")
	found := examined(t, s, "widgets.pets")
	if len(found) != 2 || found["broken/fox"].Status != doctor.Warn || found["broken/fox"].Repair != nil ||
		found["broken/owl"].Repair == nil {
		t.Fatalf("the findings with two broken pets = %v, want both named and the downloaded one repairable", found)
	}
	if said, err := found["broken/owl"].Repair(t.Context()); err != nil || said != "Redownloaded 1 pet." {
		t.Errorf("the repair of owl = %q, %v", said, err)
	}
	if found := examined(t, s, "widgets.pets"); len(found) != 1 || found["broken/fox"].Status != doctor.Warn {
		t.Errorf("the findings after the repair = %v, want only fox", found)
	}
	if err := os.RemoveAll(owl.Dir); err != nil {
		t.Fatal(err)
	}
	found = examined(t, s, "widgets.pets")
	if missing := found["missing"]; len(found) != 2 || missing.Status != doctor.Warn || missing.Detail != "owl" || missing.Repair == nil {
		t.Fatalf("the findings with owl gone = %v, want it missing and the setting for it left out", found)
	}
	c.fall(true)
	if said, err := found["missing"].Repair(t.Context()); err == nil || !strings.Contains(err.Error(), "owl: ") {
		t.Errorf("the repair while the catalog is down = %q, %v, want why owl was not downloaded", said, err)
	}
	c.fall(false)
	if said, err := found["missing"].Repair(t.Context()); err != nil || said != "Redownloaded 1 pet." {
		t.Errorf("the repair for the missing pet = %q, %v", said, err)
	}
	if _, err := s.store.Find("owl"); err != nil || len(s.store.Missing()) != 0 {
		t.Errorf("owl after the repair = %v with %v missing, want it installed", err, s.store.Missing())
	}
	set(t, s, widgetsconfig.PetName, "ghost")
	shown := examined(t, s, "widgets.pets")["shown"]
	if shown.Status != doctor.Warn || shown.Detail != "ghost" || shown.Repair == nil {
		t.Fatalf("the finding on a set pet that is not installed = %+v, want a repairable warning", shown)
	}
	if _, err := shown.Repair(t.Context()); err != nil || store.Named(s.config) != "" {
		t.Errorf("the repair for the setting = %v with %q set, want it cleared", err, store.Named(s.config))
	}
	// The record for a downloaded pet does not turn the user's own pet into a download.
	record := `{"pets":{"fox":{"from":"` + c.address + `/pets/fox/sheet.png","at":"2026-01-01T00:00:00Z"}}}`
	if err := os.WriteFile(filepath.Join(s.store.Dir(), store.Record), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	if finding, ok := examined(t, s, "widgets.pets")["broken/fox"]; !ok || finding.Repair != nil {
		t.Errorf("the finding on the user's own broken pet = %+v, want it without a download", finding)
	}
	s, _ = served(t)
	if err := os.WriteFile(s.store.Dir(), []byte("no folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Readable(); err == nil {
		t.Error("Readable for a file instead of the folder = nil, want an error")
	}
	if found := examined(t, s, "widgets.pets"); len(found) != 1 || found["folder"].Status != doctor.Fail {
		t.Errorf("the findings with a folder that cannot be read = %v, want only that finding", found)
	}
}

// reported returns the Pet row in the plugin's status section at depth.
func reported(t *testing.T, s *service, depth status.Depth) status.Row {
	t.Helper()
	registry := &status.Registry{}
	widgetsstatus.Register(registry, widgetsservice.New(), s.store, s.hatches)
	for _, section := range registry.Sections(t.Context(), status.Ask{Config: s.config, Depth: depth}) {
		if row, ok := under(section.Rows, "Pet"); ok {
			return row
		}
	}
	t.Fatal("the status has no Pet row")
	return status.Row{}
}

// under returns the row labeled label among rows.
func under(rows []status.Row, label string) (status.Row, bool) {
	at := slices.IndexFunc(rows, func(row status.Row) bool { return row.Label == label })
	if at < 0 {
		return status.Row{}, false
	}
	return rows[at], true
}

// TestStatusSaysWhichPetIsShown verifies the Pet row in the status: which pet /pet shows or why there is none, and the installed pets under
// it by origin. Only the full report adds the pets that cannot be loaded, the folder, the index and the unfinished hatches.
func TestStatusSaysWhichPetIsShown(t *testing.T) {
	s, _ := catalogued(t)
	says := func(when, value string, mark status.Mark, installed string) {
		t.Helper()
		row := reported(t, s, status.Brief)
		pets, _ := under(row.Rows, "Installed pets")
		if row.Value != value || row.Mark != mark || pets.Value != installed || len(row.Rows) != 1 || len(pets.Rows) != 0 {
			t.Errorf("the status %s = %+v, want only %q over %q", when, row, value, installed)
		}
	}
	says("with no pet", "None installed", status.Off, "None")
	installs(t, s, "fox.png")
	says("with one pet", "Fox", status.Good, "1 pet")
	if _, err := s.Install(t.Context(), &petv1.InstallRequest{Entry: "owl"}); err != nil {
		t.Fatal(err)
	}
	says("with two pets", "The pet each /pet names", status.Plain, "2 pets, 1 downloaded")
	set(t, s, widgetsconfig.PetName, "owl")
	says("with a pet set", "Night Owl", status.Good, "2 pets, 1 downloaded")
	set(t, s, widgetsconfig.PetName, "ghost")
	says("with a pet set that is not installed", "ghost is not installed", status.Warn, "2 pets, 1 downloaded")
	if err := os.MkdirAll(filepath.Join(s.store.Dir(), store.Mine, "wolf"), 0o700); err != nil {
		t.Fatal(err)
	}
	set(t, s, widgetsconfig.PetName, "wolf")
	says("with a pet set that cannot be loaded", "wolf can't be loaded", status.Warn, "2 pets, 1 downloaded")
	if _, ok := under(reported(t, s, status.Full).Rows, "Hatches"); ok {
		t.Error("the full status with no hatch has a Hatches row")
	}
	look(t, s, "0123456789abcdef", hatchery.Stopped)
	look(t, s, "fedcba9876543210", hatchery.Kept)
	full := reported(t, s, status.Full)
	pets, _ := under(full.Rows, "Installed pets")
	if wolf, ok := under(pets.Rows, "wolf"); !ok || wolf.Mark != status.Warn || len(wolf.Notes) != 1 {
		t.Errorf("the pets that cannot be loaded = %+v, want wolf with the reason", pets.Rows)
	}
	if folder, _ := under(full.Rows, "Folder"); folder.Value != s.store.Dir() {
		t.Errorf("the folder = %q, want %q", folder.Value, s.store.Dir())
	}
	if index, _ := under(full.Rows, "Index"); index.Value != store.IndexOf(s.config) {
		t.Errorf("the index = %q, want %q", index.Value, store.IndexOf(s.config))
	}
	hatches, _ := under(full.Rows, "Hatches")
	if hatches.Value != "1 not finished" || len(hatches.Rows) != 1 || hatches.Rows[0].Label != "Fox" ||
		hatches.Rows[0].Value != "stopped, 0 images drawn" || hatches.Rows[0].Mark != status.Warn {
		t.Errorf("the hatches = %+v, want only the stopped hatch", hatches)
	}
}

// TestPetsAreMeasuredByOrigin verifies that the installed pets are counted by origin: the user's own, hatched and downloaded. Each origin
// is there at zero too, and every metric made from an event matches one the plugin declares.
func TestPetsAreMeasuredByOrigin(t *testing.T) {
	s, _ := catalogued(t)
	registry := &monitoring.Registry{}
	widgetsmonitoring.Register(registry, s.store)
	metrics := registry.Metrics()
	at := slices.IndexFunc(metrics, func(metric monitoring.Metric) bool { return metric.Name == "icebath.widgets.pet.installed" })
	if at < 0 || metrics[at].Read == nil {
		t.Fatalf("the metrics = %v, want the installed pets among them", metrics)
	}
	counts := func(own, hatched, downloaded float64) {
		t.Helper()
		got := map[string]float64{}
		for _, point := range metrics[at].Read(t.Context()) {
			got[point.Labels["origin"]] = point.Value
		}
		if len(got) != 3 || got["own"] != own || got["hatched"] != hatched || got["downloaded"] != downloaded {
			t.Errorf("the installed pets = %v, want %v own, %v hatched and %v downloaded", got, own, hatched, downloaded)
		}
	}
	counts(0, 0, 0)
	installs(t, s, "fox.png")
	installs(t, s, "wolf.png")
	if _, err := s.Install(t.Context(), &petv1.InstallRequest{Entry: "owl"}); err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef"
	look(t, s, id, hatchery.Ready)
	if err := os.WriteFile(filepath.Join(s.store.Hatching(), id, "sheet.webp"), sheetOfTwo(t, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Keep(t.Context(), &petv1.KeepRequest{Id: id, Title: "Lynx"}); err != nil {
		t.Fatal(err)
	}
	counts(2, 1, 1)
	happenings := registry.Happenings()
	for _, metric := range metrics {
		if metric.From != "" && !slices.ContainsFunc(happenings, func(h monitoring.Happening) bool { return h.Name == metric.From }) {
			t.Errorf("the metric %s is made from the event %s, which the plugin does not declare", metric.Name, metric.From)
		}
	}
}
