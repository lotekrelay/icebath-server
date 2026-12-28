package gateway

import (
	"context"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
)

// nickname matches a nickname a server may accept: text without spaces and the characters IRC keeps for itself, which does not start like
// a channel, a channel rank or a trailing parameter. Servers take more than the ASCII letters and digits of the first IRC standards.
var nickname = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[^\s\x00-\x1f\x7f,*?!@.$:#&~%+][^\s\x00-\x1f\x7f,*?!@.]*$`)
})

// Mentionee looks up who as a nickname, because IRC identifies people only by nickname.
func (c *client) Mentionee(_ context.Context, _ gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimPrefix(strings.TrimSpace(who), "@")
	if !nickname().MatchString(who) {
		return gateway.Person{}, nil
	}
	return gateway.Person{ID: who, Name: who}, nil
}

// mentioned writes the mentions in text as bare nicknames. IRC itself has no mentions, and a client highlights messages with the
// nickname its user has.
func mentioned(text string, mentions []gateway.Mention) string {
	return gateway.Mentioned(text, mentions, func(person gateway.Person) string { return person.ID })
}
