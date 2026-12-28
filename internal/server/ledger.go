package server

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
)

const (
	// ledgerMost is how many answers a Ledger keeps. The oldest answers are dropped first.
	ledgerMost = 64
	// ledgerFor is how long a Ledger keeps an answer.
	ledgerFor = 24 * time.Hour
)

// Ledger keeps a service's answers on disk, for requests that carried a request ID and may stop or restart this server. The server that
// takes the settings folder over can then answer such a request when it is sent again with the same ID, and does not do the work a second
// time.
type Ledger struct {
	// File in the settings folder that holds the answers
	path string
}

// entry is one answer in a Ledger, with the answer in protobuf wire form and the time it was given.
type entry struct {
	Answer []byte    `json:"answer"`
	At     time.Time `json:"at"`
}

// NewLedger returns the ledger kept in the file at path, which is made with its first answer.
func NewLedger(path string) *Ledger {
	return &Ledger{path: path}
}

// Recall returns the answer that l keeps under key, when that answer has type T and was given less than ledgerFor ago.
func Recall[T proto.Message](l *Ledger, key string) (T, bool) {
	var none T
	held, err := fsx.ReadJSON[map[string]entry](l.path)
	if err != nil {
		return none, false
	}
	found, ok := held[key]
	if !ok || time.Since(found.At) > ledgerFor {
		return none, false
	}
	answer, ok := none.ProtoReflect().New().Interface().(T)
	if !ok || proto.Unmarshal(found.Answer, answer) != nil {
		return none, false
	}
	return answer, true
}

// Keep stores answer under key. It drops the answers given ledgerFor ago or longer and, past ledgerMost, the oldest answers.
func (l *Ledger) Keep(key string, answer proto.Message) {
	data, err := proto.Marshal(answer)
	if err == nil {
		err = fsx.UpdateJSON(l.path, 0o600, func(held *map[string]entry) error {
			if *held == nil {
				*held = map[string]entry{}
			}
			now := time.Now()
			for old, e := range *held {
				if now.Sub(e.At) >= ledgerFor {
					delete(*held, old)
				}
			}
			(*held)[key] = entry{Answer: data, At: now}
			for len(*held) > ledgerMost {
				oldest := key
				for name, e := range *held {
					if e.At.Before((*held)[oldest].At) {
						oldest = name
					}
				}
				delete(*held, oldest)
			}
			return nil
		})
	}
	if err != nil {
		log.Warn().Err(err).Str("file", l.path).Msg("Could not keep the answer to a request with a request ID, so a server that " +
			"takes the settings folder over does that request again when it is sent again")
	}
}

// OnceLasting runs do for the request ID id within scope like Once does, and keeps its answer in l as well. A request sent again with the
// same ID then gets the first answer from this server, and also from the server that takes the settings folder over after this one stopped
// or restarted. lasts says, after do returned, whether the answer goes into l, and a nil lasts keeps every answer. An empty id runs do
// every time and stores nothing in l. A failed do stores nothing anywhere.
func (r *Receipts[T]) OnceLasting(ctx context.Context, l *Ledger, scope, id string, lasts func() bool, do func() (T, error)) (T, error) {
	if id == "" {
		return do()
	}
	key := scope + "\x00" + id
	if answer, ok := Recall[T](l, key); ok {
		return answer, nil
	}
	return r.Once(ctx, scope, id, func() (T, error) {
		answer, err := do()
		if err == nil && (lasts == nil || lasts()) {
			l.Keep(key, answer)
		}
		return answer, err
	})
}
