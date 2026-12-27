package preview

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestExcerptStripsMarkup verifies that Excerpt drops headings, images, link targets, tags, and emphasis, and collapses whitespace.
func TestExcerptStripsMarkup(t *testing.T) {
	body := "# Title\n\nSee ![shot](https://img.example.com/y.png) the [docs](https://example.com) for <b>**bold**</b> `code` __u__."
	if got, want := Excerpt(body), "See the docs for bold code u."; got != want {
		t.Errorf("Excerpt(%q) = %q, want %q", body, got, want)
	}
	if got := Excerpt(" \n "); got != "" {
		t.Errorf("Excerpt of blank text = %q, want empty", got)
	}
}

// TestColorReadsWhatSourcesWrite verifies that a color reads the same with and without its #, in either case and with spaces around it, and
// that anything else gives no color.
func TestColorReadsWhatSourcesWrite(t *testing.T) {
	for value, want := range map[string]string{"d73a4a": "#d73a4a", "#5E6AD2": "#5e6ad2", " #0e8a16 ": "#0e8a16", "": "", "#": "", "red": "",
		"#fff": "", "d73a4a00": "", "##d73a4a": "", "d73a4g": ""} {
		if got := Color(value); got != want {
			t.Errorf("Color(%q) = %q, want %q", value, got, want)
		}
	}
}

// TestBudgetSpendsAndRefills verifies that a key may spend its burst at once and no more, that its budget refills with time but never past
// the burst, and that what one key spends is not charged to another.
func TestBudgetSpendsAndRefills(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, rate := NewBudget(), Rate{Burst: 2, Refill: 0.5}
		admits := func(when, key string, want ...bool) {
			t.Helper()
			for i, each := range want {
				if got := b.Admit(key, rate); got != each {
					t.Errorf("%s: lookup %d of %s admitted = %v, want %v", when, i+1, key, got, each)
				}
			}
		}
		admits("a fresh budget", "key-a", true, true, false)
		admits("a budget nobody spent from", "key-b", true)
		time.Sleep(time.Second)
		admits("after half a refill", "key-a", false)
		time.Sleep(time.Second)
		admits("after a whole refill", "key-a", true, false)
		time.Sleep(time.Hour)
		admits("after an hour", "key-a", true, true, false)
	})
}

// TestBudgetCoolsDown verifies that a cooldown keeps every lookup for its key away until it ends, that a shorter or an empty one never
// shortens it, and that a key without one is not touched.
func TestBudgetCoolsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, rate := NewBudget(), Rate{Burst: 5}
		b.CoolFor("key-a", 0)
		b.CoolFor("key-a", -time.Minute)
		if b.Cooling("key-a") {
			t.Error("an empty cooldown keeps lookups away")
		}
		b.CoolFor("key-a", 10*time.Minute)
		b.CoolFor("key-a", time.Minute)
		time.Sleep(9 * time.Minute)
		if !b.Cooling("key-a") || b.Admit("key-a", rate) {
			t.Error("a shorter cooldown ended the longer one before it")
		}
		if b.Cooling("key-b") || !b.Admit("key-b", rate) {
			t.Error("the cooldown of key-a keeps key-b away")
		}
		time.Sleep(time.Minute)
		if b.Cooling("key-a") || !b.Admit("key-a", rate) {
			t.Error("the cooldown outlasted its end")
		}
	})
}

// TestCallCoolsDownAfterARateLimit verifies that a rate-limited answer starts the cooldown it names, also when another error wraps it, and
// that a limit an existing cooldown covers, any other failure and an answer start none. The call's error always comes back.
func TestCallCoolsDownAfterARateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBudget()
		limited := LimitedFor(429, 2*time.Minute)
		if !limited.Limited || limited.Status != 429 || limited.Cool != 2*time.Minute || limited.Error() != "upstream answered 429" {
			t.Errorf("LimitedFor = %+v (%v), want a rate-limited 429 that cools down for two minutes", limited, limited)
		}
		for key, c := range map[string]struct {
			err   error
			cools bool
		}{
			"limited":         {limited, true},
			"wrapped":         {fmt.Errorf("looking up: %w", limited), true},
			"already covered": {LimitedFor(429, 0), false},
			"failed":          {&Upstream{Status: 500}, false},
			"unreached":       {errors.New("no route to the source"), false},
			"answered":        {nil, false},
		} {
			if err := b.Call(key, func() error { return c.err }); err != c.err {
				t.Errorf("Call(%s) = %v, want the call's error %v", key, err, c.err)
			}
			if got := b.Cooling(key); got != c.cools {
				t.Errorf("after a call that %s, cooling = %v, want %v", key, got, c.cools)
			}
		}
		time.Sleep(2 * time.Minute)
		if b.Cooling("limited") {
			t.Error("the cooldown outlasted the two minutes the answer named")
		}
	})
	for given, want := range map[time.Duration]time.Duration{-time.Second: CoolLeast, 0: CoolLeast, time.Second: CoolLeast,
		5 * time.Minute: 5 * time.Minute, 24 * time.Hour: time.Hour} {
		if got := Clamp(given); got != want {
			t.Errorf("Clamp(%s) = %s, want %s", given, got, want)
		}
	}
}

