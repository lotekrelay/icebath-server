package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// memberID matches the user ID that QQ creates for one bot, guildID matches a user ID in a guild, and mentionTag matches a mention in QQ's
// notation.
var (
	memberID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9A-Za-z]{32}$`) })
	guildID  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9]{5,}$`) })

	mentionTag = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^<(?:@!?|qqbot-at-user id=")(\w+)(?:" ?/)?>$`) })
)

// Mentionee looks up who, which is an ID or a mention in QQ's notation. In a guild channel it checks the ID against the guild. QQ does not
// let a bot list people by name, so a name finds only the people who wrote in the chat.
func (b *bot) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSpace(who)
	if found := mentionTag().FindStringSubmatch(who); found != nil {
		who = found[1]
	}
	who = strings.TrimPrefix(who, "@")
	switch {
	case strings.HasSuffix(chat.ID, inGroup) && memberID().MatchString(who):
		return gateway.Person{ID: who, Name: who}, nil
	case strings.HasSuffix(chat.ID, inChannel) && chat.Scope != "" && guildID().MatchString(who):
		var found struct {
			Nick string `json:"nick"`
			User struct {
				ID   string `json:"id"`
				Name string `json:"username"`
			} `json:"user"`
		}
		err := b.call(ctx, http.MethodGet, "/guilds/"+url.PathEscape(chat.Scope)+"/members/"+url.PathEscape(who), nil, &found)
		if refused, ok := errors.AsType[*refusal](err); ok && refused.Status/100 == 4 && refused.Status != http.StatusTooManyRequests {
			return gateway.Person{}, nil
		}
		if err != nil {
			return gateway.Person{}, err
		}
		return gateway.Person{ID: found.User.ID, Name: strs.Filled(found.Nick, found.User.Name)}, nil
	}
	return gateway.Person{}, nil
}

// mentioned writes the mentions in text the way QQ reads them: in group Markdown, and in every guild channel message.
func mentioned(chat gateway.Chat, text string, mentions []gateway.Mention) string {
	if chat.Kind == gateway.Direct {
		return text
	}
	return gateway.Mentioned(text, mentions, func(person gateway.Person) string { return `<qqbot-at-user id="` + person.ID + `" />` })
}
