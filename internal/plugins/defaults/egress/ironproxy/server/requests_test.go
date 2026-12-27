package server

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestStartingWaitsForAStopOfTheSameProxy verifies that a start of a profile's proxy waits while a stop of it still runs, and that a
// waiting start whose caller gives up is refused without starting anything.
func TestStartingWaitsForAStopOfTheSameProxy(t *testing.T) {
	s, cfg := keyProxy(t)
	release, err := s.hold(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	gaveUp, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.start(gaveUp, cfg); err == nil {
		t.Fatal("a start whose caller gave up while the proxy was held = nil error, want it refused")
	}
	var wg sync.WaitGroup
	started := make(chan Started, 1)
	wg.Go(func() {
		answer, _ := s.start(t.Context(), cfg)
		started <- answer
	})
	select {
	case answer := <-started:
		t.Fatalf("a start answered %v while the proxy was held, want it to wait", answer)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	wg.Wait()
	if answer := <-started; answer.Refusal == "" {
		t.Errorf("the start that waited = %v, want the start checks' refusal of a proxy with Hide off", answer)
	}
}
