package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// userID matches a LINE user ID.
var userID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^U[0-9a-f]{32}$`) })

// mostMentions is how many people one LINE message may mention.
const mostMentions = 20

// Mentionee looks up a member of place's group. who is a user ID or a display name. LINE lists group members only to verified and premium
// accounts, so other accounts find a name only among the people who wrote in the group.
func (a *account) Mentionee(ctx context.Context, place gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSpace(who)
	kind := "group"
	switch {
	case strings.HasPrefix(place.ID, "R"):
		kind = "room"
	case !strings.HasPrefix(place.ID, "C"):
		return gateway.Person{}, nil
	}
	if userID().MatchString(who) {
		return gateway.Person{ID: who, Name: strs.Filled(a.member(ctx, place.ID, who), who)}, nil
	}
	var people []gateway.Person
	for next := ""; ; {
		var listed struct {
			IDs  []string `json:"memberIds"`
			Next string   `json:"next"`
		}
		path := "/v2/bot/" + kind + "/" + url.PathEscape(place.ID) + "/members/ids"
		if next != "" {
			path += "?start=" + url.QueryEscape(next)
		}
		if err := a.call(ctx, http.MethodGet, path, nil, &listed); err != nil {
			if refused, ok := errors.AsType[*wire.Error](err); ok && refused.Status == http.StatusForbidden {
				return gateway.Person{}, nil
			}
			return gateway.Person{}, err
		}
		for _, id := range listed.IDs {
			if ctx.Err() != nil {
				return gateway.Person{}, ctx.Err()
			}
			people = append(people, gateway.Person{ID: id, Name: a.member(ctx, place.ID, id)})
		}
		if next = listed.Next; next == "" {
			return gateway.Matching(people, who), nil
		}
	}
}

// member returns the display name of the member called user of the group or room place, or "" when LINE does not tell it.
func (a *account) member(ctx context.Context, place, user string) string {
	if strings.HasPrefix(place, "C") {
		return a.called(user, place)
	}
	// Only a room's own profiles give names for members who are not friends with the account.
	var profile struct {
		Name string `json:"displayName"`
	}
	path := "/v2/bot/room/" + url.PathEscape(place) + "/member/" + url.PathEscape(user)
	if err := a.call(ctx, http.MethodGet, path, nil, &profile); err != nil {
		a.link.Log().Debug().Err(err).Msg("Could not read a LINE room member's profile")
		return ""
	}
	return profile.Name
}

// written returns the message that says text, a textV2 message with a substitution for each mention when it holds some.
func written(text string, mentions []gateway.Mention) map[string]any {
	plain := map[string]any{"type": "text", "text": text}
	if len(mentions) == 0 {
		return plain
	}
	braces := strings.NewReplacer("{", "{{", "}", "}}")
	people := map[string]any{}
	var out strings.Builder
	for _, span := range gateway.Spans(text, mentions) {
		if span.Mention == nil || !userID().MatchString(span.Mention.Person.ID) || len(people) >= mostMentions {
			out.WriteString(braces.Replace(span.Text))
			continue
		}
		key := "p" + strconv.Itoa(len(people)+1)
		people[key] = map[string]any{"type": "mention", "mentionee": map[string]string{"type": "user", "userId": span.Mention.Person.ID}}
		out.WriteString("{" + key + "}")
	}
	if len(people) == 0 || markup.UTF16(out.String()) > messageLimit {
		return plain
	}
	return map[string]any{"type": "textV2", "text": out.String(), "substitution": people}
}
