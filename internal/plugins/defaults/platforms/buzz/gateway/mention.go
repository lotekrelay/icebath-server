package gateway

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
)

// Mentionee returns the member of chat's channel who names: a public key, in either form, or a display name.
func (a *account) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSpace(who)
	if key := person(who); key != "" {
		who = key
	}
	keys, err := a.roster(ctx, chat.ID)
	var people []gateway.Person
	for _, key := range keys {
		people = append(people, gateway.Person{ID: key, Name: a.name(ctx, key), Aliases: []string{npub(key)}})
	}
	if found := gateway.Matching(people, who); found.ID != "" {
		return found, nil
	}
	return gateway.Person{}, settled(err)
}
