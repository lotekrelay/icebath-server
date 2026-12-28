package gateway

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Mentioner is implemented by connections to chat apps that can mention people. Such an app writes each entry in Outgoing.Mentions as a
// mention in its own format, which notifies whoever it mentions.
type Mentioner interface {
	// Mentionee finds who in chat and returns them as a Person. who is a name, a handle or an ID from the chat app, written the way people
	// write it. It returns a Person without an ID when it cannot tell who that is, or an error when it could not ask the chat app.
	Mentionee(ctx context.Context, chat Chat, who string) (Person, error)
}

// Mentioning is an optional Mentioner interface for connections that learn only from elsewhere, such as an extension, whether their chat
// app has mentions.
type Mentioning interface {
	Mentions() bool
}

// ErrNoMentions indicates the target chat app cannot mention people.
var ErrNoMentions = errors.New("This chat app has no mentions.")

// Strangers is the error for people a post was to mention whom the chat app cannot tell.
type Strangers struct {
	// Title is the chat app's title, and Names are the names that were given for them.
	Title string
	Names []string
}

func (s *Strangers) Error() string {
	return s.Title + " cannot tell whom to mention as " + strs.Or(s.Names) + ". Give the exact name, handle or ID used there."
}

// mentionees finds the people listed in names in chat. People seen in the chat before are known by name, and the chat app is asked for the
// others.
func (g *Gateway) mentionees(ctx context.Context, link *Link, chat Chat, names []string) ([]Person, error) {
	conn, err := link.connection()
	if err != nil {
		return nil, err
	}
	mentioner, ok := conn.(Mentioner)
	if told, asks := conn.(Mentioning); !ok || asks && !told.Mentions() {
		return nil, ErrNoMentions
	}
	people := g.people(ctx, link, chat)
	var out []Person
	var strangers []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		person := Matching(people, name)
		if person.ID == "" {
			if person, err = mentioner.Mentionee(ctx, chat, name); err != nil {
				return nil, link.sayErr(err)
			}
		}
		switch {
		case person.ID == "":
			strangers = append(strangers, strs.Line(name))
		case !slices.ContainsFunc(out, func(known Person) bool { return known.ID == person.ID }):
			out = append(out, person)
		}
	}
	if len(strangers) > 0 {
		return nil, &Strangers{Title: link.Platform.Title, Names: strangers}
	}
	return out, nil
}

// Matching returns the only person in people called who. It looks by ID first and then by name or alias, and ignores letter case and a
// leading @. It returns a Person without an ID when nobody or more than one matches. A connection that reads a chat app's members answers
// Mentionee with it.
func Matching(people []Person, who string) Person {
	who = strings.TrimPrefix(strings.TrimSpace(who), "@")
	var found []Person
	for _, person := range people {
		if person.ID != "" && strings.TrimPrefix(person.ID, "@") == who {
			return person
		}
		if goesBy(person, who) {
			found = append(found, person)
		}
	}
	if len(found) != 1 {
		return Person{}
	}
	return found[0]
}

// goesBy reports whether person is called name, ignoring letter case.
func goesBy(person Person, name string) bool {
	return slices.ContainsFunc(callable(person), func(known string) bool { return strings.EqualFold(known, name) })
}

// naming returns the line that mentions people, such as "@Ann @Bob". Each is written with a name that calls resolves to them in the among
// list. When several people share a name, it belongs to the first of them in that list.
func naming(people, among []Person) string {
	var out []string
	for _, person := range people {
		for _, name := range callable(person) {
			at := slices.IndexFunc(among, func(other Person) bool { return goesBy(other, name) })
			if at >= 0 && among[at].ID == person.ID {
				out = append(out, "@"+name)
				break
			}
		}
	}
	return strings.Join(out, " ")
}

// addressed returns markdown with a line above it that mentions the people it does not mention yet.
func (g *Gateway) addressed(ctx context.Context, link *Link, chat Chat, markdown string, people []Person) string {
	calls := g.calls(ctx, link, chat, markdown, people...)
	missing := slices.DeleteFunc(slices.Clone(people), func(person Person) bool {
		return slices.ContainsFunc(calls, func(call Mention) bool { return call.Person.ID == person.ID })
	})
	if len(missing) == 0 {
		return markdown
	}
	return naming(missing, people) + "\n" + markdown
}

// Span is part of a message's text. A span that mentions somebody has their mention.
type Span struct {
	Text string
	// Mention is nil for plain text
	Mention *Mention
}

// Spans cuts text at the mentions in it. It takes the longest first where several start at one place, and skips a mention inside a longer
// word. A chat app that writes mentions in its own format replaces the spans that have a mention.
func Spans(text string, mentions []Mention) []Span {
	var out []Span
	last := 0
	for at := 0; at < len(text); {
		_, size := utf8.DecodeRuneInString(text[at:])
		var found *Mention
		if before, _ := utf8.DecodeLastRuneInString(text[:at]); at == 0 || !wordy(before) {
			for i, mention := range mentions {
				rest, ok := strings.CutPrefix(text[at:], mention.Text)
				if after, _ := utf8.DecodeRuneInString(rest); !ok || mention.Text == "" || rest != "" && wordy(after) {
					continue
				}
				if found == nil || len(mention.Text) > len(found.Text) {
					found = &mentions[i]
				}
			}
		}
		if found == nil {
			at += size
			continue
		}
		if at > last {
			out = append(out, Span{Text: text[last:at]})
		}
		out = append(out, Span{Text: found.Text, Mention: found})
		at += len(found.Text)
		last = at
	}
	if last < len(text) {
		out = append(out, Span{Text: text[last:]})
	}
	return out
}

// Mentioned returns text with every mention in it replaced by what written returns for its Person. A mention stays as it is when written
// returns nothing.
func Mentioned(text string, mentions []Mention, written func(person Person) string) string {
	if len(mentions) == 0 {
		return text
	}
	var out strings.Builder
	for _, span := range Spans(text, mentions) {
		said := ""
		if span.Mention != nil {
			said = written(span.Mention.Person)
		}
		out.WriteString(cmp.Or(said, span.Text))
	}
	return out.String()
}