// unreached is the failure these tests' lookups return when their source does not answer.
var unreached = &Failure{Kind: Down, Detail: "The source could not be reached."}

// TestLookFetchesOnceForCallersThatComeTogether verifies that callers with the same key share one lookup, that a caller who leaves gets its
// own cancellation and does not spoil the lookup for the others, that each caller gets its own copy, and that the answer is kept as long as
// the lookup said. After that the next lookup receives the expired card.
func TestLookFetchesOnceForCallersThatComeTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cards, asked, release := NewRecords[Card](), 0, make(chan struct{})
		var last *Card
		look := func(ctx context.Context) (*Card, error) {
			return cards.Look(ctx, "key-a", time.Hour, unreached, func(ctx context.Context, expired *Card) (*Card, *Failure, time.Duration) {
				asked, last = asked+1, expired
				select {
				case <-release:
				case <-ctx.Done():
					return nil, unreached, 0
				}
				return &Card{Title: "Shared"}, nil, time.Minute
			})
		}
		leaving, leave := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() {
			_, err := look(leaving)
			left <- err
		}()
		synctest.Wait()
		answers := make(chan *Card, 3)
		for range 3 {
			go func() {
				card, err := look(t.Context())
				if err != nil {
					t.Errorf("a caller that waits for another caller's lookup got %v", err)
				}
				answers <- card
			}()
		}
		synctest.Wait()
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Errorf("the caller that left got %v, want its own cancellation", err)
		}
		close(release)
		for range 3 {
			card := <-answers
			if card == nil || card.Title != "Shared" {
				t.Fatalf("a caller got %+v, want the shared card in a copy of its own", card)
			}
			card.Title = "Changed by its caller"
		}
		if card, err := look(t.Context()); err != nil || card.Title != "Shared" {
			t.Errorf("the kept card = %+v, %v, want it unchanged from the lookup", card, err)
		}
		if asked != 1 || last != nil {
			t.Fatalf("the source was asked %d times with the expired card %+v, want once without a card", asked, last)
		}
		time.Sleep(time.Minute)
		if _, err := look(t.Context()); err != nil {
			t.Error(err)
		}
		if asked != 2 || last == nil || last.Title != "Shared" {
			t.Errorf("after the card expired the source was asked %d times with %+v, want a second time with the expired card", asked, last)
		}
	})
}

