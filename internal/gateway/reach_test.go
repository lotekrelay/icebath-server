package gateway

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/config"
)

// Verify host lookup methods used by plugin tools: Connection, Where, Who, and Lets.
func TestWhatToolsAskTheHost(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	got, err := g.Connection("default", "TestApp")
	if err != nil || got != Connection(conn) {
		t.Fatalf("Connection = %v, %v", got, err)
	}
	if _, err := g.Connection("default", "nowhere"); err == nil || err.Error() != "There is no chat app named nowhere." {
		t.Errorf("unknown app error = %v", err)
	}

	message := wrote(Chat{ID: "c1", Kind: Direct}, "u1", "hello")
	session := talk(t, g, link, message)
	app, chat, found := g.Where("default", session)
	if !found || app != "testapp" || chat.ID != "c1" || chat.Kind != Direct {
		t.Errorf("Where = %s %+v, %v", app, chat, found)
	}
	if who, found := g.Who("default", session); !found || who.ID != "u1" || who.Name != "Person u1" {
		t.Errorf("Who = %+v, %v", who, found)
	}
	if _, _, found := g.Where("default", "no such session"); found {
		t.Error("Where reported found for unknown session")
	}
	if _, found := g.Who("default", ""); found {
		t.Error("Who reported found for empty session")
	}

	// Only allowed users can be reached proactively by tools.
	if g.Lets("default", "testapp", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) {
		t.Error("Lets allowed unauthorized user")
	}
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.AllowFrom), []string{"u7"}); err != nil {
		t.Fatal(err)
	}
	if !g.Lets("default", "testapp", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) || g.Lets("default", "testapp", Chat{ID: "u8", Kind: Direct}, Person{ID: "u8"}) {
		t.Error("Lets did not match allowlist")
	}
	if g.Lets("default", "nowhere", Chat{ID: "u7", Kind: Direct}, Person{ID: "u7"}) {
		t.Error("Lets allowed user on unknown app")
	}

	// Disconnected links report the platform title in the error.
	link.mu.Lock()
	link.conn = nil
	link.mu.Unlock()
	if _, err := g.Connection("default", "testapp"); err == nil || !strings.Contains(err.Error(), "Test App is currently disconnected") {
		t.Errorf("disconnected Connection error = %v", err)
	}
}

// TestMaterialIsMadeFromCheckedOptions verifies that a chat app's setup material is built from the values given for its options with
// defaults filled in, that a value or an option that does not fit is refused before anything is built, that an unknown app and an app
// without material get a different fault, and that only a save writes files, under the app's own names.
func TestMaterialIsMadeFromCheckedOptions(t *testing.T) {
	g, _, _, _, cfg := routed(t)
	var asked []MaterialAsk
	files := []MaterialFile{{Name: "testapp-manifest.json", Type: "application/json", Data: []byte("{}")}}
	g.Register(Platform{Name: "plainapp", Title: "Plain App"})
	g.Register(Platform{Name: "fixedapp", Title: "Fixed App"})
	g.Register(Preparation{App: "fixedapp", Build: func(context.Context, *config.Config, MaterialAsk) (Material, error) {
		return Material{Steps: []string{"Open the console."}}, nil
	}})
	g.Register(Preparation{App: "testapp",
		Options: func(*config.Config) []MaterialOption {
			return []MaterialOption{{Key: "name", Title: "Bot name", Default: "icebath", Least: 3, Most: 8},
				{Key: "mode", Title: "Mode", Default: "quiet", Choices: []MaterialChoice{{Value: "quiet"}, {Value: "loud"}}}, PublicOption()}
		},
		Build: func(_ context.Context, _ *config.Config, ask MaterialAsk) (Material, error) {
			asked = append(asked, ask)
			return Material{Files: slices.Clone(files), Steps: []string{"First.", "  ", "Second."}}, nil
		}})
	if !g.HasMaterial(cfg, "testapp") || !g.HasMaterial(cfg, "fixedapp") || g.HasMaterial(cfg, "plainapp") {
		t.Error("HasMaterial does not tell the apps with material from the one without")
	}

	made, err := g.Material(t.Context(), cfg, " TestApp ", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]string{"name": "icebath", "mode": "quiet", PublicAddress: ""}
	if made.Platform.Name != "testapp" || !maps.Equal(made.Values, defaults) || len(made.Options) != 3 ||
		!slices.Equal(made.Steps, []string{"First.", "Second."}) || len(made.Files) != 1 || made.Files[0].Path != "" {
		t.Errorf("Material = %+v, want the defaults, the steps that say something and an unsaved file", made)
	}
	if len(asked) != 1 || asked[0].App != "testapp" || asked[0].Host != g || asked[0].Folder != "" || asked[0].Place("x") != "" {
		t.Errorf("Prepare was asked %+v, want one request from this gateway without a folder", asked)
	}
	saved := filepath.Join(cfg.ProfileDir("default"), "testapp-manifest.json")
	if _, err := os.Stat(saved); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Material without save left %s: %v", saved, err)
	}
	made, err = g.Material(t.Context(), cfg, "testapp", map[string]string{"name": " Ann ", "mode": "LOUD", PublicAddress: "https://b.example"},
		true)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"name": "Ann", "mode": "loud", PublicAddress: "https://b.example"}; !maps.Equal(made.Values, want) {
		t.Errorf("values = %v, want %v", made.Values, want)
	}
	if data, err := os.ReadFile(saved); err != nil || string(data) != "{}" || made.Files[0].Path != saved || asked[1].Place("x") !=
		filepath.Join(cfg.ProfileDir("default"), "x") {
		t.Errorf("saved %q, %v at %q, want the file in the profile folder", data, err, made.Files[0].Path)
	}

	built := len(asked)
	for _, c := range []struct {
		app    string
		values map[string]string
		save   bool
		fault  MaterialFault
		want   string
	}{
		{"nowhere", nil, false, MaterialUnknown, "No chat app named nowhere exists."},
		{"plainapp", nil, false, MaterialUnknown, "Plain App needs nothing from icebath to create its bot."},
		{"testapp", map[string]string{"name": "Al"}, false, MaterialUnfit, "Bot name must be at least 3 characters, and this one has 2."},
		{"testapp", map[string]string{"name": "Alexander"}, false, MaterialUnfit, "Bot name can be at most 8 characters, and this one has 9."},
		{"testapp", map[string]string{"mode": "shy"}, false, MaterialUnfit, "Mode cannot be shy. Use quiet or loud."},
		{"testapp", map[string]string{PublicAddress: "http://b.example"}, false, MaterialUnfit, "Public address must start with https://."},
		{"testapp", map[string]string{"color": "red"}, false, MaterialUnfit, "Test App setup has no option color. It takes name, mode and"},
		{"fixedapp", map[string]string{"color": "red"}, false, MaterialUnfit, "Fixed App setup has no options."},
		{"fixedapp", nil, true, MaterialUnready, "Fixed App has no setup files to save."},
	} {
		_, err := g.Material(t.Context(), cfg, c.app, c.values, c.save)
		var refused *MaterialError
		if !errors.As(err, &refused) || refused.Fault != c.fault || !strings.Contains(refused.Why, c.want) {
			t.Errorf("Material(%s, %v) = %v, want it refused with %q", c.app, c.values, err, c.want)
		}
	}
	if len(asked) != built {
		t.Errorf("a refused request was built %d times", len(asked)-built)
	}
	for _, name := range []string{"config.yaml", "testapp-/../config.yaml", "testapp-a:b"} {
		files[0].Name = name
		if _, err := g.Material(t.Context(), cfg, "testapp", nil, true); err == nil || !strings.Contains(err.Error(), "must start with testapp") {
			t.Errorf("Material that names a file %s = %v, want it refused", name, err)
		}
	}
}

