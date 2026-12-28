package gateway

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
)

// username matches a Telegram @username.
var username = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^@[A-Za-z][A-Za-z0-9_]{3,31}$`) })

// Mentionee looks up who, which is a user ID in the chat, an admin's name, or an @username. Bots cannot look up a username, and Telegram
// itself turns an @username in a message into a mention.
func (b *bot) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSpace(who)
	if number, err := strconv.ParseInt(who, 10, 64); err == nil && number > 0 {
		var found struct {
			Status string `json:"status"`
			// Whether a restricted user is in the chat
			Member bool  `json:"is_member"`
			User   *user `json:"user"`
		}
		err := b.call(ctx, "getChatMember", map[string]any{"chat_id": b.target(chat.ID), "user_id": number}, &found)
		if refused, ok := errors.AsType[*failure](err); ok && refused.Code == http.StatusBadRequest {
			return gateway.Person{}, nil
		}
		// Telegram also returns people who left the chat or were banned from it.
		if err != nil || found.Status == "left" || found.Status == "kicked" || found.Status == "restricted" && !found.Member {
			return gateway.Person{}, settled(err)
		}
		return found.User.person(), nil
	}
	var unasked error
	if chat.Kind != gateway.Direct {
		var admins []struct {
			User *user `json:"user"`
		}
		// Telegram does not list admins for a private chat or for a chat that hides them, so only the username can match there.
		err := b.call(ctx, "getChatAdministrators", map[string]any{"chat_id": b.target(chat.ID)}, &admins)
		if refused, ok := errors.AsType[*failure](err); !ok || refused.Code != http.StatusBadRequest && refused.Code != http.StatusForbidden {
			unasked = err
		}
		if err == nil {
			people := make([]gateway.Person, len(admins))
			for i, admin := range admins {
				people[i] = admin.User.person()
			}
			if found := gateway.Matching(people, who); found.ID != "" {
				return found, nil
			}
		}
	}
	if username().MatchString(who) {
		return gateway.Person{ID: who, Name: strings.TrimPrefix(who, "@"), Aliases: []string{who}}, nil
	}
	return gateway.Person{}, unasked
}