// TestLookKeepsFailuresAsLongAsTheySay verifies that a failure answers without another lookup for as long as it is kept, that a failure
// with a zero keep time is looked up again at once, that an expired card still answers when the lookup returns it, and that a lookup that
// panics answers as an outage which is kept for ErrorKeep.
func TestLookKeepsFailuresAsLongAsTheySay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cards, asked := NewRecords[Card](), 0
		look := func(key string, answer func(expired *Card) (*Card, *Failure, time.Duration)) (*Card, error) {
			return cards.Look(t.Context(), key, time.Hour, unreached, func(_ context.Context, expired *Card) (*Card, *Failure, time.Duration) {
				asked++
				return answer(expired)
			})
		}
		// looks looks key up twice and fails unless both answer want after the source was asked times times.
		looks := func(key string, want error, times int, answer func(*Card) (*Card, *Failure, time.Duration)) {
			t.Helper()
			asked = 0
			for range 2 {
				if card, err := look(key, answer); card != nil || !errors.Is(err, want) {
					t.Errorf("Look(%s) = %+v, %v, want %v", key, card, err, want)
				}
			}
			if asked != times {
				t.Errorf("two looks at %s asked the source %d times, want %d", key, asked, times)
			}
		}
		missing := &Failure{Kind: Missing, Detail: "The item does not exist."}
		limited := &Failure{Kind: Limited, Detail: "The rate limit was reached."}
		gone := func(*Card) (*Card, *Failure, time.Duration) { return nil, missing, 10 * time.Minute }
		looks("missing", missing, 1, gone)
		time.Sleep(10 * time.Minute)
		looks("missing", missing, 1, gone)
		looks("limited", limited, 2, func(*Card) (*Card, *Failure, time.Duration) { return nil, limited, 0 })
		broken := func(*Card) (*Card, *Failure, time.Duration) { panic("a broken lookup") }
		looks("broken", unreached, 1, broken)
		time.Sleep(ErrorKeep)
		looks("broken", unreached, 1, broken)

		if _, err := look("shown", func(*Card) (*Card, *Failure, time.Duration) { return &Card{Title: "Shown"}, nil, time.Minute }); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		for range 2 {
			card, err := look("shown", func(expired *Card) (*Card, *Failure, time.Duration) {
				if expired == nil || expired.Stale {
					t.Errorf("the lookup received %+v, want the expired card unchanged", expired)
					return nil, unreached, 0
				}
				stale := *expired
				stale.Stale = true
				return &stale, nil, 0
			})
			if err != nil || card.Title != "Shown" || !card.Stale {
				t.Fatalf("Look while the source is out of reach = %+v, %v, want the last known card marked stale", card, err)
			}
		}
	})
}

// TestLookWaitsForAFreeLane verifies that a previewer runs only a few lookups at once, that a kept card answers while all of them are
// busy, that a lookup which does not get a lane in time answers as an outage that is not kept, and that the lanes come free again.
func TestLookWaitsForAFreeLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cards, release := NewRecords[Card](), make(chan struct{})
		var running atomic.Int32
		look := func(key string, wait time.Duration, hold bool) (*Card, error) {
			return cards.Look(t.Context(), key, wait, unreached, func(context.Context, *Card) (*Card, *Failure, time.Duration) {
				running.Add(1)
				defer running.Add(-1)
				if hold {
					<-release
				}
				return &Card{Title: key}, nil, time.Hour
			})
		}
		if _, err := look("kept", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		var callers sync.WaitGroup
		for i := range lanes + 2 {
			callers.Go(func() {
				key := "slow-" + strconv.Itoa(i)
				if card, err := look(key, time.Hour, true); err != nil || card.Title != key {
					t.Errorf("Look(%s) = %+v, %v, want its card once a lane came free", key, card, err)
				}
			})
		}
		synctest.Wait()
		if got := running.Load(); got != lanes {
			t.Errorf("%d lookups run at once, want %d", got, lanes)
		}
		if card, err := look("kept", time.Minute, false); err != nil || card.Title != "kept" {
			t.Errorf("a kept card while every lane is busy = %+v, %v, want it at once", card, err)
		}
		if card, err := look("late", time.Minute, false); card != nil || !errors.Is(err, unreached) {
			t.Errorf("a lookup without a free lane = %+v, %v, want the outage", card, err)
		}
		// The lookup that did not get a lane is over before the lanes come free, so the next one never waits on it.
		synctest.Wait()
		close(release)
		callers.Wait()
		if card, err := look("late", time.Minute, false); err != nil || card.Title != "late" {
			t.Errorf("the lookup sent again = %+v, %v, want its card, since the outage was not kept", card, err)
		}
	})
}

// TestLookForgetsTheAnswersUsedLeast verifies that the cache holds a bounded number of answers and drops the one nobody asked for the
// longest when another comes.
func TestLookForgetsTheAnswersUsedLeast(t *testing.T) {
	cards, asked := NewRecords[Card](), map[string]int{}
	look := func(key string) {
		t.Helper()
		if _, err := cards.Look(t.Context(), key, time.Minute, unreached, func(context.Context, *Card) (*Card, *Failure, time.Duration) {
			asked[key]++
			return &Card{Title: key}, nil, time.Hour
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range cacheMost {
		look("key-" + strconv.Itoa(i))
	}
	look("key-0")
	look("key-over")
	look("key-0")
	look("key-1")
	if asked["key-0"] != 1 || asked["key-1"] != 2 {
		t.Errorf("key-0 was looked up %d times and key-1 %d times, want key-0 kept and key-1 dropped", asked["key-0"], asked["key-1"])
	}
}
