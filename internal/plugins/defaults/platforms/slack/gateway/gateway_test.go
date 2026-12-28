package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/gatewaytest"
	slackconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/logx"
)

// fake is a mock Slack API server that records form values submitted to each endpoint.
type fake struct {
	mu    sync.Mutex
	calls map[string][]url.Values
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	r.ParseForm()
	f.mu.Lock()
	f.calls[method] = append(f.calls[method], r.Form)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "users.info":
		if r.Form.Get("user") == "UBOT2" {
			io.WriteString(w, `{"ok":true,"user":{"id":"UBOT2","name":"otherbot","is_bot":true,"profile":{"display_name":"Other"}}}`)
			return
		}
		io.WriteString(w, `{"ok":true,"user":{"id":"UADA","name":"ada","real_name":"Ada L","profile":{"display_name":"Ada","email":"ada@example.com"}}}`)
	case "conversations.info":
		if strings.HasPrefix(r.Form.Get("channel"), "D") {
			io.WriteString(w, `{"ok":true,"channel":{"id":"D1","is_im":true}}`)
			return
		}
		io.WriteString(w, `{"ok":true,"channel":{"id":"C1","name":"general","is_channel":true}}`)
	case "chat.postMessage":
		if r.Form.Get("channel") == "CGONE" {
			io.WriteString(w, `{"ok":false,"error":"channel_not_found"}`)
			return
		}
		io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000200"}`)
	default:
		io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000200"}`)
	}
}

func (f *fake) of(method string) []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

