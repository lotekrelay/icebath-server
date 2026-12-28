package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/gatewaytest"
	lineconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/line/config"
)

// Mock LINE Messaging API server for gateway tests.
type fake struct {
	mu     sync.Mutex
	bodies map[string][]map[string]any
	// Reply tokens treated as invalid/expired.
	stale map[string]bool
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer TOKEN" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], body)
	token, _ := body["replyToken"].(string)
	stale := f.stale[token]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v2/bot/info":
		io.WriteString(w, `{"userId":"Ubot","displayName":"Ice"}`)
	case strings.HasPrefix(r.URL.Path, "/v2/bot/profile/"), strings.Contains(r.URL.Path, "/member/"):
		io.WriteString(w, `{"displayName":"Ada"}`)
	case strings.HasSuffix(r.URL.Path, "/content"):
		io.WriteString(w, "jpeg bytes")
	case r.URL.Path == "/v2/bot/message/reply" && stale:
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"message":"Invalid reply token"}`)
	default:
		io.WriteString(w, `{"sentMessages":[{"id":"out1"}]}`)
	}
}

func (f *fake) sent(path string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[path]
}

func TestLINE(t *testing.T) {
	api := &fake{bodies: map[string][]map[string]any{}, stale: map[string]bool{}}
	server := httptest.NewServer(api)
	defer server.Close()
	cfg := gatewaytest.Config(t, lineconfig.Register, map[string]any{lineconfig.AccessToken: "TOKEN", lineconfig.Secret: "SECRET",
		lineconfig.WebhookListen: "127.0.0.1:0", lineconfig.PublicURL: "https://bot.example.com", lineconfig.BaseURL: server.URL,
		lineconfig.DataURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	a := conn.(*account)
	post := func(secret string, events ...map[string]any) int {
		data, _ := json.Marshal(map[string]any{"events": events})
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(data)
		request, _ := http.NewRequest(http.MethodPost, "http://"+a.address+"/line/webhook", bytes.NewReader(data))
		request.Header.Set("X-Line-Signature", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	text := map[string]any{"type": "message", "replyToken": "r1", "timestamp": 1700000000000,
		"source": map[string]any{"type": "group", "userId": "Uada", "groupId": "Cgroup"},
		"message": map[string]any{"id": "m1", "type": "text", "text": "@Ice what now", "quotedMessageId": "m0",
			"mention": map[string]any{"mentionees": []map[string]any{{"index": 0, "length": 4, "isSelf": true}}}}}
	if status := post("WRONG", text); status != http.StatusForbidden {
		t.Errorf("invalid signature returned status %d, want 403", status)
	}
	image := map[string]any{"type": "message", "replyToken": "r2", "source": map[string]any{"type": "user", "userId": "Uada"},
		"message": map[string]any{"id": "m2", "type": "image"}}
	picked := map[string]any{"type": "postback", "replyToken": "r3", "source": map[string]any{"type": "user", "userId": "Uada"},
		"postback": map[string]any{"data": "ap:x:once"}}
	if status := post("SECRET", text, image, picked); status != http.StatusOK {
		t.Fatalf("valid signed webhook returned status %d, want 200", status)
	}
	first := heard.Next(t)
	if first.ID != "m1" || first.Chat.ID != "Cgroup" || first.Chat.Kind != gateway.Group || first.Text != "what now" || !first.Mentioned ||
		first.From.Name != "Ada" || first.Reply == nil || first.Reply.ID != "m0" {
		t.Errorf("unexpected group message: %+v", first)
	}
	second := heard.Next(t)
	if second.Chat.ID != "Uada" || second.Chat.Kind != gateway.Direct || len(second.Files) != 1 || second.Files[0].Kind != gateway.Image {
		t.Fatalf("unexpected image message: %+v", second)
	}
	body, err := a.Fetch(context.Background(), second.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "jpeg bytes" {
		t.Errorf("unexpected image content: %q", data)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:x:once" {
		t.Errorf("unexpected postback press: %+v", press.Press)
	}
	// Unsend events arrive as withdrawn messages.
	unsent := map[string]any{"type": "unsend", "timestamp": 1700000001000, "source": map[string]any{"type": "group", "userId": "Uada", "groupId": "Cgroup"},
		"unsend": map[string]any{"messageId": "m1"}}
	if status := post("SECRET", unsent); status != http.StatusOK {
		t.Fatalf("signed unsend webhook returned status %d, want 200", status)
	}
	if gone := heard.Next(t); gone.ID != "m1" || !gone.Withdrawn || gone.Chat.ID != "Cgroup" || gone.Chat.Kind != gateway.Group || gone.Text != "" {
		t.Errorf("unexpected withdrawn message: %+v", gone)
	}

	// First reply uses the free reply token; subsequent messages or expired tokens fall back to push.
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chart.png")
	os.WriteFile(path, []byte("png"), 0o600)
	sent, err := a.Send(ctx, first.Chat, gateway.Outgoing{Text: "here", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "y"}}},
		Files: []gateway.File{{Kind: gateway.Image, Name: "chart.png", Path: path}, {Kind: gateway.Document, Name: "notes.pdf", Path: path}}})
	if err != nil || sent.ID() != "out1" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	replies := api.sent("/v2/bot/message/reply")
	if len(replies) != 1 || replies[0]["replyToken"] != "r1" {
		t.Fatalf("unexpected reply requests: %v", replies)
	}
	messages := replies[0]["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("got %d reply messages, want 2 (text and image)", len(messages))
	}
	said := messages[0].(map[string]any)
	if !strings.HasPrefix(said["text"].(string), "here\nnotes.pdf: https://bot.example.com/line/media/") || said["quickReply"] == nil {
		t.Errorf("unexpected text message payload: %v", said)
	}
	address := messages[1].(map[string]any)["originalContentUrl"].(string)
	if !strings.HasPrefix(address, "https://bot.example.com/line/media/") || !strings.HasSuffix(address, "/chart.png") {
		t.Fatalf("unexpected media URL: %q", address)
	}
	// Staged copy stays available even after the original source file is deleted.
	os.Remove(path)
	served, err := http.Get("http://" + a.address + strings.TrimPrefix(address, "https://bot.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(served.Body); string(data) != "png" {
		t.Errorf("unexpected served image bytes: %q", data)
	}
	served.Body.Close()
	if kept, _ := os.ReadDir(a.keeping()); len(kept) != 2 {
		t.Errorf("expected 2 staged files, got %d", len(kept))
	}
	if _, err := a.Send(ctx, first.Chat, gateway.Outgoing{Text: "again"}); err != nil {
		t.Fatal(err)
	}
	if pushes := api.sent("/v2/bot/message/push"); len(pushes) != 1 || pushes[0]["to"] != "Cgroup" {
		t.Errorf("unexpected push requests: %v", pushes)
	}
	api.mu.Lock()
	api.stale["r3"] = true
	api.mu.Unlock()
	if _, err := a.Send(ctx, second.Chat, gateway.Outgoing{Text: "late"}); err != nil {
		t.Fatal(err)
	}
	if pushes := api.sent("/v2/bot/message/push"); len(pushes) != 2 || pushes[1]["to"] != "Uada" {
		t.Errorf("expected push fallback for stale reply token, got %v", pushes)
	}
}

// TestLineMaterial verifies the LINE bot's setup material: the webhook address its console takes, the step that asks for a public address
// only while none is set, and neither the channel secret nor the access token.
func TestLineMaterial(t *testing.T) {
	setup := gatewaytest.Material(t, Register, lineconfig.Register, map[string]any{lineconfig.AccessToken: "hidden-token",
		lineconfig.Secret: "hidden-secret", lineconfig.WebhookListen: "127.0.0.1:8648"})
	made := setup.Made("line", nil)
	if len(made.Files)+len(made.Options) > 0 || !gatewaytest.Said(made, "Set Public address in /settings line") ||
		!gatewaytest.Said(made, "enter your public HTTPS address followed by /line/webhook, and choose Update") {
		t.Errorf("material without a public address = %+v, want the step that sets one", made)
	}
	setup.Set(lineconfig.PublicURL, "https://bot.example.com")
	public := setup.Made("line", nil)
	if gatewaytest.Said(public, "Set Public address in /settings line") ||
		!gatewaytest.Said(public, "enter https://bot.example.com/line/webhook, and choose Update") ||
		!gatewaytest.Said(public, "to http://127.0.0.1:8648/line/webhook through your tunnel or proxy") {
		t.Errorf("steps with a public address = %q, want the whole webhook address", public.Steps)
	}
	for _, made := range []gateway.Prepared{made, public} {
		gatewaytest.Secretless(t, made, "hidden-token", "hidden-secret")
	}
}

// TestLineMentionee verifies that a member of a group or room is found by user ID and by display name on any member page, that an account
// without permission to list members finds nobody by name without an error, that a direct chat has nobody to mention, and that a LINE
// failure is an error.
func TestLineMentionee(t *testing.T) {
	ada, bob, sam, sammy := "U"+strings.Repeat("a", 32), "U"+strings.Repeat("b", 32), "U"+strings.Repeat("c", 32), "U"+strings.Repeat("d", 32)
	answers := map[string]string{
		"/v2/bot/group/Cone/members/ids":            `{"memberIds":["` + ada + `","` + sam + `"],"next":"more"}`,
		"/v2/bot/group/Cone/members/ids?start=more": `{"memberIds":["` + bob + `","` + sammy + `"]}`,
		"/v2/bot/group/Cone/member/" + ada:          `{"displayName":"Ada"}`,
		"/v2/bot/group/Cone/member/" + bob:          `{"displayName":"Bob Stone"}`,
		"/v2/bot/group/Cone/member/" + sam:          `{"displayName":"Sam"}`,
		"/v2/bot/group/Cone/member/" + sammy:        `{"displayName":"Sam"}`,
		"/v2/bot/group/Cplain/member/" + ada:        `{"displayName":"Ada"}`,
		"/v2/bot/room/Rone/members/ids":             `{"memberIds":["` + ada + `"]}`,
		"/v2/bot/room/Rone/member/" + ada:           `{"displayName":"Room Ada"}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer, ok := answers[r.URL.RequestURI()]
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/Cplain/members/"):
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"Access to this API is not available for your account"}`)
		case strings.Contains(r.URL.Path, "/Cdown/"):
			w.WriteHeader(http.StatusInternalServerError)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			io.WriteString(w, answer)
		}
	}))
	defer server.Close()
	link, _ := gatewaytest.Link(t, gatewaytest.Config(t, lineconfig.Register, nil), gatewaytest.Platform(t, Register))
	a := &account{link: link, base: server.URL, token: "TOKEN", client: link.Client(0), names: map[string]known{}}
	stranger := "U" + strings.Repeat("e", 32)
	for _, c := range []struct{ place, who, id, name string }{
		{"Cone", ada, ada, "Ada"},
		{"Cone", " @ada ", ada, "Ada"},
		{"Cone", "Bob Stone", bob, "Bob Stone"},
		{"Cone", "Sam", "", ""},
		{"Cone", "Cy", "", ""},
		{"Cone", stranger, stranger, stranger},
		{"Cplain", ada, ada, "Ada"},
		{"Cplain", "Ada", "", ""},
		{"Rone", "room ada", ada, "Room Ada"},
		{"Rone", ada, ada, "Room Ada"},
		{ada, ada, "", ""},
	} {
		if person, err := a.Mentionee(t.Context(), gateway.Chat{ID: c.place}, c.who); err != nil || person.ID != c.id || person.Name != c.name {
			t.Errorf("Mentionee(%q) in %s = %+v, %v, want %q called %q", c.who, c.place, person, err, c.id, c.name)
		}
	}
	if person, err := a.Mentionee(t.Context(), gateway.Chat{ID: "Cdown"}, "Ada"); err == nil || person.ID != "" {
		t.Errorf("Mentionee while LINE fails = %+v, %v, want the error", person, err)
	}
}

// TestLineMentionsAreWritten verifies that a message with mentions is a textV2 message with its own braces doubled, that at most 20 people
// are mentioned and the others stay as text, and that text is sent unchanged when it does not mention a LINE user or is too long with its
// substitutions.
func TestLineMentionsAreWritten(t *testing.T) {
	ada := gateway.Mention{Person: gateway.Person{ID: "U" + strings.Repeat("a", 32)}, Text: "@Ada"}
	said := written("{@Ada} hi", []gateway.Mention{ada})
	people, _ := said["substitution"].(map[string]any)
	if said["type"] != "textV2" || said["text"] != "{{{p1}}} hi" || len(people) != 1 {
		t.Fatalf("written = %v, want one substitution and the braces doubled", said)
	}
	first, _ := people["p1"].(map[string]any)
	if who, _ := first["mentionee"].(map[string]string); first["type"] != "mention" || who["type"] != "user" || who["userId"] != ada.Person.ID {
		t.Errorf("substitution = %v, want a mention for Ada", first)
	}

	var names []string
	var many []gateway.Mention
	for i := range mostMentions + 1 {
		name := "@p" + strings.Repeat("x", i+1)
		names, many = append(names, name), append(many, gateway.Mention{Person: ada.Person, Text: name})
	}
	said = written(strings.Join(names, " "), many)
	if people, _ := said["substitution"].(map[string]any); len(people) != mostMentions || !strings.HasSuffix(said["text"].(string), "{p20} "+names[mostMentions]) {
		t.Errorf("a message with 21 mentions = %v, want 20 and the last name as text", said)
	}

	stranger := []gateway.Mention{{Person: gateway.Person{ID: "ada"}, Text: "@Ada"}}
	long := strings.Repeat("{", messageLimit/2) + " @Ada"
	for _, c := range []struct {
		text     string
		mentions []gateway.Mention
	}{{"{@Ada}", nil}, {"{@Ada}", stranger}, {"{nobody}", []gateway.Mention{ada}}, {long, []gateway.Mention{ada}}} {
		if said := written(c.text, c.mentions); said["type"] != "text" || said["text"] != c.text || said["substitution"] != nil {
			t.Errorf("written(%.20q) = %.80v, want the plain text", c.text, said)
		}
	}
}
