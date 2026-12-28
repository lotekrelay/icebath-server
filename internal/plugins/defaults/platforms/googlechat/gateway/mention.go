package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/wire"
)

// Mentionee looks up a member of chat's space. who is a user ID, a mention in Google Chat's notation, a name or an email address.
func (a *app) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(who), "<"), ">")
	// An email address finds a member directly. The app gets names only from the member list.
	if strings.LastIndexByte(who, '@') > 0 {
		var found struct {
			Member person `json:"member"`
		}
		address := strings.TrimPrefix(who, "users/")
		err := a.call(ctx, http.MethodGet, a.api+"/v1/"+chat.ID+"/members/"+url.PathEscape(address), nil, &found)
		if refused, ok := errors.AsType[*wire.Error](err); ok && (refused.Status == http.StatusNotFound ||
			refused.Status == http.StatusBadRequest) {
			return gateway.Person{}, nil
		}
		if err != nil {
			return gateway.Person{}, settled(err)
		}
		return from(found.Member), nil
	}
	var people []gateway.Person
	for page := ""; ; {
		var listed struct {
			Members []struct {
				Member person `json:"member"`
			} `json:"memberships"`
			Next string `json:"nextPageToken"`
		}
		if err := a.call(ctx, http.MethodGet, a.api+"/v1/"+chat.ID+"/members?pageSize=1000&pageToken="+url.QueryEscape(page), nil,
			&listed); err != nil {
			return gateway.Person{}, settled(err)
		}
		for _, one := range listed.Members {
			found := from(one.Member)
			found.Aliases = append(found.Aliases, strings.TrimPrefix(found.ID, "users/"))
			people = append(people, found)
		}
		if page = listed.Next; page == "" {
			return gateway.Matching(people, who), nil
		}
	}
}

// mentioned writes the mentions in text the way Google Chat reads them in its own markup syntax, such as <users/123>.
func mentioned(text string, mentions []gateway.Mention) string {
	return gateway.Mentioned(text, mentions, func(person gateway.Person) string {
		if !strings.HasPrefix(person.ID, "users/") {
			return ""
		}
		return "<" + person.ID + ">"
	})
}