func offline(t *testing.T) (*app, *fake, *gatewaytest.Heard) {
	t.Helper()
	api := &fake{calls: map[string][]url.Values{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	cfg := gatewaytest.Config(t, slackconfig.Register, map[string]any{slackconfig.BotToken: "xoxb-1", slackconfig.AppToken: "xapp-1"})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	if !platform.Ready(cfg) {
		t.Fatal("profile with both tokens should be ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	return &app{link: link, api: slack.New("xoxb-1", slack.OptionAPIURL(server.URL+"/")), token: "xoxb-1", user: "UBOT", bot: "BBOT",
		team: "T1", name: "icebath", people: map[string]known[gateway.Person]{}, channels: map[string]known[gateway.Chat]{},
		answers: map[string]string{}}, api, heard
}

func event(fields map[string]any) json.RawMessage {
	data, _ := json.Marshal(map[string]any{"team_id": "T1", "event": fields})
	return data
}

func TestEvent(t *testing.T) {
	a, _, heard := offline(t)
	a.event(event(map[string]any{"type": "message", "user": "UADA", "channel": "C1", "channel_type": "channel", "ts": "1700000000.000100",
		"thread_ts": "1699999999.000100", "text": "<@UBOT> see <https://example.com|the docs> &amp; ask <@UBOT2> in <#C2|random>",
		"files": []map[string]any{{"name": "a.png", "mimetype": "image/png", "size": 9, "url_private_download": "https://files/a.png"}}}))
	got := heard.Next(t)
	if got.ID != "1700000000.000100" || got.Chat.ID != "C1" || got.Chat.Kind != gateway.Channel || got.Chat.Thread != "1699999999.000100" ||
		got.Chat.Title != "#general" || got.Chat.Scope != "T1" {
		t.Errorf("message chat = %+v, id = %s", got.Chat, got.ID)
	}
	if got.Text != "see the docs (https://example.com) & ask @Other in #random" || !got.Mentioned || got.Others {
		t.Errorf("text = %q, mentioned = %v, others = %v", got.Text, got.Mentioned, got.Others)
	}
	if got.From.Name != "Ada" || len(got.From.Aliases) != 2 || got.From.Aliases[1] != "ada@example.com" {
		t.Errorf("sender = %+v", got.From)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].ID != "https://files/a.png" {
		t.Errorf("files = %+v", got.Files)
	}

	// Ignore self messages and incomplete edits; DMs do not require a mention.
	a.event(event(map[string]any{"type": "message", "user": "UBOT", "channel": "C1", "ts": "1.1", "text": "mine"}))
	a.event(event(map[string]any{"type": "message", "bot_id": "BBOT", "channel": "C1", "ts": "1.2", "text": "mine too"}))
	a.event(event(map[string]any{"type": "message", "subtype": "message_changed", "user": "UADA", "channel": "C1", "ts": "1.3", "text": "edit"}))
	a.event(event(map[string]any{"type": "message", "user": "UADA", "channel": "D1", "channel_type": "im", "ts": "1.4", "text": "hi"}))
	direct := heard.Next(t)
	if direct.ID != "1.4" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned || direct.Chat.Thread != "" {
		t.Errorf("direct message = %+v", direct)
	}
}

// TestChangedAndDeleted checks message edit delivery, deletion delivery, and ignored link-unfurl updates.
func TestChangedAndDeleted(t *testing.T) {
	a, _, heard := offline(t)
	a.event(event(map[string]any{"type": "message", "subtype": "message_changed", "channel": "C1", "channel_type": "channel", "ts": "1700000009.000100",
		"message":          map[string]any{"type": "message", "user": "UADA", "ts": "1700000000.000100", "text": "<@UBOT> now mentions you", "edited": map[string]any{"user": "UADA", "ts": "1700000009.000000"}},
		"previous_message": map[string]any{"type": "message", "user": "UADA", "ts": "1700000000.000100", "text": "mentioned nobody"}}))
	got := heard.Next(t)
	if got.ID != "1700000000.000100" || !got.Edited || !got.Mentioned || got.Text != "now mentions you" || got.Chat.ID != "C1" || got.Chat.Kind != gateway.Channel {
		t.Errorf("changed message = %+v", got)
	}
	a.event(event(map[string]any{"type": "message", "subtype": "message_changed", "channel": "C1", "channel_type": "channel", "ts": "1700000010.000100",
		"message": map[string]any{"type": "message", "user": "UADA", "ts": "1700000001.000100", "text": "https://example.com", "attachments": []any{map[string]any{"title": "Example"}}}}))
	a.event(event(map[string]any{"type": "message", "subtype": "message_deleted", "channel": "C1", "channel_type": "channel", "ts": "1700000011.000100",
		"deleted_ts": "1700000000.000100", "previous_message": map[string]any{"type": "message", "user": "UADA", "ts": "1700000000.000100", "text": "gone"}}))
	if gone := heard.Next(t); gone.ID != "1700000000.000100" || !gone.Withdrawn || gone.Chat.ID != "C1" || gone.Text != "" {
		t.Errorf("deleted message = %+v", gone)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("link preview emitted unexpected message: %+v", stray)
	default:
	}
}

func TestPressedAndSlashed(t *testing.T) {
	a, _, heard := offline(t)
	answered := make(chan map[string]any, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		answered <- body
	}))
	defer hook.Close()
	press, _ := json.Marshal(map[string]any{"type": "block_actions", "response_url": hook.URL, "user": map[string]any{"id": "UADA"},
		"team": map[string]any{"id": "T1"}, "container": map[string]any{"channel_id": "C1", "message_ts": "5.5", "thread_ts": "4.4"},
		"actions": []map[string]any{{"action_id": "b0_0", "block_id": "row0", "type": "button", "value": "ap:x:once"}}})
	a.pressed(press)
	got := heard.Next(t)
	if got.Press == nil || got.Press.Data != "ap:x:once" || got.Press.Message != "5.5" || got.Chat.Thread != "4.4" {
		t.Fatalf("press = %+v in %+v", got.Press, got.Chat)
	}
	if err := a.Acknowledge(context.Background(), *got.Press, "Too late."); err != nil {
		t.Fatal(err)
	}
	if body := <-answered; body["text"] != "Too late." || body["response_type"] != "ephemeral" {
		t.Errorf("acknowledge payload = %v", body)
	}

	// A detached link has no access rules that let anyone into a channel, so a channel command runs nothing; a direct message still
	// reaches the host, which answers a stranger there.
	gated, _ := json.Marshal(map[string]any{"command": "/icebath", "text": "new", "channel_id": "C1", "user_id": "UADA", "trigger_id": "tc"})
	a.slashed(gated, turn{})
	select {
	case stray := <-heard.Messages:
		t.Errorf("channel command from someone the access rules turn away came through: %+v", stray)
	default:
	}
	for typed, want := range map[string]string{"new": "/new", "": "/help"} {
		command, _ := json.Marshal(map[string]any{"command": "/icebath", "text": typed, "channel_id": "D1", "user_id": "UADA", "trigger_id": "t" + typed})
		a.slashed(command, turn{})
		if got := heard.Next(t); got.Text != want || !got.Mentioned || got.Chat.ID != "D1" {
			t.Errorf("/icebath %q came as %q in %q", typed, got.Text, got.Chat.ID)
		}
	}
	other, _ := json.Marshal(map[string]any{"command": "/model", "text": "fast", "channel_id": "D1", "user_id": "UADA", "trigger_id": "t9"})
	a.slashed(other, turn{})
	if got := heard.Next(t); got.Text != "/model fast" {
		t.Errorf("/model fast came as %q", got.Text)
	}
}

func TestSend(t *testing.T) {
	a, api, _ := offline(t)
	ctx := context.Background()
	sent, err := a.Send(ctx, gateway.Chat{ID: "C1", Thread: "4.4"}, gateway.Outgoing{Text: "*hi*",
		Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}}}})
	if err != nil || sent.ID() != "1700000001.000200" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	posts := api.of("chat.postMessage")
	if len(posts) != 1 || posts[0].Get("channel") != "C1" || posts[0].Get("thread_ts") != "4.4" || posts[0].Get("text") != "*hi*" {
		t.Fatalf("sent message = %v", posts)
	}
	if blocks := posts[0].Get("blocks"); !strings.Contains(blocks, `"value":"y"`) || !strings.Contains(blocks, `"text":"*hi*"`) {
		t.Errorf("sent blocks = %s", blocks)
	}
	_, err = a.Send(ctx, gateway.Chat{ID: "CGONE"}, gateway.Outgoing{Text: "x"})
	if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("missing channel returned %v, want *gateway.Refusal", err)
	}
	// Resolve emoji shortcodes or Unicode emoji, and refuse unknown emoji names.
	for emoji, want := range map[string]string{"👀": "eyes", "🦄": "unicorn", ":Thumbsup:": "thumbsup", "party_parrot": "party_parrot", ":wave::skin-tone-3:": "wave::skin-tone-3"} {
		if name, ok := named(emoji); !ok || name != want {
			t.Errorf("named(%s) = %q, %v", emoji, name, ok)
		}
	}
	if err := a.React(ctx, gateway.Chat{ID: "C1"}, "5.5", "ツ"); err == nil {
		t.Error("expected error for unknown emoji")
	} else if _, refused := err.(*gateway.Refusal); !refused || !strings.Contains(err.Error(), "shortcode") {
		t.Errorf("unknown emoji error = %v", err)
	}
	if err := a.Unreact(ctx, gateway.Chat{ID: "C1"}, "5.5", "two words"); err == nil {
		t.Error("expected error for invalid emoji name")
	}
	if err := a.React(ctx, gateway.Chat{ID: "C1"}, "5.5", "👀"); err != nil {
		t.Fatal(err)
	}
	if marks := api.of("reactions.add"); len(marks) != 1 || marks[0].Get("name") != "eyes" || marks[0].Get("timestamp") != "5.5" {
		t.Errorf("reactions.add = %v", marks)
	}
	if err := a.Edit(ctx, gateway.Chat{ID: "C1"}, "5.5", gateway.Outgoing{Text: "new"}); err != nil {
		t.Fatal(err)
	}
	if edits := api.of("chat.update"); len(edits) != 1 || edits[0].Get("ts") != "5.5" || edits[0].Get("text") != "new" {
		t.Errorf("chat.update = %v", edits)
	}
	thread, err := a.Thread(ctx, gateway.Chat{ID: "C1"}, "9.9", "anything")
	if err != nil || thread.Thread != "9.9" {
		t.Errorf("Thread = %+v, %v", thread, err)
	}
}

