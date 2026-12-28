package gateway

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	discordconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/discord/config"
	discordpackages "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/discord/packages"
)

// offline creates a test bot with pre-populated guild, channel, and DM state without dialing Discord.
func offline(t *testing.T, values map[string]any) (*bot, *gatewaytest.Heard) {
	t.Helper()
	return offlineWith(t, discordconfig.Register, values)
}

// offlineWith creates a test bot like offline whose profile registers its settings through register.
func offlineWith(t *testing.T, register func(cfg *config.Config), values map[string]any) (*bot, *gatewaytest.Heard) {
	t.Helper()
	settings := map[string]any{discordconfig.Token: "TOKEN"}
	for key, value := range values {
		settings[key] = value
	}
	cfg := gatewaytest.Config(t, register, settings)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil, nil, nil) })
	if !platform.Ready(cfg) {
		t.Fatal("profile with token should be ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	session, err := discordgo.New("Bot TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	session.State.User = &discordgo.User{ID: "1", Username: "icebot", Bot: true}
	guild := &discordgo.Guild{ID: "g", Channels: []*discordgo.Channel{
		{ID: "c", GuildID: "g", Name: "general", Type: discordgo.ChannelTypeGuildText},
		{ID: "t", GuildID: "g", Name: "a thread", Type: discordgo.ChannelTypeGuildPublicThread, ParentID: "c"},
	}, Members: []*discordgo.Member{{GuildID: "g", User: session.State.User, Roles: []string{"botrole"}}}}
	if err := session.State.GuildAdd(guild); err != nil {
		t.Fatal(err)
	}
	if err := session.State.ChannelAdd(&discordgo.Channel{ID: "d", Type: discordgo.ChannelTypeDM}); err != nil {
		t.Fatal(err)
	}
	return &bot{link: link, session: session, roles: map[string]held{}, presses: map[string]*discordgo.Interaction{}}, heard
}

func TestArrived(t *testing.T) {
	b, heard := offline(t, nil)
	ada := &discordgo.User{ID: "7", Username: "ada", GlobalName: "Ada"}
	b.arrived(&discordgo.Message{ID: "m1", ChannelID: "t", GuildID: "g", Author: ada, Content: "<@1> hello <@9> and <@&5>",
		Member:   &discordgo.Member{Roles: []string{"r1"}, Nick: "Countess"},
		Mentions: []*discordgo.User{session(b).State.User, {ID: "9", Username: "bob"}},
		Attachments: []*discordgo.MessageAttachment{{URL: "https://cdn/x.png", Filename: "x.png", ContentType: "image/png", Size: 12},
			{URL: "https://cdn/v", Filename: "voice-message", ContentType: "audio/ogg", Size: 5, DurationSecs: 2}},
		Flags: discordgo.MessageFlagsIsVoiceMessage}, false)
	got := heard.Next(t)
	if got.Chat.ID != "c" || got.Chat.Thread != "t" || got.Chat.Kind != gateway.Channel || got.Chat.Scope != "g" || got.Chat.Title != "#general" {
		t.Errorf("unexpected thread chat: %+v", got.Chat)
	}
	if got.Text != "hello @bob and <@&5>" || !got.Mentioned || got.Others {
		t.Errorf("unexpected text/mention state: text=%q, mentioned=%v, others=%v", got.Text, got.Mentioned, got.Others)
	}
	if got.From.Name != "Countess" || got.From.Aliases[0] != "ada" || len(got.From.Roles) != 1 || got.From.Roles[0] != "r1" {
		t.Errorf("unexpected sender: %+v", got.From)
	}
	if len(got.Files) != 2 || got.Files[0].Kind != gateway.Image || got.Files[1].Kind != gateway.Voice || got.Files[1].Seconds != 2 {
		t.Errorf("unexpected attachments: %+v", got.Files)
	}

	// Managed bot role mentions trigger Mentioned, own messages and system join notices are ignored, and DMs always count as mentioned.
	b.arrived(&discordgo.Message{ID: "m2", ChannelID: "c", GuildID: "g", Author: ada, Content: "<@&botrole> ping", MentionRoles: []string{"botrole"}}, false)
	if got := heard.Next(t); !got.Mentioned || got.Chat.Thread != "" || got.Chat.ID != "c" {
		t.Errorf("unexpected role mention result: %+v", got)
	}
	b.arrived(&discordgo.Message{ID: "m3", ChannelID: "c", GuildID: "g", Author: session(b).State.User, Content: "mine"}, false)
	b.arrived(&discordgo.Message{ID: "m4", ChannelID: "c", GuildID: "g", Author: ada, Type: discordgo.MessageTypeGuildMemberJoin}, false)
	b.arrived(&discordgo.Message{ID: "m5", ChannelID: "d", Author: ada, Content: "hi", ReferencedMessage: &discordgo.Message{ID: "m0",
		Author: session(b).State.User, Content: "earlier"}}, false)
	direct := heard.Next(t)
	if direct.ID != "m5" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned || direct.Reply == nil || !direct.Reply.Own {
		t.Errorf("unexpected direct message: %+v", direct)
	}
}

func session(b *bot) *discordgo.Session { return b.session }

// TestChangedAndDeleted verifies that edited and deleted messages map to Edited and Withdrawn flags.
func TestChangedAndDeleted(t *testing.T) {
	b, heard := offline(t, nil)
	ada := &discordgo.User{ID: "7", Username: "ada"}
	b.arrived(&discordgo.Message{ID: "m1", ChannelID: "d", Author: ada, Content: "hello again"}, true)
	if got := heard.Next(t); got.ID != "m1" || !got.Edited || got.Text != "hello again" || got.Chat.ID != "d" {
		t.Errorf("unexpected edited message: %+v", got)
	}
	b.deleted("t", "g", "m2")
	if got := heard.Next(t); got.ID != "m2" || !got.Withdrawn || got.Chat.ID != "c" || got.Chat.Thread != "t" || got.Text != "" {
		t.Errorf("unexpected deleted message: %+v", got)
	}
	b.deleted("", "g", "m3")
	b.deleted("c", "g", "")
	select {
	case stray := <-heard.Messages:
		t.Errorf("unexpected deletion event with missing chat or ID: %+v", stray)
	default:
	}
}

func TestAttachmentLimit(t *testing.T) {
	b, heard := offline(t, map[string]any{discordconfig.MaxAttachment: 10})
	b.arrived(&discordgo.Message{ID: "m", ChannelID: "d", Author: &discordgo.User{ID: "7", Username: "ada"},
		Attachments: []*discordgo.MessageAttachment{{URL: "https://cdn/big.zip", Filename: "big.zip", Size: 11}}}, false)
	if got := heard.Next(t); len(got.Files) != 0 || got.Text == "" {
		t.Errorf("unexpected result for oversized attachment: %+v", got)
	}
}

func TestComponents(t *testing.T) {
	rows := components([][]gateway.Button{{{Label: "Yes", Data: "y"}, {Label: "Docs", URL: "https://example.com"}}})
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"components":[{"label":"Yes","style":2,"disabled":false,"custom_id":"y","type":2},` +
		`{"label":"Docs","style":5,"disabled":false,"url":"https://example.com","type":2}],"type":1}]`
	if string(data) != want {
		t.Errorf("got %s, want %s", data, want)
	}
	if components(nil) != nil {
		t.Error("expected nil components for empty input")
	}
	if got := target(gateway.Chat{ID: "c", Thread: "t"}); got != "t" {
		t.Errorf("target for thread = %q, want t", got)
	}
}

// TestCommandShapedMatchesDiscordNames verifies commandShaped accepts exactly the names ^[-_\p{L}\p{N}]{1,32}$ accepts.
func TestCommandShapedMatchesDiscordNames(t *testing.T) {
	shape := regexp.MustCompile(`^[-_\p{L}\p{N}]{1,32}$`)
	for name, want := range map[string]bool{
		"ask":                   true,
		"Ask":                   true,
		"x1_-":                  true,
		"café":                  true,
		"日本":                    true,
		"٣":                     true,
		"ǅ":                     true,
		strings.Repeat("a", 32): true,
		strings.Repeat("é", 32): true,
		"":                      false,
		"bad name":              false,
		"a.b":                   false,
		"e\u0301":               false,
		"🙂":                     false,
		"a\n":                   false,
		"\xff":                  false,
		strings.Repeat("a", 33): false,
		strings.Repeat("é", 33): false,
	} {
		if got := commandShaped(name); got != want || got != shape.MatchString(name) {
			t.Errorf("commandShaped(%q) = %t, want %t (pattern %t)", name, got, want, shape.MatchString(name))
		}
	}
}

// TestLinksMarksAndRefusals verifies channel links, channel marks, refusal codes, upload limits by boost tier, and offline notices.
func TestLinksMarksAndRefusals(t *testing.T) {
	b, _ := offline(t, nil)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil, nil, nil) })
	for address, want := range map[string]gateway.Chat{
		"https://discord.com/channels/123/456":             {ID: "456", Scope: "123"},
		"https://ptb.discordapp.com/channels/@me/456/789/": {ID: "456"},
		"456:789": {ID: "456", Thread: "789"},
	} {
		if got := platform.Address(address); got != want {
			t.Errorf("Address(%q) = %+v, want %+v", address, got, want)
		}
	}

	if err := session(b).State.ChannelAdd(&discordgo.Channel{ID: "42", GuildID: "g", Name: "news", Type: discordgo.ChannelTypeGuildText}); err != nil {
		t.Fatal(err)
	}
	if got := b.written(&discordgo.Message{GuildID: "g", Content: "see <#42> and <#43>"}); got != "see #news and <#43>" {
		t.Errorf("written channel marks = %q, want %q", got, "see #news and <#43>")
	}

	refusal := func(code int) error {
		return &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: code, Message: "refused"}}
	}
	for _, c := range []struct {
		place       gateway.Chat
		files       bool
		code        int
		refused     bool
		gone        bool
		description string
	}{
		{gateway.Chat{ID: "c"}, false, 10003, true, true, "unknown channel"},
		{gateway.Chat{ID: "c"}, false, 50013, true, true, "missing permissions without files"},
		{gateway.Chat{ID: "c"}, true, 50013, true, false, "missing permissions with files"},
		{gateway.Chat{ID: "c", Thread: "t"}, false, 10003, true, false, "unknown channel inside a thread"},
		{gateway.Chat{ID: "c"}, false, 50035, true, false, "invalid form body"},
		{gateway.Chat{ID: "c"}, false, 30001, false, false, "too many guilds"},
	} {
		refused, ok := errors.AsType[*gateway.Refusal](settledIn(c.place, c.files, refusal(c.code)))
		if ok != c.refused || ok && refused.Gone != c.gone {
			t.Errorf("settledIn for %s = refused %t, gone %t, want refused %t, gone %t", c.description, ok, ok && refused.Gone, c.refused, c.gone)
		}
	}

	guild, err := session(b).State.Guild("g")
	if err != nil {
		t.Fatal(err)
	}
	for tier, want := range map[discordgo.PremiumTier]int64{discordgo.PremiumTierNone: 10 << 20, discordgo.PremiumTier1: 10 << 20,
		discordgo.PremiumTier2: 50 << 20, discordgo.PremiumTier3: 100 << 20, 7: 10 << 20} {
		guild.PremiumTier = tier
		if got := b.uploadLimit(gateway.Chat{ID: "c", Scope: "g"}); got != want {
			t.Errorf("uploadLimit at tier %d = %d, want %d", tier, got, want)
		}
	}
	if got := b.uploadLimit(gateway.Chat{ID: "d"}); got != 10<<20 {
		t.Errorf("uploadLimit outside a server = %d, want %d", got, 10<<20)
	}

	for text, want := range map[string]bool{"icebath is down": true, "the gateway appears to be offline": true,
		"agent is currently not running": true, "the agent is ready": false, "breakdown is down": false} {
		if got := downNotice().MatchString(text); got != want {
			t.Errorf("downNotice().MatchString(%q) = %t, want %t", text, got, want)
		}
	}
}

// TestDiscordMaterial verifies the Discord bot's setup material. The invite link has the application the token belongs to. The menu has at
// most 100 commands with names Discord takes, and gives the reason for every command it leaves out. A profile without a menu does not list
// any commands. Only the bot's public ID is shown from the token.
func TestDiscordMaterial(t *testing.T) {
	const id = "123456789012345678"
	secret := "hidden." + strings.Repeat("Z", 38)
	setup := gatewaytest.Material(t, func(registry *gateway.Registry) { Register(registry, nil, nil, nil, nil) }, discordconfig.Register,
		map[string]any{discordconfig.Token: base64.RawURLEncoding.EncodeToString([]byte(id)) + "." + secret},
		append(gatewaytest.Commands("no spaces", strings.Repeat("long", 10)), gatewaytest.Numbered(110)...)...)
	made := setup.Made("discord", nil)
	if len(made.Files) > 0 || made.Values[optionApplication] != id || !gatewaytest.Said(made, "client_id="+id+"&") {
		t.Errorf("material = %+v, want an invite link for the bot's application without a file", made)
	}
	named := regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	if len(made.Commands) != mostCommands {
		t.Errorf("the menu has %d commands, want 100", len(made.Commands))
	}
	for _, command := range made.Commands {
		if !named.MatchString(command.Name) || command.About == "" || len(command.About) > commandHelp {
			t.Errorf("command %+v does not fit in Discord's limits", command)
		}
	}
	for name, left := range map[string]bool{"no spaces": true, strings.Repeat("long", 10): false, "cmd001": false, "cmd110": true} {
		if why := gatewaytest.LeftOut(made, name); (why != "") != left || left && !strings.Contains(why, "at most 100 commands") {
			t.Errorf("%s is left out because %q, want it left out %t", name, why, left)
		}
	}
	gatewaytest.Secretless(t, made, secret)
	if made := setup.Made("discord", map[string]string{optionApplication: "42"}); !gatewaytest.Said(made, "client_id=42&") {
		t.Errorf("steps = %q, want the invite link for the given application", made.Steps)
	}

	setup.Set(discordconfig.CommandSync, discordconfig.SyncOff)
	if made := setup.Made("discord", nil); len(made.Commands)+len(made.LeftOut) > 0 || !gatewaytest.Said(made, "Command sync in /settings discord is off") {
		t.Errorf("material with command sync off = %+v, want the reason without any commands", made)
	}
	setup.Set(discordconfig.Token, "")
	if made := setup.Made("discord", nil); !gatewaytest.Said(made, "in place of APPLICATION_ID") {
		t.Errorf("steps without a token = %q, want how to complete the invite link", made.Steps)
	}
}

// directory answers the requests a session makes with a status and a JSON body.
type directory func(path string, query url.Values) (int, string)

func (d directory) RoundTrip(request *http.Request) (*http.Response, error) {
	status, body := d(strings.TrimPrefix(request.URL.Path, "/api/v9"), request.URL.Query())
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

// TestDiscordMentionee verifies that a member of the server is found by user ID, by a mention in Discord's notation, by username and by
// server name, and by display name on any member list page, that a role, a stranger's ID and a name two members share find nobody, that a
// bot which may not read the member list still finds by username, and that a direct chat has the people in it.
func TestDiscordMentionee(t *testing.T) {
	const ada = `{"nick":"Countess","roles":["r1"],"user":{"id":"7","username":"ada","global_name":"Ada L"}}`
	crowd := make([]string, searched)
	for i := range crowd {
		id := strconv.Itoa(1000 + i)
		crowd[i] = `{"user":{"id":"` + id + `","username":"member` + id + `"}}`
	}
	listed := true
	b, _ := offline(t, nil)
	b.session.Client = &http.Client{Transport: directory(func(path string, query url.Values) (int, string) {
		switch path {
		case "/guilds/g/members/7":
			return http.StatusOK, ada
		case "/guilds/g/members/50":
			return http.StatusForbidden, `{"code":50001,"message":"Missing Access"}`
		case "/guilds/g/members/search":
			switch strings.ToLower(query.Get("query")) {
			case "ada", "countess":
				return http.StatusOK, "[" + ada + "]"
			case "sam":
				return http.StatusOK, `[{"nick":"Sam","user":{"id":"8","username":"sam_one"}},{"nick":"Sam","user":{"id":"9","username":"sam_two"}}]`
			}
			return http.StatusOK, "[]"
		case "/guilds/g/members":
			switch {
			case !listed:
				return http.StatusForbidden, `{"code":50001,"message":"Missing Access"}`
			case query.Get("after") == "":
				return http.StatusOK, "[" + strings.Join(crowd, ",") + "]"
			case query.Get("after") == "1999":
				return http.StatusOK, `[{"user":{"id":"2000","username":"gh","global_name":"Grace"}}]`
			}
			return http.StatusOK, "[]"
		case "/channels/gone":
			return http.StatusNotFound, `{"code":10003,"message":"Unknown Channel"}`
		}
		return http.StatusNotFound, `{"code":10007,"message":"Unknown Member"}`
	})}
	server, thread := gateway.Chat{ID: "c", Kind: gateway.Channel, Scope: "g"}, gateway.Chat{ID: "c", Kind: gateway.Channel, Thread: "t"}
	finds := func(place gateway.Chat, who, id, name string) {
		t.Helper()
		if person, err := b.Mentionee(t.Context(), place, who); err != nil || person.ID != id || person.Name != name {
			t.Errorf("Mentionee(%q) in %s = %+v, %v, want %q called %q", who, place.ID, person, err, id, name)
		}
	}
	for _, who := range []string{"7", "<@7>", " <@!7> ", "@ada", "countess"} {
		finds(server, who, "7", "Countess")
		finds(thread, who, "7", "Countess")
	}
	finds(server, "Grace", "2000", "Grace")
	finds(server, "404", "", "")
	finds(server, "<@&5>", "", "")
	finds(server, "Sam", "", "")
	finds(server, "@sam_two", "", "")
	for place, who := range map[gateway.Chat]string{server: "50", {ID: "gone"}: "ada"} {
		person, err := b.Mentionee(t.Context(), place, who)
		if _, refused := errors.AsType[*gateway.Refusal](err); !refused || person.ID != "" {
			t.Errorf("Mentionee(%q) in %s = %+v, %v, want Discord's refusal", who, place.ID, person, err)
		}
	}
	listed = false
	finds(server, "@ada", "7", "Countess")
	finds(server, "Grace", "", "")

	if err := session(b).State.ChannelAdd(&discordgo.Channel{ID: "dm", Type: discordgo.ChannelTypeDM,
		Recipients: []*discordgo.User{{ID: "7", Username: "ada", GlobalName: "Ada L"}}}); err != nil {
		t.Fatal(err)
	}
	direct := gateway.Chat{ID: "dm", Kind: gateway.Direct}
	for _, who := range []string{"<@7>", "7", "ada", "ada l"} {
		finds(direct, who, "7", "Ada L")
	}
	finds(direct, "Grace", "", "")
}

// TestLibdaveIsDeclaredForEveryComputer verifies that the library for Discord voice calls comes from the release of its pinned version with
// a digest and a size on every system Discord builds it for, that the others say why there is none, that no update moves it off the version
// icebath knows, and that the installed library stays where the archive has it and becomes executable.
func TestLibdaveIsDeclaredForEveryComputer(t *testing.T) {
	var host *packages.Packages
	gatewaytest.Config(t, func(cfg *config.Config) {
		discordconfig.Register(cfg)
		host = packages.New(cfg)
	}, nil)
	discordpackages.Register(&host.Registry)
	p, err := host.Package(discordpackages.Libdave)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Optional || !p.OffPath || p.Internal || p.Section != discordconfig.Key || p.Latest != nil || p.Pin.Version == "" {
		t.Errorf("libdave = %+v, want an optional pinned library off PATH without newer versions", p)
	}
	digest := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, target := range append(slices.Clone(packages.Targets), packages.AndroidTargets...) {
		built, why := p.Pin.For(target), p.Missing(target)
		if packages.OnAndroid(target) {
			if len(built) > 0 || why != "Discord does not publish libdave for Android" {
				t.Errorf("libdave for %s is %v and missing because %q, want it missing on Android", target, built, why)
			}
			continue
		}
		if why != "" {
			if target != "win32-arm64" || len(built) > 0 {
				t.Errorf("libdave for %s is %v and missing because %q", target, built, why)
			}
			continue
		}
		if len(built) != 1 || !strings.HasPrefix(built[0].URL, "https://github.com/discord/libdave/releases/download/v"+p.Pin.Version+"/") ||
			!digest.MatchString(built[0].SHA256) || built[0].Size <= 0 {
			t.Errorf("libdave for %s is pinned to %+v, want one archive of version %s with its digest and size", target, built, p.Pin.Version)
		}
	}

	dir := t.TempDir()
	library := filepath.Join(dir, "lib", "libdave.so")
	if err := os.MkdirAll(filepath.Dir(library), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(library, []byte("library"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Stage(&packages.Build{Dir: dir, Target: "linux-x64"}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(library); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Errorf("installed library = %v, %v, want it kept in lib and executable", info, err)
	}
}
