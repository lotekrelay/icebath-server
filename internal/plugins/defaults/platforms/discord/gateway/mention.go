package gateway

import (
	"context"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Discord error codes for a lookup that found nobody: an unknown member, an unknown user, and an invalid ID. noAccess and noRights mean
// that a bot without the Server Members Intent cannot read the member list.
const (
	noMember = 10007
	noUser   = 10013
	badID    = 50035
	noAccess = 50001
	noRights = 50013
)

// searched is how many server members one search or one member list page answers with at most, and pages is how many list pages are read.
const (
	searched = 1000
	pages    = 50
)

// Mentionee looks up who in place's server or direct chat. who is a user ID, a mention in Discord's notation, a username, or a server or
// display name. Discord searches only usernames and server names, so a display name is looked up in the member list, which Discord gives
// only to a bot with the Server Members Intent.
func (b *bot) Mentionee(ctx context.Context, place gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSpace(who)
	if found := called().FindStringSubmatch(who); found != nil && found[0] == who && !strings.HasPrefix(who, "<@&") {
		who = found[1]
	}
	who = strings.TrimPrefix(who, "@")
	server := place.Scope
	channel, err := b.channel(target(place))
	if err == nil {
		server = strs.Filled(server, channel.GuildID)
	}
	if server == "" {
		if err != nil {
			return gateway.Person{}, settled(err)
		}
		var people []gateway.Person
		for _, user := range channel.Recipients {
			people = append(people, b.person(user, nil, false, false))
		}
		return gateway.Matching(people, who), nil
	}
	if numeric(who) {
		member, err := b.session.GuildMember(server, who, discordgo.WithContext(ctx))
		switch rejection(err) {
		case noMember, noUser, badID:
			return gateway.Person{}, nil
		}
		if err != nil {
			return gateway.Person{}, settled(err)
		}
		return b.person(member.User, member, false, false), nil
	}
	members, err := b.session.GuildMembersSearch(server, who, searched, discordgo.WithContext(ctx))
	if err != nil {
		return gateway.Person{}, settled(err)
	}
	people := b.membered(members)
	if found := gateway.Matching(people, who); found.ID != "" {
		return found, nil
	}
	people = nil
	after := ""
	for range pages {
		members, err := b.session.GuildMembers(server, after, searched, discordgo.WithContext(ctx))
		if code := rejection(err); code == noAccess || code == noRights {
			return gateway.Person{}, nil
		}
		if err != nil {
			return gateway.Person{}, settled(err)
		}
		people = append(people, b.membered(members)...)
		if len(members) < searched || members[len(members)-1].User == nil {
			break
		}
		after = members[len(members)-1].User.ID
	}
	return gateway.Matching(people, who), nil
}

// membered returns the people members are, each also under their display name.
func (b *bot) membered(members []*discordgo.Member) []gateway.Person {
	var people []gateway.Person
	for _, member := range members {
		if member.User == nil {
			continue
		}
		person := b.person(member.User, member, false, false)
		person.Aliases = append(person.Aliases, member.User.DisplayName())
		people = append(people, person)
	}
	return people
}