// TestLookupsAndPatterns verifies the lookups that map Slack values and the patterns that read and write Slack text: layout hints,
// button styles, task card statuses, feedback reactions, Block Kit pruning, send targets, slash names, emoji names, and Markdown
// conversion both ways.
func TestLookupsAndPatterns(t *testing.T) {
	for mode, want := range map[string]string{slackconfig.LayoutText: textHint, slackconfig.LayoutMarkdown: markdownHint,
		slackconfig.LayoutBlocks: blocksHint, "other": textHint} {
		if got := layoutHint(mode); got != want {
			t.Errorf("layoutHint(%q) = %q, want %q", mode, got, want)
		}
	}
	for style, want := range map[string]slack.Style{gateway.ButtonGo: slack.StylePrimary, gateway.ButtonMain: slack.StylePrimary,
		gateway.ButtonStop: slack.StyleDanger, "": slack.StyleDefault} {
		if got := buttonStyle(style); got != want {
			t.Errorf("buttonStyle(%q) = %q, want %q", style, got, want)
		}
	}
	for state, want := range map[string]slack.TaskCardStatus{gateway.TaskRunning: slack.TaskCardStatusInProgress,
		gateway.TaskDone: slack.TaskCardStatusComplete, gateway.TaskFailed: slack.TaskCardStatusError, "paused": slack.TaskCardStatusInProgress} {
		if got := taskStatus(state); got != want {
			t.Errorf("taskStatus(%q) = %q, want %q", state, got, want)
		}
	}
	for value, want := range map[string]string{"positive": "👍", "negative": "👎", "neutral": ""} {
		if got, ok := feedback(value); got != want || ok != (want != "") {
			t.Errorf("feedback(%q) = %q, %t, want %q", value, got, ok, want)
		}
	}
	kept, _ := json.Marshal(pruned(map[string]any{"type": "button", "action_id": "a", "value": "secret",
		"text": map[string]any{"type": "plain_text", "text": "Go", "emoji": true, "verbatim": false}}))
	if want := `{"action_id":"a","text":{"emoji":true,"text":"Go","type":"plain_text"},"type":"button"}`; string(kept) != want {
		t.Errorf("pruned button = %s, want %s", kept, want)
	}
	for target, want := range map[string]gateway.Chat{
		"C12345678:1700000000.000100": {ID: "C12345678", Thread: "1700000000.000100"},
		"<@U12345678|ada>":            {ID: "U12345678"},
		"@ada.l":                      {ID: "@ada.l"},
		"C1:5.5":                      {ID: "C1", Thread: "5.5"},
	} {
		if got := targeted(target); got != want {
			t.Errorf("targeted(%q) = %+v, want %+v", target, got, want)
		}
	}
	for id, want := range map[string]bool{"U12345678": true, "@ada": true, "C12345678": false} {
		if got := personal(id); got != want {
			t.Errorf("personal(%q) = %t, want %t", id, got, want)
		}
	}
	if found := leadingUser().FindStringSubmatch(" <@U2|ada> hi"); len(found) != 2 || found[1] != "U2" {
		t.Errorf("leading user of a message opening with <@U2|ada> = %q, want U2", found)
	}
	if found := leadingUser().FindStringSubmatch("<!here> hi"); found != nil {
		t.Errorf("leading user of a message opening with <!here> = %q, want none", found)
	}
	for name, want := range map[string]string{"My_Command!": "my_command", "-Ünïcode-": "ncode"} {
		if got := slashOf(name); got != want {
			t.Errorf("slashOf(%q) = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{"thumbsup": "👍", "thinking_face": "🤔", "+1": "👍", "nope_nope": ":nope_nope:"} {
		if got := emojiOf(name); got != want {
			t.Errorf("emojiOf(%q) = %q, want %q", name, got, want)
		}
	}
	if got := escaped().Replace("a<b>&c"); got != "a&lt;b&gt;&amp;c" {
		t.Errorf("escaped a<b>&c = %q", got)
	}
	if got := unescape().Replace("a&lt;b&gt;&amp;c"); got != "a<b>&c" {
		t.Errorf("unescaped a&lt;b&gt;&amp;c = %q", got)
	}
	if got := plainOf("<https://x.com|site> *bold*  `code` <!date^1^{date}|Jan 1>", ""); got != "site (https://x.com) bold code Jan 1" {
		t.Errorf("plainOf = %q", got)
	}
	if got := fileMark(attached{Name: "a[1]\n.png", MIME: "image/png"}); got != "[image: a 1 .png]" {
		t.Errorf("fileMark = %q", got)
	}
	var reacted posted
	if err := json.Unmarshal([]byte(`{"reactions":[{"name":"white_check_mark","count":2},{"name":"thumbs up!","count":1},`+
		`{"name":"::","count":1}]}`), &reacted); err != nil {
		t.Fatal(err)
	}
	if got := marksOf(reacted); got != "[reactions: :white_check_mark:×2 :thumbsup:]" {
		t.Errorf("marksOf = %q", got)
	}
	spans, _ := json.Marshal(inlines("**bold** `code` <@U1> ~~gone~~"))
	if want := `[{"style":{"bold":true},"text":"bold","type":"text"},{"text":" ","type":"text"},{"style":{"code":true},"text":"code","type":"text"},` +
		`{"text":" ","type":"text"},{"type":"user","user_id":"U1"},{"text":" ","type":"text"},{"style":{"strike":true},"text":"gone","type":"text"}]`; string(spans) != want {
		t.Errorf("inlines = %s, want %s", spans, want)
	}
	links, _ := json.Marshal(inlines("see [docs](https://x.io) and <https://y.io|site>"))
	if want := `[{"text":"see ","type":"text"},{"text":"docs","type":"link","url":"https://x.io"},{"text":" and ","type":"text"},` +
		`{"text":"site","type":"link","url":"https://y.io"}]`; string(links) != want {
		t.Errorf("inlines = %s, want %s", links, want)
	}
	blocks := layout("# Title\n- one\n1. first\n> quoted\n```\nx\n```\n---\nplain")
	var kinds []string
	for _, block := range blocks {
		kind := str(block["type"])
		if elements := array(block["elements"]); kind == "rich_text" && len(elements) > 0 {
			kind = str(object(elements[0])["type"])
		}
		kinds = append(kinds, kind)
	}
	if got := strings.Join(kinds, " "); got != "header rich_text_list rich_text_quote rich_text_preformatted divider section" {
		t.Fatalf("layout block kinds = %s", got)
	}
	if title := str(object(blocks[0]["text"])["text"]); title != "Title" {
		t.Errorf("layout header = %q, want Title", title)
	}
	if lists := array(blocks[1]["elements"]); len(lists) != 2 || str(object(lists[0])["style"]) != "bullet" ||
		str(object(lists[1])["style"]) != "ordered" {
		t.Errorf("layout lists = %v, want a bullet list then an ordered list", lists)
	}
}

// TestSlackMaterial verifies the Slack app's setup material: a manifest that parses and has at most 50 slash commands with names and texts
// in the lengths Slack takes, /icebath first, every command it leaves out with the reason, and the scopes and events for the chosen
// experience. The profile's tokens never appear anywhere. When only the slash commands are chosen, the file is the portion to merge into
// another manifest.
func TestSlackMaterial(t *testing.T) {
	long := strings.Repeat("long", 10)
	setup := gatewaytest.Material(t, func(registry *gateway.Registry) { Register(registry, nil) }, slackconfig.Register,
		map[string]any{slackconfig.BotToken: "xoxb-hidden-1", slackconfig.AppToken: "xapp-hidden-2", slackconfig.ViaIcebath: []string{"/quiet"}},
		slices.Concat(gatewaytest.Commands("quiet", "status", "\u00fc", long, "Same_One", "same_one!"), gatewaytest.Numbered(60))...)
	made := setup.Made("slack", map[string]string{optionName: strings.Repeat("n", 90)})
	if len(made.Files) != 1 || made.Files[0].Name != "slack-manifest.json" || made.Files[0].Type != "application/json" {
		t.Fatalf("files = %+v, want the app manifest", made.Files)
	}
	var manifest appManifest
	if err := json.Unmarshal(made.Files[0].Data, &manifest); err != nil {
		t.Fatalf("the manifest does not parse: %v", err)
	}
	named := regexp.MustCompile(`^/[a-z0-9_-]{1,32}$`)
	commands := manifest.Features.Slashes
	if len(commands) != 50 || len(made.Commands) != 50 || commands[0].Command != "/icebath" || commands[1].Command != "/"+long[:32] {
		t.Fatalf("the manifest has %d commands and the material %d, starting %+v, want 50 with /icebath first", len(commands),
			len(made.Commands), commands[:min(2, len(commands))])
	}
	for i, command := range commands {
		if !named.MatchString(command.Command) || command.Description == "" || len(command.Description) > slashHelp ||
			len(command.Usage) > slashUsage || command.URL != manifestURL || made.Commands[i].Name != command.Command[1:] {
			t.Errorf("command %+v does not fit in Slack's limits", command)
		}
	}
	if display := manifest.Display; len(display.Name) != shortName || len(manifest.Features.Bot.Name) != botName || display.About != appAbout {
		t.Errorf("display information = %+v, want the name cut to what Slack shows", display)
	}
	if !manifest.Settings.SocketMode || manifest.Features.Agent == nil || manifest.Features.Assistant != nil ||
		!slices.Contains(manifest.OAuth.Scopes.Bot, "commands") || !slices.Contains(manifest.OAuth.Scopes.Bot, emailScope) ||
		!slices.Contains(manifest.OAuth.Scopes.Bot, "assistant:write") || !slices.Contains(manifest.Settings.Events.Bot, "app_home_opened") {
		t.Errorf("manifest = %+v, want Socket Mode and the agent experience with its scopes", manifest)
	}
	for name, why := range map[string]string{"quiet": leftHidden, "status": leftSlacks, "\u00fc": leftUnfit, "same_one!": leftTaken,
		"cmd047": "", "cmd048": leftFull, "cmd060": leftFull, "whoami": leftFull} {
		if got := gatewaytest.LeftOut(made, name); got != why {
			t.Errorf("%s is left out because %q, want %q", name, got, why)
		}
	}
	gatewaytest.Secretless(t, made, "hidden-1", "hidden-2")

	made = setup.Made("slack", map[string]string{OptionExperience: Plain})
	manifest = appManifest{}
	if err := json.Unmarshal(made.Files[0].Data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Features.Agent != nil || manifest.Features.Assistant != nil || slices.Contains(manifest.OAuth.Scopes.Bot, "assistant:write") {
		t.Errorf("manifest without an experience = %+v, want neither the agent view nor its scope", manifest)
	}
	made = setup.Made("slack", map[string]string{OptionExperience: Assistant})
	manifest = appManifest{}
	if err := json.Unmarshal(made.Files[0].Data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Features.Agent != nil || manifest.Features.Assistant == nil ||
		!slices.Contains(manifest.Settings.Events.Bot, "assistant_thread_started") {
		t.Errorf("manifest for the assistant experience = %+v, want the assistant view and its events", manifest)
	}

	made = setup.Made("slack", map[string]string{OptionContents: ContentsCommands, optionAddress: "https://bot.example.com/slack"})
	var portion map[string]map[string][]manifestCommand
	if len(made.Files) != 1 || made.Files[0].Name != "slack-commands.json" {
		t.Fatalf("files = %+v, want the slash commands", made.Files)
	}
	if err := json.Unmarshal(made.Files[0].Data, &portion); err != nil {
		t.Fatalf("the slash commands do not parse: %v", err)
	}
	if listed := portion["features"]["slash_commands"]; len(portion) != 1 || len(portion["features"]) != 1 || len(listed) != 50 ||
		listed[0].URL != "https://bot.example.com/slack" {
		t.Errorf("slash commands = %+v, want the 50 commands with only the request address", portion)
	}
	if why := setup.Refused("slack", map[string]string{optionLong: "Too short."}); !strings.Contains(why, "at least 175 characters") {
		t.Errorf("a short long description is refused with %q, want the length Slack takes", why)
	}
}

// TestMentioneeNamesTheMissingEmailScope verifies that looking a person up by email address with an app that lacks users:read.email is
// refused with a sentence that names the scope and how to add it, that an address nobody in the workspace has finds nobody without an
// error, and that a known one finds its person.
func TestMentioneeNamesTheMissingEmailScope(t *testing.T) {
	a, api, _ := offline(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users.lookupByEmail" {
			api.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.FormValue("email") {
		case "ada@example.com":
			io.WriteString(w, `{"ok":true,"user":{"id":"UADA","name":"ada"}}`)
		case "nobody@example.com":
			io.WriteString(w, `{"ok":false,"error":"users_not_found"}`)
		default:
			io.WriteString(w, `{"ok":false,"error":"missing_scope","needed":"users:read.email","provided":"users:read"}`)
		}
	}))
	defer server.Close()
	a.api = slack.New("xoxb-1", slack.OptionAPIURL(server.URL+"/"))
	chat := gateway.Chat{ID: "C1", Kind: gateway.Channel}
	if person, err := a.Mentionee(t.Context(), chat, "ada@example.com"); err != nil || person.ID != "UADA" || person.Name != "Ada" {
		t.Errorf("Mentionee for a known address = %+v, %v, want Ada", person, err)
	}
	if person, err := a.Mentionee(t.Context(), chat, "nobody@example.com"); err != nil || person.ID != "" {
		t.Errorf("Mentionee for an unknown address = %+v, %v, want nobody and no error", person, err)
	}
	person, err := a.Mentionee(t.Context(), chat, "locked@example.com")
	if _, refused := errors.AsType[*gateway.Refusal](err); !refused || person.ID != "" {
		t.Fatalf("Mentionee without the scope = %+v, %v, want it refused", person, err)
	}
	for _, want := range []string{"cannot look people up by email address", "Add users:read.email to its bot scopes", "reinstall the app"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Mentionee without the scope = %q, missing %q", err, want)
		}
	}
}

// standIn answers what the adapter sends to slack.com with api, through a proxy the environment names and a certificate it trusts.
func standIn(t *testing.T, api http.Handler) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issued := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, DNSNames: []string{"slack.com"}}
	signed, err := x509.CreateCertificate(rand.Reader, issued, issued, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signed}), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(api)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{signed}, PrivateKey: key}}}
	server.StartTLS()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "slack.com:443" {
			http.Error(w, "only slack.com is reached here", http.StatusForbidden)
			return
		}
		to, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		from, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			to.Close()
			return
		}
		io.WriteString(from, "HTTP/1.1 200 Connection Established\r\n\r\n")
		for _, way := range [][2]net.Conn{{to, from}, {from, to}} {
			go func() {
				io.Copy(way[0], way[1])
				way[0].Close()
			}()
		}
	}))
	t.Cleanup(func() {
		server.Close()
		proxy.Close()
	})
	for name, value := range map[string]string{"HTTPS_PROXY": proxy.URL, "https_proxy": proxy.URL, "ALL_PROXY": "", "all_proxy": "",
		"NO_PROXY": "", "no_proxy": "", "SSL_CERT_FILE": roots} {
		t.Setenv(name, value)
	}
}

