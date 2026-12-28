package gateway

import (
	"context"
	"regexp"
	"strings"
	"sync"

	"go.mau.fi/whatsmeow/types"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	whatsappconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// barePhone matches a phone number written with an optional plus and any spaces, parentheses, dots or dashes.
var barePhone = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\+?[0-9\s().-]+$`) })

// Mentionee looks up who, which is a phone number, a participant ID or a participant's name. A phone number or a participant ID does not
// have to be in the chat.
func (d *device) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimPrefix(strings.TrimSpace(who), "@")
	if barePhone().MatchString(who) && digits(who) != "" {
		return person(types.NewJID(digits(who), types.DefaultUserServer), types.NewJID(digits(who), types.DefaultUserServer), ""), nil
	}
	if jid, err := types.ParseJID(who); err == nil && strings.Contains(who, "@") && jid.User != "" && digits(jid.User) == jid.User &&
		(jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer) {
		return person(jid.ToNonAD(), d.number(jid.ToNonAD(), types.JID{}), ""), nil
	}
	people, err := d.participants(ctx, chat)
	if err != nil {
		return gateway.Person{}, err
	}
	return gateway.Matching(people, who), nil
}

// participants returns the people in chat.
func (d *device) participants(ctx context.Context, chat gateway.Chat) ([]gateway.Person, error) {
	jid, err := target(chat)
	if err != nil {
		return nil, err
	}
	if !d.client.IsLoggedIn() {
		return nil, gateway.ErrOffline
	}
	asking, cancel := context.WithTimeout(ctx, d.link.Config.GetDuration(whatsappconfig.SendTimeout))
	defer cancel()
	members := []types.GroupParticipant{{JID: jid}}
	if jid.Server == types.GroupServer {
		group, err := d.client.GetGroupInfo(asking, jid)
		if err != nil {
			return nil, err
		}
		members = group.Participants
	}
	return d.named(asking, members), nil
}

// named returns a gateway.Person for each member, with every name from the linked account's contacts.
func (d *device) named(ctx context.Context, members []types.GroupParticipant) []gateway.Person {
	var out []gateway.Person
	for _, member := range members {
		who := member.JID.ToNonAD()
		found := person(who, d.number(who, member.PhoneNumber.ToNonAD()), "")
		for _, held := range []types.JID{who, member.PhoneNumber.ToNonAD(), member.LID.ToNonAD()} {
			if held.IsEmpty() {
				continue
			}
			if known, err := d.client.Store.Contacts.GetContact(ctx, held); err == nil && known.Found {
				for _, name := range []string{known.FullName, known.FirstName, known.PushName, known.BusinessName} {
					if name != "" {
						found.Aliases = append(found.Aliases, name)
					}
				}
				found.Name = strs.Filled(known.FullName, known.FirstName, known.PushName, known.BusinessName, found.Name)
			}
		}
		out = append(out, found)
	}
	return out
}
