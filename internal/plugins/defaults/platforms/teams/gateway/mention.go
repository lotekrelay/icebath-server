package gateway

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Mentionee returns the member of chat who names: a Teams or directory ID, a name, an email address or a sign-in name.
func (b *bot) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	// A thread has the members of its channel.
	chat.Thread = ""
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return gateway.Person{}, err
	}
	var people []gateway.Person
	for next := ""; ; {
		var listed struct {
			Members []struct {
				ID        string `json:"id"`
				Object    string `json:"aadObjectId"`
				Name      string `json:"name"`
				Email     string `json:"email"`
				Principal string `json:"userPrincipalName"`
			} `json:"members"`
			Next string `json:"continuationToken"`
		}
		query := url.Values{"pageSize": {"500"}}
		if next != "" {
			query.Set("continuationToken", next)
		}
		if err := b.call(ctx, b.token, http.MethodGet, service+"v3/conversations/"+url.PathEscape(id)+"/pagedmembers?"+query.Encode(), nil,
			&listed); err != nil {
			return gateway.Person{}, settled(err)
		}
		for _, one := range listed.Members {
			people = append(people, gateway.Person{ID: strs.Filled(one.Object, one.ID), Name: one.Name,
				Aliases: []string{one.ID, one.Email, one.Principal}})
		}
		if next = listed.Next; next == "" {
			return gateway.Matching(people, who), nil
		}
	}
}

// mentioned writes the mentions in text the way Teams reads them, an <at> tag for each with an entity that says who it names.
func mentioned(text string, mentions []gateway.Mention) (string, []map[string]any) {
	var entities []map[string]any
	written := gateway.Mentioned(text, mentions, func(person gateway.Person) string {
		id := person.ID
		for _, alias := range person.Aliases {
			if strings.HasPrefix(alias, "29:") {
				id = alias
			}
		}
		name := strs.Filled(person.Name, person.ID)
		tag := "<at>" + html.EscapeString(name) + "</at>"
		entities = append(entities, map[string]any{"type": "mention", "text": tag, "mentioned": map[string]string{"id": id, "name": name}})
		return tag
	})
	return written, entities
}
