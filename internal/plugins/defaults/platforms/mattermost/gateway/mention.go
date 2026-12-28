package gateway

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// userID matches a Mattermost ID.
var userID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9]{26}$`) })

// Mentionee looks up who in place. who is a user ID, a username, a display name or an email address.
func (b *bot) Mentionee(ctx context.Context, place gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimPrefix(strings.TrimSpace(who), "@")
	if userID().MatchString(who) {
		if found := b.person(who); handle(found) != "" {
			return found, nil
		}
	}
	var found []user
	err := b.call(ctx, http.MethodPost, "/users/search", map[string]any{"term": who, "in_channel_id": place.ID}, &found)
	if err != nil {
		return gateway.Person{}, err
	}
	var people []gateway.Person
	for _, one := range found {
		person := gateway.Person{ID: one.ID, Aliases: []string{"@" + one.Username}, Bot: one.Bot}
		whole := strings.TrimSpace(one.FirstName + " " + one.LastName)
		person.Name = strs.Filled(one.Nickname, whole, one.Username)
		for _, name := range []string{whole, one.Email} {
			if name != "" {
				person.Aliases = append(person.Aliases, name)
			}
		}
		people = append(people, person)
	}
	return gateway.Matching(people, who), nil
}
