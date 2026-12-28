package gateway

import (
	"context"
	"strings"

	"maunium.net/go/mautrix/id"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Mentionee returns the member of place's room who names: a Matrix ID, its local part, or the name the member shows.
func (a *account) Mentionee(ctx context.Context, place gateway.Chat, who string) (gateway.Person, error) {
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	joined, err := a.client.JoinedMembers(asking, id.RoomID(place.ID))
	if err != nil {
		return gateway.Person{}, settled(err)
	}
	var people []gateway.Person
	for user, member := range joined.Joined {
		people = append(people, gateway.Person{ID: string(user), Name: strs.Filled(member.DisplayName, user.Localpart()),
			Aliases: []string{user.Localpart()}})
	}
	return gateway.Matching(people, strings.TrimSpace(who)), nil
}
