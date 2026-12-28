package gateway

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// member is one entry in SimpleX's member list for a group.
type member struct {
	ID      string  `json:"memberId"`
	Local   int64   `json:"groupMemberId"`
	Contact int64   `json:"memberContactId"`
	Name    string  `json:"localDisplayName"`
	Profile profile `json:"memberProfile"`
}

// members returns the members of chat. It returns an empty list for a direct chat.
func (c *client) members(ctx context.Context, chat gateway.Chat) ([]member, error) {
	to, err := target(chat)
	if err != nil || !strings.HasPrefix(to, "#") {
		return nil, err
	}
	got, err := c.command(ctx, "/_members "+to)
	if err != nil {
		return nil, settled(err)
	}
	return got.Group.Members, nil
}

// person returns m with the same name that messages from this member use.
func (m member) person() gateway.Person {
	out := gateway.Person{ID: strs.Filled(m.ID, "member:"+strconv.FormatInt(m.Local, 10)), Name: called(m.Name, m.Profile),
		Aliases: []string{m.Name}}
	if m.Contact != 0 {
		out.ID, out.Aliases = strconv.FormatInt(m.Contact, 10), append(out.Aliases, m.ID)
	}
	return out
}

// Mentionee returns the member of chat's group who names: a member or contact ID, or a name. Direct chats have no mentions.
func (c *client) Mentionee(ctx context.Context, chat gateway.Chat, who string) (gateway.Person, error) {
	members, err := c.members(ctx, chat)
	if err != nil {
		return gateway.Person{}, err
	}
	people := make([]gateway.Person, len(members))
	for i, one := range members {
		people[i] = one.person()
	}
	return gateway.Matching(people, who), nil
}

// mostMentions is how many people one SimpleX message may mention. SimpleX refuses a message that mentions more.
const mostMentions = 3

// punctuation reports whether r ends a name in a SimpleX message.
func punctuation(r rune) bool { return unicode.IsPunct(r) }

// calling returns how a message mentions the member called name, with the text rest after it, or "" when SimpleX cannot read a mention
// there. Single quotes go around a name with a space, one that ends on punctuation, and one that runs into the text after it.
func calling(name, rest string) string {
	first, _ := utf8.DecodeRuneInString(name)
	if name == "" || first <= ' ' || strings.ContainsRune("#@'", first) || strings.Contains(name, "\n") {
		return ""
	}
	last, _ := utf8.DecodeLastRuneInString(name)
	word := rest
	if at := strings.IndexFunc(rest, unicode.IsSpace); at >= 0 {
		word = rest[:at]
	}
	runs := strings.ContainsFunc(word, func(r rune) bool { return !punctuation(r) })
	switch quoted := strings.ContainsFunc(name, unicode.IsSpace) || punctuation(last) || runs; {
	case !quoted:
		return "@" + name
	case strings.Contains(name, "'"):
		return ""
	}
	return "@'" + name + "'"
}

// starts reports whether SimpleX reads a mention right after before: at the start of a word that no text style is open around.
func starts(before string) bool {
	if last, _ := utf8.DecodeLastRuneInString(before); before != "" && !unicode.IsSpace(last) {
		return false
	}
	line, open := before[strings.LastIndexByte(before, '\n')+1:], rune(0)
	previous := ' '
	for at := 0; at < len(line); {
		r, size := utf8.DecodeRuneInString(line[at:])
		at += size
		next, _ := utf8.DecodeRuneInString(line[at:])
		switch {
		case open == 0 && strings.ContainsRune("*_~`#!", r) && unicode.IsSpace(previous) && next != utf8.RuneError && !unicode.IsSpace(next):
			open = r
		case r == open:
			open = 0
		}
		previous = r
	}
	return open == 0
}

// mentioned rewrites the mentions in text to the form SimpleX reads, and returns the member for each written name. SimpleX refuses a
// message with a mention it cannot read, so an unreadable name stays as text.
func (c *client) mentioned(ctx context.Context, chat gateway.Chat, text string, mentions []gateway.Mention) (string, map[string]int64) {
	if len(mentions) == 0 {
		return text, nil
	}
	members, err := c.members(ctx, chat)
	if err != nil {
		c.link.Log().Debug().Err(err).Msg("Could not list SimpleX group members. Sending names as text")
		return text, nil
	}
	named, names := map[string]int64{}, map[int64]string{}
	var out strings.Builder
	spans := gateway.Spans(text, mentions)
	for i, span := range spans {
		at := -1
		if span.Mention != nil {
			at = slices.IndexFunc(members, func(one member) bool { return one.person().ID == span.Mention.Person.ID })
		}
		if at < 0 || !starts(out.String()) {
			out.WriteString(span.Text)
			continue
		}
		// Each member has one name in a message, and members who share a name are numbered.
		id := members[at].Local
		name, known := names[id]
		if !known {
			shown := called(members[at].Name, members[at].Profile)
			name = shown
			for n := 1; named[name] != 0; n++ {
				name = shown + "_" + strconv.Itoa(n)
			}
		}
		rest := ""
		if i+1 < len(spans) {
			rest = spans[i+1].Text
		}
		said := calling(name, rest)
		if said == "" || !known && len(named) >= mostMentions {
			out.WriteString(span.Text)
			continue
		}
		named[name], names[id] = id, name
		out.WriteString(said)
	}
	return out.String(), named
}

// living is the content of a message that is still being written: its text and the members for the names in it. plain is the text with
// every name in its original form, for when SimpleX refuses the mentions.
type living struct {
	text, plain string
	named       map[string]int64
}
