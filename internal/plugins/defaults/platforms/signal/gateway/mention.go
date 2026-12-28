package gateway

import (
	"context"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// phoneNumber matches a phone number written with its country code.
var phoneNumber = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\+[0-9]{6,15}$`) })

// Mentionee looks up who, which is a contact's name, number or Signal ID, or anyone's phone number.
func (a *account) Mentionee(ctx context.Context, _ gateway.Chat, who string) (gateway.Person, error) {
	who = strings.TrimSpace(who)
	listed, err := a.listed(ctx)
	var people []gateway.Person
	for _, one := range listed {
		person := gateway.Person{ID: strs.Filled(one.Number, one.id()), Name: one.Name, Aliases: []string{one.Number, one.id()}}
		if profile := one.Profile; profile != nil {
			whole := strings.TrimSpace(profile.Given + " " + profile.Family)
			person.Name, person.Aliases = strs.Filled(person.Name, whole), append(person.Aliases, whole, profile.Given)
		}
		people = append(people, person)
	}
	if found := gateway.Matching(people, who); found.ID != "" {
		return found, nil
	}
	if number := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "").Replace(who); phoneNumber().MatchString(number) {
		if found := gateway.Matching(people, number); found.ID != "" {
			return found, nil
		}
		return gateway.Person{ID: number, Name: number}, nil
	}
	return gateway.Person{}, err
}
