package gateway

import (
	"context"
	"errors"
	"strings"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
)

// emailScope lets the app look people up by email address.
const emailScope = "users:read.email"

// errNoEmail tells what an app without emailScope needs.
var errNoEmail = errors.New("The Slack app cannot look people up by email address. Add " + emailScope + " to its bot scopes under OAuth & " +
	"Permissions at https://api.slack.com/apps, and reinstall the app.")

// Mentionee looks up who in chat's workspace. who is a user ID, a mention in Slack's notation, a handle, a display or real name, or an
// email address.
func (a *app) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	w := a.at(chat)
	who = strings.TrimSpace(who)
	if found := tagTarget().FindStringSubmatch(who); found != nil {
		who = found[1]
	}
	if userTarget().MatchString(who) {
		return a.person(w, who), nil
	}
	if at := strings.LastIndexByte(who, '@'); at > 0 {
		found, err := w.api.GetUserByEmailContext(ctx, who)
		if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok {
			switch refused.Err {
			case "users_not_found":
				return gateway.Person{}, nil
			case "missing_scope":
				return gateway.Person{}, gateway.Refuse(errNoEmail)
			}
		}
		if err != nil {
			return gateway.Person{}, settled(err)
		}
		return a.person(w, found.ID), nil
	}
	id, err := a.handled(ctx, w, who)
	if _, unclear := errors.AsType[*gateway.Refusal](err); unclear {
		return gateway.Person{}, nil
	}
	if err != nil {
		return gateway.Person{}, settled(err)
	}
	return a.person(w, id), nil
}