// TestCallbackSaysWhereAVendorReachesTheApp verifies the address setup material gives for a chat app's webhooks: the app's own listener,
// the shared one or the HTTP API, behind the public address that was given. Once the connection takes requests, it is the address where it
// does that.
func TestCallbackSaysWhereAVendorReachesTheApp(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	ask := MaterialAsk{App: "testapp", Host: g}
	const public = "https://bot.example.com"
	check := func(name string, hook Hook, want Callback, forward string) {
		t.Helper()
		got := ask.Callback(cfg, hook)
		if got != want {
			t.Errorf("%s: Callback = %+v, want %+v", name, got, want)
		}
		if said := got.Forward(); said != forward && (forward == "" || !strings.HasPrefix(said, forward)) {
			t.Errorf("%s: Forward = %q, want %q", name, said, forward)
		}
	}
	api := "/p/default/api/platforms/testapp/events"
	check("HTTP API", Hook{Path: "hook"}, Callback{Path: api}, "Make the icebath server reachable at a public HTTPS address")
	check("HTTP API behind an address", Hook{Path: "hook", Public: public + "/"}, Callback{Path: api, Address: public + api}, "")
	own := "http://127.0.0.1:8080/hook"
	check("own listener", Hook{Path: "hook", Listen: "127.0.0.1:8080"}, Callback{Path: "/hook", Local: own},
		"Forward a public HTTPS address to "+own)
	check("own listener behind an address", Hook{Path: "/hook", Listen: "127.0.0.1:8080", Public: public},
		Callback{Path: "/hook", Local: own, Address: public + "/hook"}, "Forward requests for "+public+"/hook to "+own)
	check("own listener behind its whole address", Hook{Path: "/hook", Listen: "127.0.0.1:8080", Public: public + "/hook"},
		Callback{Path: "/hook", Local: own, Address: public + "/hook"}, "Forward requests for "+public+"/hook to "+own)
	check("shared listener that does not run", Hook{Path: "/hook", Shared: true}, Callback{Path: "/p/default/hook"},
		"Make the icebath server reachable at a public HTTPS address")
	g.ingress.mu.Lock()
	g.ingress.base = func() string { return "http://127.0.0.1:9000/" }
	g.ingress.mu.Unlock()
	check("shared listener", Hook{Path: "/hook", Shared: true}, Callback{Path: "/p/default/hook", Local: "http://127.0.0.1:9000/p/default/hook"},
		"Forward a public HTTPS address to http://127.0.0.1:9000/p/default/hook")
	link.Served(public + "/taken")
	check("connected app", Hook{Path: "/hook", Listen: "127.0.0.1:8080"}, Callback{Path: "/taken", Address: public + "/taken"}, "")
	if named := (Callback{Path: "/hook"}).Named(); named != "your public HTTPS address followed by /hook" {
		t.Errorf("Named without an address = %q, want how to put it together", named)
	}
	if named := (Callback{Path: "/hook", Address: public + "/hook"}).Named(); named != public+"/hook" {
		t.Errorf("Named = %q, want the address", named)
	}
}
