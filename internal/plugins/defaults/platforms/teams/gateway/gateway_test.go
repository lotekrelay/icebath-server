package gateway

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/wire"
	teamsconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/teams/config"
)

// fake is a test Microsoft/Teams server that handles token requests, JWKS, activities, and uploads.
type fake struct {
	key *rsa.PrivateKey
	url string

	mu       sync.Mutex
	scopes   []string
	posted   []map[string]any
	paths    []string
	deleted  []string
	edited   []map[string]any
	uploaded map[string][]byte
	ranges   []string
	// Request paths with their queries for creating, updating and deleting activities, by method.
	asked map[string][]string
	// refuse returns the status code that refuses a request about an activity, or 0 to accept the request.
	refuse func(address string, body map[string]any) int
	// Member pages by continuation token, and the conversation in each member request.
	members map[string]string
	rosters []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	if strings.Contains(path, "/activities") {
		if f.asked == nil {
			f.asked = map[string][]string{}
		}
		f.asked[r.Method] = append(f.asked[r.Method], r.URL.RequestURI())
		if f.refuse != nil {
			if status := f.refuse(r.URL.RequestURI(), body); status != 0 {
				w.WriteHeader(status)
				io.WriteString(w, `{"error":{"code":"Refused","message":"Refused by the test"}}`)
				return
			}
		}
	}
	switch {
	case strings.HasSuffix(path, "/oauth2/v2.0/token"):
		form, _ := urlValues(string(raw))
		if form["client_secret"] != "SECRET" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret provided."}`)
			return
		}
		f.scopes = append(f.scopes, path+" "+form["scope"])
		io.WriteString(w, `{"access_token":"BEARER","expires_in":3600}`)
	case path == "/keys":
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes())}}})
	case r.Header.Get("Authorization") != "Bearer BEARER" && !strings.HasPrefix(path, "/upload/"):
		w.WriteHeader(http.StatusUnauthorized)
	case path == "/teams/v3/conversations":
		io.WriteString(w, `{"id":"a:opened"}`)
	case strings.HasPrefix(path, "/teams/v3/teams/"):
		io.WriteString(w, `{"id":"19:team","aadGroupId":"GROUP"}`)
	case strings.HasSuffix(path, "/activities") && r.Method == http.MethodPost:
		f.posted = append(f.posted, body)
		f.paths = append(f.paths, path)
		io.WriteString(w, `{"id":"act`+string(rune('0'+len(f.posted)))+`"}`)
	case strings.Contains(path, "/activities/") && r.Method == http.MethodDelete:
		f.deleted = append(f.deleted, path)
	case strings.Contains(path, "/activities/") && r.Method == http.MethodPut:
		f.edited = append(f.edited, body)
	case strings.HasSuffix(path, "/filesFolder"):
		io.WriteString(w, `{"id":"FOLDER","parentReference":{"driveId":"DRIVE"}}`)
	case strings.HasSuffix(path, ":/content"):
		f.uploaded[path] = raw
		io.WriteString(w, `{"id":"ITEM","name":"report.pdf","webUrl":"https://contoso.sharepoint.com/report.pdf","eTag":"\"{11111111-2222-3333-4444-555555555555},1\""}`)
	case strings.HasPrefix(path, "/upload/"):
		f.uploaded[path] = append(f.uploaded[path], raw...)
		f.ranges = append(f.ranges, r.Header.Get("Content-Range"))
		io.WriteString(w, `{}`)
	case strings.HasSuffix(path, "/pagedmembers") && f.members[r.URL.Query().Get("continuationToken")] != "":
		f.rosters = append(f.rosters, strings.TrimSuffix(strings.TrimPrefix(path, "/teams/v3/conversations/"), "/pagedmembers"))
		io.WriteString(w, f.members[r.URL.Query().Get("continuationToken")])
	case path == "/files/picture":
		io.WriteString(w, "png bytes")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// urlValues parses a URL-encoded form body into a map.
func urlValues(form string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(form, "&") {
		name, value, _ := strings.Cut(pair, "=")
		value = strings.NewReplacer("%3A", ":", "%2F", "/").Replace(value)
		out[name] = value
	}
	return out, nil
}