// TestSignInTellsAnOlderAppWhichScopeItLacks verifies the sign-in with a token from an app made before its manifest asked for
// users:read.email. The log and the status note for the chat app then mention the missing scope. Nothing is reported for an app with the
// scope.
func TestSignInTellsAnOlderAppWhichScopeItLacks(t *testing.T) {
	var granted atomic.Value
	granted.Store("")
	standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth.test" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OAuth-Scopes", granted.Load().(string))
		io.WriteString(w, `{"ok":true,"team":"Acme","team_id":"T1","user":"icebath","user_id":"UBOT","bot_id":"BBOT"}`)
	}))
	register := func(registry *gateway.Registry) { Register(registry, nil) }
	// The settings a gateway registers let its chat apps use the proxy from the environment.
	cfg := gatewaytest.Material(t, register, slackconfig.Register, nil).Config
	link, heard := gatewaytest.Link(t, cfg, gatewaytest.Platform(t, register))
	a := &app{link: link}
	for _, c := range []struct {
		granted string
		told    bool
	}{
		{"chat:write, users:read", true},
		{"chat:write,users:read,users:read.email", false},
		{"chat:write", false},
	} {
		granted.Store(c.granted)
		var logged bytes.Buffer
		back := logx.Out().Route(&logged)
		w, err := a.signIn(t.Context(), "xoxb-1", "xapp-1")
		back()
		if err != nil || w.team != "T1" || w.user != "UBOT" || w.bot != "BBOT" {
			t.Fatalf("signIn = %+v, %v, want the workspace from the token", w, err)
		}
		note := ""
		select {
		case note = <-heard.Told:
		default:
		}
		if c.told && note != errNoEmail.Error() || !c.told && note != "" {
			t.Errorf("with the scopes %s the status note is %q, want it told %t", c.granted, note, c.told)
		}
		if said := strings.Contains(logged.String(), "lacks the users:read.email scope") && strings.Contains(logged.String(), "Acme"); said != c.told {
			t.Errorf("with the scopes %s the log says %q, want it told %t", c.granted, logged.String(), c.told)
		}
	}
}
