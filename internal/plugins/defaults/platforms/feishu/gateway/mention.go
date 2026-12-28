package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Mentionee looks up who, which is a chat member's name or open ID, or anyone's open ID.
func (b *bot) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSpace(who)
	if strings.HasPrefix(who, "ou_") {
		return gateway.Person{ID: who, Name: strs.Filled(b.called(ctx, who), who)}, nil
	}
	// Document comments do not have a member list.
	if _, _, ok := document(chat.ID); ok || !strings.HasPrefix(chat.ID, "oc_") {
		return gateway.Person{}, nil
	}
	var people []gateway.Person
	for page := ""; ; {
		var listed struct {
			Items []struct {
				ID   string `json:"member_id"`
				Name string `json:"name"`
			} `json:"items"`
			Next string `json:"page_token"`
			More bool   `json:"has_more"`
		}
		query := url.Values{"member_id_type": {"open_id"}, "page_size": {"100"}}
		if page != "" {
			query.Set("page_token", page)
		}
		if err := b.call(ctx, http.MethodGet, "/open-apis/im/v1/chats/"+url.PathEscape(chat.ID)+"/members", query, nil, &listed); err != nil {
			return gateway.Person{}, settled(err)
		}
		for _, item := range listed.Items {
			people = append(people, gateway.Person{ID: item.ID, Name: item.Name})
		}
		if page = listed.Next; !listed.More || page == "" {
			return gateway.Matching(people, who), nil
		}
	}
}

// mentioned writes the mentions in Markdown text the way a post reads them.
func mentioned(text string, mentions []gateway.Mention) string {
	return gateway.Mentioned(text, mentions, func(person gateway.Person) string {
		if !strings.HasPrefix(person.ID, "ou_") {
			return ""
		}
		return `<at user_id="` + person.ID + `">` + strings.NewReplacer("<", "", ">", "", "&", "").Replace(person.Name) + "</at>"
	})
}

// cardMentioned writes the mentions in Markdown text the way a card reads them.
func cardMentioned(text string, mentions []gateway.Mention) string {
	return gateway.Mentioned(text, mentions, func(person gateway.Person) string {
		if !strings.HasPrefix(person.ID, "ou_") {
			return ""
		}
		return "<at id=" + person.ID + "></at>"
	})
}