func TestTeams(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := &fake{key: key, uploaded: map[string][]byte{}}
	server := httptest.NewServer(api)
	defer server.Close()
	api.url = server.URL
	service := server.URL + "/teams/"
	values := map[string]any{teamsconfig.ClientID: "APP", teamsconfig.ClientSecret: "SECRET", teamsconfig.TenantID: "TENANT",
		teamsconfig.WebhookListen: "127.0.0.1:0", teamsconfig.LoginURL: server.URL, teamsconfig.KeysURL: server.URL + "/keys",
		teamsconfig.ServiceURL: service, teamsconfig.GraphURL: server.URL + "/graph"}
	cfg := gatewaytest.Config(t, teamsconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	b := conn.(*bot)
	post := func(token string, activity map[string]any) (int, string) {
		activity["serviceUrl"] = service
		activity["recipient"] = map[string]any{"id": "28:APP", "name": "Ice"}
		data, _ := json.Marshal(activity)
		request, _ := http.NewRequest(http.MethodPost, "http://"+b.address+"/api/messages", bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		said, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(said)
	}
	sign := func(claims wire.Claims) string {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
		token, err := wire.Sign(claims, key, "k1")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	good := sign(wire.Claims{"iss": "https://api.botframework.com", "aud": "APP", "serviceurl": service})
	ada := map[string]any{"id": "29:ada", "name": "Ada", "aadObjectId": "11111111-1111-1111-1111-111111111111"}
	channel := map[string]any{"type": "message", "id": "1700000000001", "timestamp": "2023-11-14T22:13:20Z", "from": ada,
		"text":         "<at>Ice</at> what is new, <at>Bob</at>?",
		"conversation": map[string]any{"id": "19:chan@thread.tacv2;messageid=1700000000001", "conversationType": "channel", "tenantId": "TENANT"},
		"channelData":  map[string]any{"team": map[string]any{"id": "19:team", "name": "Lab"}, "channel": map[string]any{"id": "19:chan@thread.tacv2", "name": "General"}},
		"entities": []map[string]any{{"type": "mention", "text": "<at>Ice</at>", "mentioned": map[string]any{"id": "28:APP"}},
			{"type": "mention", "text": "<at>Bob</at>", "mentioned": map[string]any{"id": "29:bob"}}},
		"attachments": []map[string]any{{"contentType": "text/html", "content": "<p>what is new</p>"},
			{"contentType": "image/png", "contentUrl": server.URL + "/files/picture", "name": "shot.png"}}}

	// Unauthenticated, wrong-audience, wrong-serviceUrl, and untrusted-issuer requests must be rejected.
	for name, token := range map[string]string{"no token": "", "another bot": sign(wire.Claims{"iss": "https://api.botframework.com", "aud": "OTHER", "serviceurl": service}),
		"another service": sign(wire.Claims{"iss": "https://api.botframework.com", "aud": "APP", "serviceurl": "https://elsewhere.example/"}),
		"another signer":  sign(wire.Claims{"iss": "https://evil.example", "aud": "APP", "serviceurl": service})} {
		if status, _ := post(token, channel); status != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, status)
		}
	}
	if status, _ := post(good, channel); status != http.StatusOK {
		t.Fatalf("valid Teams webhook status = %d, want 200", status)
	}
	got := heard.Next(t)
	if got.ID != "1700000000001" || got.Chat.ID != "19:chan@thread.tacv2" || got.Chat.Thread != "1700000000001" || got.Chat.Kind != gateway.Channel ||
		got.Chat.Title != "Lab General" || got.Text != "what is new, @Bob?" || !got.Mentioned || got.Others ||
		got.From.ID != "11111111-1111-1111-1111-111111111111" || got.From.Name != "Ada" {
		t.Errorf("channel message = %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].ID == "" {
		t.Fatalf("attachments = %+v", got.Files)
	}
	body, err := b.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "png bytes" {
		t.Errorf("fetched image = %q, want %q", data, "png bytes")
	}
	if name := b.Identity().Name; name != "Ice" {
		t.Errorf("Identity().Name = %q, want %q", name, "Ice")
	}

	ctx := context.Background()
	sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "**Pick** one", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "ap:1:once"},
		{Label: "Docs", URL: "https://example.com"}}}})
	if err != nil || sent.ID() != "act1" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	api.mu.Lock()
	first, where := api.posted[0], api.paths[0]
	api.mu.Unlock()
	if where != "/teams/v3/conversations/19:chan@thread.tacv2;messageid=1700000000001/activities" || first["text"] != "**Pick** one" {
		t.Errorf("posted to %s: %v", where, first)
	}
	actions := first["attachments"].([]any)[0].(map[string]any)["content"].(map[string]any)["actions"].([]any)
	if len(actions) != 2 || actions[0].(map[string]any)["data"].(map[string]any)["icebath"] != "ap:1:once" || actions[1].(map[string]any)["type"] != "Action.OpenUrl" {
		t.Errorf("card actions = %v", actions)
	}
	// Card button presses emit a Press event, and replies to the bot's messages mark Mentioned=true.
	if status, _ := post(good, map[string]any{"type": "message", "id": "p1", "from": ada, "replyToId": "act1", "value": map[string]any{"icebath": "ap:1:once"},
		"conversation": map[string]any{"id": "19:chan@thread.tacv2;messageid=1700000000001", "conversationType": "channel"}}); status != http.StatusOK {
		t.Fatalf("button press status = %d, want 200", status)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:once" || press.Press.Message != "act1" {
		t.Errorf("press = %+v", press.Press)
	}
	status, line := post(good, map[string]any{"type": "invoke", "name": "adaptiveCard/action", "id": "p2", "from": ada, "replyToId": "act1",
		"value":        map[string]any{"action": map[string]any{"type": "Action.Execute", "data": map[string]any{"icebath": "ap:1:deny"}}},
		"conversation": map[string]any{"id": "a:direct", "conversationType": "personal"}})
	if status != http.StatusOK || !strings.Contains(line, "Got it.") {
		t.Errorf("adaptiveCard/action response = %d %s", status, line)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:deny" || press.Chat.Kind != gateway.Direct {
		t.Errorf("adaptiveCard/action press = %+v", press)
	}
	post(good, map[string]any{"type": "message", "id": "m3", "from": ada, "replyToId": "act1", "text": "and then?",
		"conversation": map[string]any{"id": "19:group@thread.v2", "conversationType": "groupChat"}})
	if reply := heard.Next(t); !reply.Mentioned || reply.Reply == nil || !reply.Reply.Own || reply.Chat.Kind != gateway.Group {
		t.Errorf("reply to bot message = %+v", reply)
	}
	// Edited and deleted messages preserve the original message ID.
	post(good, map[string]any{"type": "messageUpdate", "id": "m3", "from": ada, "text": "and what then?", "channelData": map[string]any{"eventType": "editMessage"},
		"conversation": map[string]any{"id": "19:group@thread.v2", "conversationType": "groupChat"}})
	if changed := heard.Next(t); changed.ID != "m3" || !changed.Edited || changed.Text != "and what then?" || changed.Chat.ID != "19:group@thread.v2" {
		t.Errorf("edited message = %+v", changed)
	}
	post(good, map[string]any{"type": "messageDelete", "id": "m3", "from": ada, "channelData": map[string]any{"eventType": "softDeleteMessage"},
		"conversation": map[string]any{"id": "19:group@thread.v2", "conversationType": "groupChat"}})
	if gone := heard.Next(t); gone.ID != "m3" || !gone.Withdrawn || gone.Chat.ID != "19:group@thread.v2" || gone.Text != "" {
		t.Errorf("deleted message = %+v", gone)
	}

	if err := b.Edit(ctx, got.Chat, "act1", gateway.Outgoing{Text: "Picked."}); err != nil {
		t.Fatal(err)
	}
	if err := b.Typing(ctx, got.Chat); err != nil {
		t.Fatal(err)
	}

	// Small images embed inline; channel documents upload via Graph; group chat file uploads are refused.
	folder := t.TempDir()
	picture, report := filepath.Join(folder, "chart.png"), filepath.Join(folder, "report.pdf")
	os.WriteFile(picture, []byte("png"), 0o600)
	os.WriteFile(report, []byte("%PDF"), 0o600)
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Image, Name: "chart.png", Path: picture}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, gateway.Chat{ID: "19:group@thread.v2", Kind: gateway.Group}, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document,
		Name: "report.pdf", Path: report}}}); err == nil {
		t.Error("group chat file upload succeeded unexpectedly")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("group chat file upload returned %v, want *gateway.Refusal", err)
	}

	// Direct-chat non-image files use a consent card and upload after user acceptance.
	direct := gateway.Chat{ID: "a:direct", Kind: gateway.Direct}
	offered, err := b.Send(ctx, direct, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}})
	if err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	card := api.posted[len(api.posted)-1]["attachments"].([]any)[0].(map[string]any)
	api.mu.Unlock()
	word := card["content"].(map[string]any)["acceptContext"].(map[string]any)["id"].(string)
	if card["contentType"] != "application/vnd.microsoft.teams.card.file.consent" || word == "" {
		t.Fatalf("consent card = %v", card)
	}
	os.Remove(report)
	post(good, map[string]any{"type": "invoke", "name": "fileConsent/invoke", "id": "c1", "from": ada, "replyToId": offered.ID(),
		"conversation": map[string]any{"id": "a:direct", "conversationType": "personal"},
		"value": map[string]any{"type": "fileUpload", "action": "accept", "context": map[string]any{"id": word}, "uploadInfo": map[string]any{
			"uploadUrl": server.URL + "/upload/one", "contentUrl": "https://contoso-my.sharepoint.com/report.pdf", "name": "report.pdf",
			"uniqueId": "UNIQUE", "fileType": "pdf"}}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		api.mu.Lock()
		last := api.posted[len(api.posted)-1]
		api.mu.Unlock()
		if attachments, ok := last["attachments"].([]any); ok && attachments[0].(map[string]any)["contentType"] == "application/vnd.microsoft.teams.card.file.info" &&
			attachments[0].(map[string]any)["contentUrl"] == "https://contoso-my.sharepoint.com/report.pdf" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for file.info card; last activity = %v", last)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Unseen users addressed by AAD object ID open a new 1:1 conversation first.
	if _, err := b.Send(ctx, gateway.Chat{ID: "22222222-2222-2222-2222-222222222222"}, gateway.Outgoing{Text: "hello"}); err != nil {
		t.Fatal(err)
	}

	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.edited) != 1 || api.edited[0]["text"] != "Picked." || api.edited[0]["attachments"] != nil {
		t.Errorf("edited activities = %v", api.edited)
	}
	if string(api.uploaded["/upload/one"]) != "%PDF" || len(api.ranges) != 1 || api.ranges[0] != "bytes 0-3/4" {
		t.Errorf("consented upload = %q, ranges = %v", api.uploaded["/upload/one"], api.ranges)
	}
	if string(api.uploaded["/graph/drives/DRIVE/items/FOLDER:/report.pdf:/content"]) != "%PDF" {
		t.Errorf("channel upload = %v", api.uploaded)
	}
	if len(api.deleted) != 1 || !strings.HasSuffix(api.deleted[0], "/activities/"+offered.ID()) {
		t.Errorf("deleted activities = %v", api.deleted)
	}
	var inline, shared, typing bool
	for _, activity := range api.posted {
		typing = typing || activity["type"] == "typing"
		attachments, _ := activity["attachments"].([]any)
		for _, attachment := range attachments {
			one := attachment.(map[string]any)
			address, _ := one["contentUrl"].(string)
			inline = inline || address == "data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte("png"))
			if address == "https://contoso.sharepoint.com/report.pdf" {
				shared = one["content"].(map[string]any)["uniqueId"] == "11111111-2222-3333-4444-555555555555"
			}
		}
	}
	if !inline || !shared || !typing {
		t.Errorf("expected inline=%v, shared=%v, typing=%v to all be true", inline, shared, typing)
	}
	if last := api.paths[len(api.paths)-1]; last != "/teams/v3/conversations/a:opened/activities" {
		t.Errorf("proactive message path = %s", last)
	}
	bot, files := false, false
	for _, scope := range api.scopes {
		bot = bot || scope == "/TENANT/oauth2/v2.0/token https://api.botframework.com/.default"
		files = files || scope == "/TENANT/oauth2/v2.0/token https://graph.microsoft.com/.default"
	}
	if !bot || !files {
		t.Errorf("requested scopes = %v", api.scopes)
	}
	if kept, err := os.ReadFile(filepath.Join(link.Folder(), "conversations.json")); err != nil || !strings.Contains(string(kept), "19:chan@thread.tacv2") {
		t.Errorf("conversations.json = %s, err = %v", kept, err)
	}
}

