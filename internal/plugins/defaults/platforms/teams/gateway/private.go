package gateway

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/gateway"
	"github.com/lotekrelay/icebath-server/v2/internal/gateway/wire"
)

// In Teams, a targeted message is a message in a channel or group chat that only one person sees. People send targeted messages from the /
// menu, and the bot receives them in the same conversation. Each user's targeted messages have a separate place inside that conversation.
// Its thread ends in onlyMark and the user's Teams ID, so every message, edit, file and later delivery there stays between that user and
// the bot.

// onlyMark separates a thread from a user's Teams ID. Only that user sees what is posted there. Teams IDs do not contain onlyMark.
const onlyMark = "~"

// targeted is the query for a request that creates, updates or deletes a targeted message.
const targeted = "?isTargetedActivity=true"

// secluded returns the place in chat that only the user with the Teams ID person sees.
func secluded(chat gateway.Chat, person string) gateway.Chat {
	chat.Thread += onlyMark + person
	return chat
}

// seclusion returns the conversation that contains chat and the Teams ID for the one user who sees chat. When every member sees chat, it
// returns chat itself and "".
func seclusion(chat gateway.Chat) (gateway.Chat, string) {
	thread, person, ok := strings.Cut(chat.Thread, onlyMark)
	if !ok {
		return chat, ""
	}
	chat.Thread = thread
	return chat, person
}

// Secluded implements gateway.Secluded.
func (b *bot) Secluded(chat gateway.Chat) bool {
	_, person := seclusion(chat)
	return person != ""
}

// Introduce tells the agent when only one person in a group sees its replies.
func (b *bot) Introduce(chat gateway.Chat) string {
	if !b.Secluded(chat) {
		return ""
	}
	return "You are talking privately with one person inside a Teams channel or group chat. Only that person sees their messages and your " +
		"replies, and nobody else there knows about them."
}

// teamsID returns the ID a targeted message to person takes, or "" when only names are known.
func teamsID(person gateway.Person) string {
	for _, id := range append([]string{person.ID}, person.Aliases...) {
		if strings.HasPrefix(id, "29:") {
			return id
		}
	}
	if objectID().MatchString(person.ID) {
		return person.ID
	}
	return ""
}

// placed says where a message is that did not go to everyone in a chat.
type placed struct {
	// at is where Teams has the message, and from is the original destination chat.
	at, from gateway.Chat
}

// whereabouts returns where the message called id is that was sent to chat, and the chat it belongs to.
func (b *bot) whereabouts(chat gateway.Chat, id string) placed {
	b.mu.Lock()
	defer b.mu.Unlock()
	if known, ok := b.placed[id]; ok {
		return known
	}
	return placed{at: chat, from: chat}
}

// whisper posts activity in chat as a targeted message to person. Teams shows the message it answers above it when that one is targeted
// too. When Teams refuses the targeted message, the activity goes to the direct chat between person and the bot, and never to the others in
// chat.
func (b *bot) whisper(ctx context.Context, chat gateway.Chat, person string, activity map[string]any) (string, error) {
	from, private := secluded(chat, person), maps.Clone(activity)
	entities, _ := activity["entities"].([]map[string]any)
	answered, _ := activity["replyToId"].(string)
	// Targeted messages have no replies.
	delete(private, "replyToId")
	private["recipient"] = map[string]any{"id": person}
	for {
		delete(private, "entities")
		if answered != "" {
			private["entities"] = append(slices.Clone(entities), map[string]any{"type": "targetedMessageInfo", "messageId": answered})
		} else if len(entities) > 0 {
			private["entities"] = entities
		}
		id, err := b.create(ctx, chat, targeted, private)
		if err == nil {
			b.place(id, placed{at: secluded(chat, person), from: from})
			return id, nil
		}
		failed, ok := errors.AsType[*wire.Error](err)
		if !ok || failed.Status != http.StatusBadRequest && failed.Status != http.StatusForbidden && failed.Status != http.StatusNotFound {
			return "", err
		}
		switch {
		case answered != "":
			// The message it answers expired after 24 hours or was deleted.
			answered = ""
		case chat.Thread != "":
			// The thread is gone, or starts at a targeted message, which has no replies.
			chat.Thread = ""
		default:
			b.link.Log().Info().Err(err).Msg("Teams refused a private message in a group. Sending it to the direct chat")
			return b.aside(ctx, person, from, activity)
		}
	}
}

// aside posts activity in the direct chat between person and the bot. The activity belongs to the place from.
func (b *bot) aside(ctx context.Context, person string, from gateway.Chat, activity map[string]any) (string, error) {
	direct, plain := gateway.Chat{ID: person, Kind: gateway.Direct}, maps.Clone(activity)
	delete(plain, "replyToId")
	id, err := b.create(ctx, direct, "", plain)
	if err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound) {
			return "", gateway.RefuseGone(err)
		}
		return "", settled(err)
	}
	b.place(id, placed{at: direct, from: from})
	return id, nil
}

// place remembers where the message called id is.
func (b *bot) place(id string, where placed) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sent[id] {
		b.placed[id] = where
	}
}

// hand sends the file at path to the one person who sees the place from. A targeted message cannot offer a file, and a channel's files
// folder is open to the whole team, so the file is offered in the direct chat between person and the bot. A message in the place tells the
// user where the file is.
func (b *bot) hand(ctx context.Context, person string, from gateway.Chat, path, name string, size int64) (string, error) {
	direct := gateway.Chat{ID: person, Kind: gateway.Direct}
	id, err := b.offer(ctx, direct, path, name, size)
	if err != nil {
		if _, refused := errors.AsType[*gateway.Refusal](err); refused {
			return "", gateway.Refuse(errors.New("Teams could not offer the file in your own chat with this bot. Add the app for yourself in " +
				"Teams, then ask for the file again."))
		}
		return "", err
	}
	b.place(id, placed{at: direct, from: from})
	if _, err := b.post(ctx, from, map[string]any{"type": "message", "text": name + " is in your own chat with this bot."}); err != nil {
		b.link.Log().Debug().Err(err).Msg("Could not tell a person in Teams where their file is")
	}
	return id, nil
}
