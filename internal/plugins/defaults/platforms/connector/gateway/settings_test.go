package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath-server/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	connectorconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/connector/wire"
)

// TestBotTableReadsEitherSpelling verifies that the shared bot table reads the connector's camelCase fields (botId, waNumber) the same
// as the snake_case ones, so every fronted chat app announces its bot ID.
func TestBotTableReadsEitherSpelling(t *testing.T) {
	cfg := gatewaytest.Config(t, connectorconfig.Register, map[string]any{
		connectorconfig.Platforms: []string{"discord", "whatsapp", "telegram"},
		connectorconfig.Bots: map[string]any{
			"discord":  map[string]any{"botId": "bot-111"},
			"whatsapp": map[string]any{"botId": "bot-222", "waNumber": "+1 555 0100"},
			"telegram": map[string]any{"bot_id": "bot-333", "username": "@ice_bot", "phone": ""},
		},
	})
	s := read(cfg)
	want := map[string]wire.Bot{
		"discord":  {ID: "bot-111"},
		"whatsapp": {ID: "bot-222", Phone: "+1 555 0100"},
		"telegram": {ID: "bot-333", Username: "@ice_bot"},
	}
	for platform, bot := range want {
		if s.bots[platform] != bot {
			t.Errorf("bot for %s = %+v, want %+v", platform, s.bots[platform], bot)
		}
	}
	announced := []wire.Identity{{Platform: "discord", Bot: "bot-111"}, {Platform: "whatsapp", Bot: "bot-222"},
		{Platform: "telegram", Bot: "bot-333"}}
	if !slices.Equal(s.identities, announced) {
		t.Errorf("identities = %+v, want %+v", s.identities, announced)
	}
}

// TestRelevanceKeepsTheMentionGate verifies that declaring mention-free chats or bot admission keeps group mention gating on unless
// the operator turned it off, and that nothing configured declares nothing.
func TestRelevanceKeepsTheMentionGate(t *testing.T) {
	key := func(name string) string { return accessconfig.Of(connectorconfig.Key, name) }
	if got := relevance(gatewaytest.Config(t, connectorconfig.Register, nil), "discord", 1); got != nil {
		t.Errorf("relevance with nothing configured = %+v, want nil", got)
	}
	for name, values := range map[string]map[string]any{
		"free chats": {key(accessconfig.FreeChats): []string{"discord/chan-1"}},
		"bots":       {key(accessconfig.AllowBots): accessconfig.BotsMentions},
	} {
		got := relevance(gatewaytest.Config(t, connectorconfig.Register, values), "discord", 1)
		if got == nil || !got.RequireAddress {
			t.Errorf("relevance with %s = %+v, want mentions required", name, got)
		}
	}
	got := relevance(gatewaytest.Config(t, connectorconfig.Register, map[string]any{key(accessconfig.RequireMention): false,
		key(accessconfig.FreeChats): []string{"discord/chan-1"}}), "discord", 1)
	if got == nil || got.RequireAddress || !slices.Equal(got.FreeScopes, []string{"chan-1"}) {
		t.Errorf("relevance with mentions turned off = %+v, want no mention gate", got)
	}
}

// TestLinkedAccountsAreListedAndRemoved verifies that the connector tells the access host which accounts it links, with the chat app each
// is on and when it was linked, that removing one asks the connector for that account and tells clients, that a refusal says how it
// failed, and that a connector that is off links nobody.
func TestLinkedAccountsAreListedAndRemoved(t *testing.T) {
	var removed []string
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/manage/link-status":
			io.WriteString(w, `{"statuses":[{"platform":"telegram","accounts":[{"platformUserId":"user-1","displayName":"Ann",`+
				`"linkedAt":"2030-01-01T00:00:00Z"}]}]}`)
		case "/manage/unlink":
			var asked struct {
				Platform string `json:"platform"`
				User     string `json:"platformUserId"`
			}
			json.NewDecoder(r.Body).Decode(&asked)
			if asked.User == "refused" {
				http.Error(w, `{}`, http.StatusUnauthorized)
				return
			}
			removed = append(removed, asked.Platform+":"+asked.User)
			io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer relay.Close()
	cfg := gatewaytest.Config(t, connectorconfig.Register, map[string]any{})
	enabled := gatewayconfig.Enabled(connectorconfig.Name)
	for key, value := range map[string]any{connectorconfig.URL: relay.URL, connectorconfig.Platforms: []string{"telegram"},
		connectorconfig.ID: "agent-1", connectorconfig.Secret: "secret-1"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	if err := cfg.Set(enabled, true); err != nil {
		t.Fatal(err)
	}
	changes := hooks.NewChanges()
	var told []string
	defer changes.Listen(func(change hooks.Change) { told = append(told, change.Topic+":"+change.Profile) })()
	var linker access.Linker = Register(&gateway.Registry{}, changes)
	ctx := context.Background()
	people, err := linker.Linked(ctx, cfg)
	if err != nil || len(people) != 1 || people[0].Platform != "telegram" || people[0].User != "user-1" || people[0].Name != "Ann" ||
		!people[0].At.Equal(time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Linked = %+v, %v, want Ann's telegram account", people, err)
	}
	if err := linker.Unlink(ctx, cfg, "telegram", "user-1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"telegram:user-1"}) || !slices.Equal(told, []string{hooks.ChangedPairing + ":" + cfg.Profile()}) {
		t.Errorf("Unlink removed %v and raised %v, want one of each", removed, told)
	}
	var failed *access.LinkError
	if err := linker.Unlink(ctx, cfg, "telegram", "refused"); !errors.As(err, &failed) || failed.Fault != access.LinkForbidden ||
		!strings.Contains(failed.Why, "credentials") {
		t.Errorf("Unlink with refused credentials = %v, want LinkForbidden", err)
	}
	if err := cfg.Set(enabled, false); err != nil {
		t.Fatal(err)
	}
	if people, err := linker.Linked(ctx, cfg); err != nil || len(people) != 0 {
		t.Errorf("Linked with the connector off = %+v, %v, want nobody", people, err)
	}
}