// TestTeamsTargeted verifies that a message only its sender and the bot see is answered the same way on every send path, and that the
// answer goes to their direct chat when Teams refuses that.
func TestTeamsTargeted(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := &fake{key: key, uploaded: map[string][]byte{}}
	server := httptest.NewServer(api)
	defer server.Close()
	service := server.URL + "/teams/"
	cfg := gatewaytest.Config(t, teamsconfig.Register, map[string]any{teamsconfig.ClientID: "APP", teamsconfig.ClientSecret: "SECRET",
		teamsconfig.TenantID: "TENANT", teamsconfig.WebhookListen: "127.0.0.1:0", teamsconfig.LoginURL: server.URL,
		teamsconfig.KeysURL: server.URL + "/keys", teamsconfig.ServiceURL: service, teamsconfig.GraphURL: server.URL + "/graph"})
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	b, ctx := conn.(*bot), context.Background()
	b.Menu(ctx, []gateway.Command{{Name: "help"}})
	token, err := wire.Sign(wire.Claims{"iss": "https://api.botframework.com", "aud": "APP", "serviceurl": service,
		"exp": time.Now().Add(time.Hour).Unix()}, key, "k1")
	if err != nil {
		t.Fatal(err)
	}
	post := func(activity map[string]any) {
		activity["serviceUrl"], activity["from"] = service, map[string]any{"id": "29:ada", "name": "Ada"}
		data, _ := json.Marshal(activity)
		request, _ := http.NewRequest(http.MethodPost, "http://"+b.address+"/api/messages", bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
	}
	only := map[string]any{"id": "28:APP", "name": "Ice", "isTargeted": true}
	channel := map[string]any{"id": "19:chan@thread.tacv2;messageid=1700", "conversationType": "channel"}
	post(map[string]any{"type": "message", "id": "1700", "text": "help", "recipient": only, "conversation": channel})
	got := heard.Next(t)
	if got.Text != "/help" || !got.Mentioned || got.Chat.ID != "19:chan@thread.tacv2" || got.Chat.Thread != "~29:ada" || !b.Secluded(got.Chat) ||
		b.Introduce(got.Chat) == "" {
		t.Fatalf("targeted message = %+v", got)
	}
	sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "Sure", Reply: got.ID, Buttons: [][]gateway.Button{{{Label: "Yes", Data: "ap:1:once"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Edit(ctx, got.Chat, sent.ID(), gateway.Outgoing{Text: "Done"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Typing(ctx, got.Chat); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, got.Chat, sent.ID()); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	first, asked := api.posted[0], api.asked
	if to, _ := first["recipient"].(map[string]any); to["id"] != "29:ada" || first["replyToId"] != nil {
		t.Errorf("targeted answer = %v", first)
	}
	if about := first["entities"].([]any)[0].(map[string]any); about["type"] != "targetedMessageInfo" || about["messageId"] != "1700" {
		t.Errorf("targeted answer entities = %v", first["entities"])
	}
	if len(api.posted) != 1 || api.edited[0]["recipient"] != nil {
		t.Errorf("posted %v, edited %v", api.posted, api.edited)
	}
	for method, want := range map[string]string{http.MethodPost: "/activities", http.MethodPut: "/activities/" + sent.ID(),
		http.MethodDelete: "/activities/" + sent.ID()} {
		if len(asked[method]) != 1 || !strings.HasSuffix(asked[method][0], want+"?isTargetedActivity=true") || strings.Contains(asked[method][0], "messageid") {
			t.Errorf("%s requests = %v", method, asked[method])
		}
	}
	api.mu.Unlock()
	// A button on a targeted card stays in the place, also when the press itself is not marked as targeted.
	post(map[string]any{"type": "message", "id": "p1", "replyToId": sent.ID(), "recipient": map[string]any{"id": "28:APP"}, "conversation": channel,
		"value": map[string]any{"icebath": "ap:1:once", "private": true}})
	if press := heard.Next(t); press.Press == nil || press.Chat.Thread != "~29:ada" {
		t.Errorf("press on a targeted card = %+v", press)
	}

	// A file is offered in the direct chat, and a message in the place tells the user where the file is.
	report := filepath.Join(t.TempDir(), "report.pdf")
	os.WriteFile(report, []byte("%PDF"), 0o600)
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}}); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	if last := len(api.paths) - 1; api.paths[last-1] != "/teams/v3/conversations/a:opened/activities" ||
		!strings.Contains(api.posted[last]["text"].(string), "report.pdf") || api.posted[last]["recipient"] == nil || len(api.uploaded) != 0 {
		t.Errorf("file for one person went to %v: %v", api.paths, api.posted)
	}
	// When Teams refuses targeted messages, the answer goes to the direct chat and never to the channel.
	before := len(api.posted)
	api.refuse = func(address string, _ map[string]any) int {
		if strings.HasSuffix(address, targeted) {
			return http.StatusForbidden
		}
		return 0
	}
	api.mu.Unlock()
	moved, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "Only for you", Reply: "1700"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Edit(ctx, got.Chat, moved.ID(), gateway.Outgoing{Text: "Only for you, Ada"}); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	if len(api.posted) != before+1 || api.paths[before] != "/teams/v3/conversations/a:opened/activities" || api.posted[before]["recipient"] != nil {
		t.Errorf("fallback went to %v: %v", api.paths[before:], api.posted[before:])
	}
	if puts := api.asked[http.MethodPut]; !strings.HasSuffix(puts[len(puts)-1], "/a:opened/activities/"+moved.ID()) {
		t.Errorf("the fallback edit went to %v", puts)
	}
	api.refuse = nil
	api.mu.Unlock()
	// A notice for one person in a group is targeted too.
	if _, err := b.Send(ctx, gateway.Chat{ID: "19:group@thread.v2", Kind: gateway.Group}, gateway.Outgoing{Text: "Not allowed", Reply: "1701",
		Private: true, To: gateway.Person{ID: "11111111-1111-1111-1111-111111111111", Aliases: []string{"29:ada"}}}); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	last, posts := api.posted[len(api.posted)-1], api.asked[http.MethodPost]
	if to, _ := last["recipient"].(map[string]any); to["id"] != "29:ada" || last["entities"] != nil ||
		!strings.HasSuffix(posts[len(posts)-1], "/activities"+targeted) {
		t.Errorf("notice for one person = %v to %v", last, posts)
	}
}

// TestTeamsManifest verifies the command lists of the app manifest with and without the / menu.
func TestTeamsManifest(t *testing.T) {
	commands := []appCommand{{Title: "/help", About: "Show help"}}
	with := manifestOf("ID", map[string]string{optionSlash: slashOn}, commands)
	if bot := with.Bots[0]; with.Manifest != "1.29" || !strings.Contains(with.Schema, "/v1.29/") || !bot.Targeted || len(bot.Commands) != 3 ||
		bot.Commands[0].Triggers != nil || bot.Commands[0].Commands[0].Title != "/help" || len(bot.Commands[1].Triggers) != 2 ||
		bot.Commands[2].Commands[0] != (appCommand{Title: "help", About: "Show help", Kind: "prompt", Prompt: "/help"}) {
		t.Errorf("manifest with the / menu = %+v", with)
	}
	without := manifestOf("ID", map[string]string{optionSlash: slashOff}, commands)
	if bot := without.Bots[0]; without.Manifest != "1.24" || bot.Targeted || len(bot.Commands) != 3 || bot.Commands[1].Triggers != nil ||
		bot.Commands[1].Commands[0] != commands[0] {
		t.Errorf("manifest without the / menu = %+v", without)
	}
}

func TestTeamsSecretRefused(t *testing.T) {
	server := httptest.NewServer(&fake{uploaded: map[string][]byte{}})
	defer server.Close()
	cfg := gatewaytest.Config(t, teamsconfig.Register, map[string]any{teamsconfig.ClientID: "APP", teamsconfig.ClientSecret: "WRONG",
		teamsconfig.WebhookListen: "127.0.0.1:0", teamsconfig.LoginURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "Invalid client secret") {
		t.Errorf("Connect with bad secret = %v", err)
	}
}

func TestTeamsAddresses(t *testing.T) {
	platform := gatewaytest.Platform(t, Register)
	for address, want := range map[string]gateway.Chat{"19:chan@thread.tacv2": {ID: "19:chan@thread.tacv2"}, "a:1xyz": {ID: "a:1xyz"},
		"19:chan@thread.tacv2:~29:1a-B_c":      {ID: "19:chan@thread.tacv2", Thread: "~29:1a-B_c"},
		"19:chan@thread.tacv2:17~29:1a-B_c":    {ID: "19:chan@thread.tacv2", Thread: "17~29:1a-B_c"},
		"19:chan@thread.tacv2:1700000000001":   {ID: "19:chan@thread.tacv2", Thread: "1700000000001"},
		"11111111-1111-1111-1111-111111111111": {ID: "11111111-1111-1111-1111-111111111111"}} {
		if got := platform.Address(address); got != want {
			t.Errorf("Address(%q) = %+v, want %+v", address, got, want)
		}
	}
}

// TestTeamsPatterns verifies button style hints, the object ID shape that opens a 1:1 chat, and the file ID read from an ETag.
func TestTeamsPatterns(t *testing.T) {
	if looks := styles(); len(looks) != 3 || looks[gateway.ButtonGo] != "positive" || looks[gateway.ButtonMain] != "positive" ||
		looks[gateway.ButtonStop] != "destructive" {
		t.Errorf("styles() = %v", looks)
	}
	for id, want := range map[string]bool{"11111111-aaaa-BBBB-1111-111111111111": true, "29:ada": false,
		"11111111-1111-1111-1111-11111111111": false, "x11111111-1111-1111-1111-111111111111": false} {
		if got := objectID().MatchString(id); got != want {
			t.Errorf("objectID matches %q = %t, want %t", id, got, want)
		}
	}
	if got := itemID().FindString(`"{11111111-2222-3333-4444-555555555555},2"`); got != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("itemID in an ETag = %q", got)
	}
}

// TestTeamsMaterial verifies the Teams bot's setup material. It has only steps until the application ID is set. After that it also has an
// app package and the manifest beside it. The package contains the manifest and both icons. A list has at most 12 commands, the app asks
// for access to every message only when the profile answers without a mention, the manifest has the page addresses Teams requires, and the
// profile's secrets never appear.
func TestTeamsMaterial(t *testing.T) {
	setup := gatewaytest.Material(t, Register, teamsconfig.Register, map[string]any{teamsconfig.ClientSecret: "hidden-secret",
		teamsconfig.WebhookListen: "127.0.0.1:3978"}, gatewaytest.Numbered(15)...)
	made := setup.Made("teams", map[string]string{gateway.PublicAddress: "https://bot.example.com"})
	if len(made.Files) > 0 || len(made.Commands) > 0 || !gatewaytest.Said(made, "ask for this setup again") ||
		!gatewaytest.Said(made, "set Messaging endpoint to https://bot.example.com/api/messages.") ||
		!gatewaytest.Said(made, "to http://127.0.0.1:3978/api/messages through your tunnel or proxy") {
		t.Errorf("material without an application ID = %+v, want the steps alone with the bot's address", made)
	}
	gatewaytest.Secretless(t, made, "hidden-secret")

	const id = "11111111-2222-3333-4444-555555555555"
	setup.Set(teamsconfig.ClientID, id)
	parsed := func(made gateway.Prepared) appManifest {
		t.Helper()
		if len(made.Files) != 2 || made.Files[0].Name != "teams-app.zip" || made.Files[0].Type != "application/zip" ||
			made.Files[1].Name != "teams-manifest.json" || made.Files[1].Type != "application/json" {
			t.Fatalf("files = %+v, want the app package and its manifest", made.Files)
		}
		packed, err := zip.NewReader(bytes.NewReader(made.Files[0].Data), int64(len(made.Files[0].Data)))
		if err != nil {
			t.Fatalf("the app package is not an archive: %v", err)
		}
		if inner, err := fs.ReadFile(packed, "manifest.json"); err != nil || !bytes.Equal(inner, made.Files[1].Data) || len(packed.File) != 3 {
			t.Errorf("the package has %d files and the manifest %q, %v, want the manifest and two icons", len(packed.File), inner, err)
		}
		for name, size := range map[string]int{"color.png": 192, "outline.png": 32} {
			drawn, err := fs.ReadFile(packed, name)
			if err != nil {
				t.Fatal(err)
			}
			if icon, err := png.DecodeConfig(bytes.NewReader(drawn)); err != nil || icon.Width != size || icon.Height != size {
				t.Errorf("%s = %+v, %v, want a PNG %d pixels wide and high", name, icon, err, size)
			}
		}
		var manifest appManifest
		if err := json.Unmarshal(made.Files[1].Data, &manifest); err != nil {
			t.Fatalf("the manifest does not parse: %v", err)
		}
		return manifest
	}
	made = setup.Made("teams", map[string]string{optionName: strings.Repeat("n", 40), optionPrivacy: "https://example.com/privacy",
		optionWebsite: "https://example.com", optionVersion: "1.2.0"})
	manifest := parsed(made)
	if manifest.ID != id || manifest.Version != "1.2.0" || len(manifest.Name.Short) != shortName || len(manifest.Name.Full) != 40 ||
		manifest.Description.Full != manifest.Description.Short || manifest.Developer.Privacy != "https://example.com/privacy" ||
		manifest.Developer.Terms != "https://example.com" || manifest.Application != nil || manifest.Authorization != nil {
		t.Errorf("manifest = %+v, want the options in the lengths Teams takes and no access to every message", manifest)
	}
	if len(manifest.Bots) != 1 || manifest.Bots[0].ID != id || len(manifest.Bots[0].Commands) != 3 {
		t.Fatalf("bots = %+v, want a single bot with a command list for each scope", manifest.Bots)
	}
	for _, list := range manifest.Bots[0].Commands {
		if len(list.Commands) != mostCommands {
			t.Errorf("the list for %v has %d commands, want 12", list.Scopes, len(list.Commands))
		}
	}
	// Beside the last three, the commands the gateway answers itself are left out: whoami, new and reset.
	if why := gatewaytest.LeftOut(made, "cmd013"); len(made.Commands) != 12 || len(made.LeftOut) != 6 ||
		!strings.Contains(why, "at most 12 commands") || gatewaytest.LeftOut(made, "cmd012") != "" {
		t.Errorf("%d commands listed and %+v left out, want the first 12 listed", len(made.Commands), made.LeftOut)
	}
	if !gatewaytest.Said(made, "set Slash menu to off") || gatewaytest.Said(made, "asks for consent") {
		t.Errorf("steps = %q, want the one for the slash menu and none for consent", made.Steps)
	}
	gatewaytest.Secretless(t, made, "hidden-secret")

	setup.Set(accessconfig.Of(teamsconfig.Key, accessconfig.RequireMention), false)
	made = setup.Made("teams", map[string]string{optionSlash: slashOff})
	manifest = parsed(made)
	if manifest.Manifest != plainManifest || manifest.Application == nil || manifest.Application.ID != id || manifest.Authorization == nil ||
		len(manifest.Authorization.Permissions.Resource) != 2 {
		t.Errorf("manifest for a bot that answers without a mention = %+v, want access to every message", manifest)
	}
	if gatewaytest.Said(made, "set Slash menu to off") || !gatewaytest.Said(made, "asks for consent") {
		t.Errorf("steps = %q, want the one for consent and none for the slash menu", made.Steps)
	}
	if why := setup.Refused("teams", map[string]string{optionVersion: "1.2"}); !strings.Contains(why, "semantic version") {
		t.Errorf("version 1.2 is refused with %q, want the form a version has", why)
	}
}

// connected connects a Teams bot to a new fake service.
func connected(t *testing.T) (*fake, *bot) {
	t.Helper()
	api := &fake{uploaded: map[string][]byte{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	cfg := gatewaytest.Config(t, teamsconfig.Register, map[string]any{teamsconfig.ClientID: "APP", teamsconfig.ClientSecret: "SECRET",
		teamsconfig.TenantID: "TENANT", teamsconfig.WebhookListen: "127.0.0.1:0", teamsconfig.LoginURL: server.URL,
		teamsconfig.KeysURL: server.URL + "/keys", teamsconfig.ServiceURL: server.URL + "/teams/", teamsconfig.GraphURL: server.URL + "/graph"})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return api, conn.(*bot)
}

// refusing answers the requests about activities with the status refuse returns, or takes them when it returns 0.
func (f *fake) refusing(refuse func(address string, body map[string]any) int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = refuse
}

// TestTeamsMentionee verifies that a member is found by directory ID, Teams ID, name, email address and sign-in name on any member page,
// that a thread and a place one person sees have the members of their channel, that a name two members share finds nobody, that a
// conversation the bot cannot read is refused, and that a mention puts the Teams ID in an escaped tag.
func TestTeamsMentionee(t *testing.T) {
	api, b := connected(t)
	const ada, bob = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	api.mu.Lock()
	api.members = map[string]string{"": `{"members":[{"id":"29:ada","aadObjectId":"` + ada + `","name":"Ada","email":"ada@contoso.com",` +
		`"userPrincipalName":"alove@contoso.com"},{"id":"29:sam1","name":"Sam"}],"continuationToken":"more"}`,
		"more": `{"members":[{"id":"29:bob","aadObjectId":"` + bob + `","name":"Bob Stone"},{"id":"29:sam2","name":"Sam"}]}`}
	api.mu.Unlock()
	const channel = "19:chan@thread.tacv2"
	for _, thread := range []string{"", "1700", "1700~29:ada"} {
		chat := gateway.Chat{ID: channel, Kind: gateway.Channel, Thread: thread}
		for who, want := range map[string]string{ada: ada, "29:ada": ada, "@ada": ada, "Ada@Contoso.com": ada, "alove@contoso.com": ada, "bob stone": bob,
			"29:sam2": "29:sam2", "Sam": "", "Cy": ""} {
			if person, err := b.Mentionee(t.Context(), chat, who); err != nil || person.ID != want {
				t.Errorf("Mentionee(%q) in thread %q = %+v, %v, want %q", who, thread, person, err, want)
			}
		}
	}
	api.mu.Lock()
	for _, asked := range api.rosters {
		if asked != channel {
			t.Errorf("members were asked for in %q, want the channel itself", asked)
		}
	}
	api.members = nil
	api.mu.Unlock()
	person, err := b.Mentionee(t.Context(), gateway.Chat{ID: channel}, "Ada")
	if _, refused := errors.AsType[*gateway.Refusal](err); !refused || person.ID != "" {
		t.Errorf("Mentionee in a conversation the bot cannot read = %+v, %v, want the refusal", person, err)
	}

	text, entities := mentioned("@Ada and @Bob", []gateway.Mention{{Person: gateway.Person{ID: ada, Name: "Ada <A>", Aliases: []string{"29:ada", "ada"}},
		Text: "@Ada"}, {Person: gateway.Person{ID: bob}, Text: "@Bob"}})
	if text != "<at>Ada &lt;A&gt;</at> and <at>"+bob+"</at>" || len(entities) != 2 || entities[0]["text"] != "<at>Ada &lt;A&gt;</at>" {
		t.Fatalf("mentioned = %q with %v, want a tag and an entity for each person", text, entities)
	}
	if who := entities[0]["mentioned"].(map[string]string); who["id"] != "29:ada" || who["name"] != "Ada <A>" {
		t.Errorf("entity for Ada = %v, want the Teams ID and the plain name", who)
	}
	if who := entities[1]["mentioned"].(map[string]string); who["id"] != bob || who["name"] != bob {
		t.Errorf("entity for someone known only by ID = %v, want the ID", who)
	}
}

// TestTeamsPrivatePlaces verifies which ID a targeted message takes, that a message is in the chat it was sent to until it is known to be
// elsewhere, that only the bot's messages are remembered, and that a place is forgotten with its message.
func TestTeamsPrivatePlaces(t *testing.T) {
	const object = "11111111-1111-1111-1111-111111111111"
	for _, c := range []struct {
		person gateway.Person
		want   string
	}{
		{gateway.Person{ID: object, Aliases: []string{"ada", "29:ada"}}, "29:ada"},
		{gateway.Person{ID: "29:bob", Aliases: []string{"29:other"}}, "29:bob"},
		{gateway.Person{ID: object, Aliases: []string{"ada"}}, object},
		{gateway.Person{ID: "Ada", Name: "29:not an ID", Aliases: []string{"ada@contoso.com"}}, ""},
		{gateway.Person{}, ""},
	} {
		if got := teamsID(c.person); got != c.want {
			t.Errorf("teamsID(%+v) = %q, want %q", c.person, got, c.want)
		}
	}

	api, b := connected(t)
	crew, own := gateway.Chat{ID: "19:group@thread.v2", Kind: gateway.Group}, gateway.Chat{ID: "29:ada", Kind: gateway.Direct}
	if where := b.whereabouts(crew, "unknown"); where.at != crew || where.from != crew {
		t.Errorf("whereabouts for an unknown message = %+v, want the given chat", where)
	}
	b.place("someone-elses", placed{at: own, from: crew})
	if where := b.whereabouts(crew, "someone-elses"); where.at != crew {
		t.Errorf("whereabouts for a message the bot did not send = %+v, want it not remembered", where)
	}
	// Have a message count as one the bot sent, and fill up what it remembers behind it.
	b.mu.Lock()
	b.sent["first"], b.sends = true, append(b.sends, "first")
	b.mu.Unlock()
	b.place("first", placed{at: own, from: crew})
	if where := b.whereabouts(own, "first"); where.at != own || where.from != crew {
		t.Errorf("whereabouts for a message that moved to a direct chat = %+v, want both places", where)
	}
	b.mu.Lock()
	for len(b.sends) < mostSent {
		b.sends = append(b.sends, "filler")
	}
	b.mu.Unlock()
	if _, err := b.Send(t.Context(), crew, gateway.Outgoing{Text: "one more"}); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	_, kept := b.placed["first"]
	b.mu.Unlock()
	if kept {
		t.Error("the place of a message is still remembered after the message was forgotten")
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.posted) != 1 {
		t.Errorf("posted %v, want one message", api.posted)
	}
}

// TestTeamsWhisperGivesWayAStepAtATime verifies that a targeted message Teams refuses goes out without the message it answers, then without
// its thread, still to the one person, that it keeps its mentions, and that an outage is an error which sends nothing to anybody.
func TestTeamsWhisperGivesWayAStepAtATime(t *testing.T) {
	api, b := connected(t)
	api.refusing(func(address string, body map[string]any) int {
		entities, _ := body["entities"].([]any)
		for _, entity := range entities {
			if entity.(map[string]any)["type"] == "targetedMessageInfo" {
				return http.StatusBadRequest
			}
		}
		if strings.Contains(address, "messageid") {
			return http.StatusNotFound
		}
		return 0
	})
	place := gateway.Chat{ID: "19:chan@thread.tacv2", Kind: gateway.Channel, Thread: "1700~29:ada"}
	sent, err := b.Send(t.Context(), place, gateway.Outgoing{Text: "Hi @Ada", Reply: "1699",
		Mentions: []gateway.Mention{{Person: gateway.Person{ID: "29:ada", Name: "Ada"}, Text: "@Ada"}}})
	if err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	tried := api.asked[http.MethodPost]
	if len(tried) != 3 || !strings.Contains(tried[0], "messageid") || !strings.Contains(tried[1], "messageid") || strings.Contains(tried[2], "messageid") {
		t.Errorf("tried %q, want the thread twice and then the channel", tried)
	}
	for _, address := range tried {
		if !strings.HasSuffix(address, targeted) {
			t.Errorf("asked %s, want every try kept to one person", address)
		}
	}
	if len(api.posted) != 1 {
		t.Fatalf("posted %v, want one message", api.posted)
	}
	entities, _ := api.posted[0]["entities"].([]any)
	if to, _ := api.posted[0]["recipient"].(map[string]any); to["id"] != "29:ada" || len(entities) != 1 || entities[0].(map[string]any)["type"] != "mention" {
		t.Errorf("posted %v, want one message to Ada with only the mention", api.posted[0])
	}
	api.mu.Unlock()
	if where := b.whereabouts(place, sent.ID()); where.at != (gateway.Chat{ID: place.ID, Kind: place.Kind, Thread: "~29:ada"}) || where.from != place {
		t.Errorf("whereabouts = %+v, want it outside the thread and belonging to %+v", where, place)
	}

	api.refusing(func(string, map[string]any) int { return http.StatusBadGateway })
	_, err = b.Send(t.Context(), place, gateway.Outgoing{Text: "Only for you"})
	if _, refused := errors.AsType[*gateway.Refusal](err); err == nil || refused {
		t.Errorf("Send while Teams is down = %v, want an error that can be tried again", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if after := api.asked[http.MethodPost]; len(after) != 4 || len(api.posted) != 1 {
		t.Errorf("an outage led to %q, want one try and nothing posted", after)
	}
}

// TestTeamsPrivateMessageWithNowhereToGo verifies that a message for one person is an error and never reaches the others when Teams refuses
// both its targeted form and the direct chat, and that the place counts as gone only when the direct chat is gone.
func TestTeamsPrivateMessageWithNowhereToGo(t *testing.T) {
	api, b := connected(t)
	place := gateway.Chat{ID: "19:group@thread.v2", Kind: gateway.Group, Thread: "~29:ada"}
	for status, gone := range map[int]bool{http.StatusForbidden: true, http.StatusNotFound: true, http.StatusBadRequest: false} {
		api.refusing(func(address string, _ map[string]any) int {
			if strings.HasSuffix(address, targeted) {
				return http.StatusForbidden
			}
			return status
		})
		_, err := b.Send(t.Context(), place, gateway.Outgoing{Text: "Only for you", Reply: "1700"})
		if refused, ok := errors.AsType[*gateway.Refusal](err); !ok || refused.Gone != gone {
			t.Errorf("Send with the own chat refused with %d = %v, want a refusal and the chat gone %t", status, err, gone)
		}
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.posted) != 0 {
		t.Errorf("posted %v, want nothing", api.posted)
	}
	for _, address := range api.asked[http.MethodPost] {
		if !strings.HasSuffix(address, targeted) && !strings.Contains(address, "/a:opened/") {
			t.Errorf("asked %s, want nothing sent to everyone in the group", address)
		}
	}
}

// TestTeamsHandsAFileToOnePerson verifies that a file for one person is refused when their direct chat does not take messages, that the
// refusal explains how to add the app, and that no offer or copy of the file is left. It also verifies that an outage can be tried again,
// that the file still counts as sent when the message in the place fails, and that the offer belongs to the place.
func TestTeamsHandsAFileToOnePerson(t *testing.T) {
	api, b := connected(t)
	place := gateway.Chat{ID: "19:chan@thread.tacv2", Kind: gateway.Channel, Thread: "~29:ada"}
	report := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(report, []byte("%PDF"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}}
	for _, status := range []int{http.StatusForbidden, http.StatusBadGateway} {
		api.refusing(func(string, map[string]any) int { return status })
		_, err := b.Send(t.Context(), place, file)
		refused, final := errors.AsType[*gateway.Refusal](err)
		switch {
		case status == http.StatusBadGateway:
			if err == nil || final {
				t.Errorf("Send with a file while Teams is down = %v, want an error that can be tried again", err)
			}
		case !final || refused.Gone || !strings.Contains(err.Error(), "Add the app for yourself in Teams"):
			t.Errorf("Send with a file to a closed chat = %v, want how to add the app", err)
		}
		b.mu.Lock()
		offered := len(b.offers)
		b.mu.Unlock()
		if left, _ := os.ReadDir(b.outbox()); offered != 0 || len(left) != 0 {
			t.Errorf("after a refused file %d offers and %d copies are left, want 0", offered, len(left))
		}
	}

	api.refusing(func(address string, _ map[string]any) int {
		if strings.HasSuffix(address, targeted) {
			return http.StatusBadGateway
		}
		return 0
	})
	sent, err := b.Send(t.Context(), place, file)
	if err != nil {
		t.Fatalf("Send when the message in the place fails = %v, want the file sent", err)
	}
	if where := b.whereabouts(place, sent.ID()); where.at != (gateway.Chat{ID: "29:ada", Kind: gateway.Direct}) || where.from != place {
		t.Errorf("whereabouts for the offer = %+v, want it in the direct chat and belonging to %+v", where, place)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.posted) != 1 || api.paths[0] != "/teams/v3/conversations/a:opened/activities" || len(api.uploaded) != 0 {
		t.Errorf("the file went to %v and uploads %v, want one offer in the direct chat", api.paths, api.uploaded)
	}
}
