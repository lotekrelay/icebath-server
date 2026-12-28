package gateway

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
)

// Mentionee returns the member of chat's group who names: a member ID, a nickname or a name in the group. Direct chats have no members.
func (b *bot) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	code, grouped := strings.CutPrefix(chat.ID, group)
	if !grouped {
		return gateway.Person{}, nil
	}
	listed, err := b.listed(ctx, code)
	if err != nil {
		return gateway.Person{}, settled(err)
	}
	var people []gateway.Person
	for _, one := range listed {
		people = append(people, gateway.Person{ID: one.ID, Name: one.Name, Aliases: []string{one.Nick}})
	}
	return gateway.Matching(people, who), nil
}
