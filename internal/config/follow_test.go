package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestChangesTracksWritesAndFreshened(t *testing.T) {
	cfg, _ := setup(t)
	t.Cleanup(func() { cfg.Close() })

	before := cfg.Changes()
	_ = cfg.GetString("agent.model")
	if got := cfg.Changes(); got != before {
		t.Fatalf("Changes() changed on Get: %d -> %d", before, got)
	}

	if err := cfg.Set("agent.model", "alpha"); err != nil {
		t.Fatal(err)
	}
	afterSet := cfg.Changes()
	if afterSet <= before {
		t.Fatalf("Changes() did not grow after Set: before=%d after=%d", before, afterSet)
	}

	// Setting the already written value does not change file bytes or bump Changes().
	if err := cfg.Set("agent.model", "alpha"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Changes(); got != afterSet {
		t.Fatalf("Changes() grew after no-op Set: %d -> %d", afterSet, got)
	}

	cfg.Freshened("default")
	if got := cfg.Changes(); got <= afterSet {
		t.Fatalf("Changes() did not grow after Freshened: before=%d after=%d", afterSet, got)
	}
}

// TestSteadyRunsAReadAgainWhenASettingChanges verifies that a read with several settings runs again each time a change interrupts it, and
// ends with the values the settings had at one moment. A change to another profile's settings also makes it run again. A read without a
// change runs once.
func TestSteadyRunsAReadAgainWhenASettingChanges(t *testing.T) {
	cfg, _ := setup(t)
	t.Cleanup(func() { cfg.Close() })
	write := func(model string, most int) {
		t.Helper()
		if err := cfg.SetAll(map[string]any{"agent.model": model, "agent.max_turns": most}); err != nil {
			t.Fatal(err)
		}
	}
	write("one", 1)
	runs, model, most := 0, "", 0
	// between lists what happens between the two reads in each run. Nothing changes in a run after the last item.
	read := func(between ...func()) {
		t.Helper()
		runs = 0
		cfg.Steady(func() {
			runs++
			model = cfg.GetString("agent.model")
			if runs <= len(between) {
				between[runs-1]()
			}
			most = cfg.GetInt("agent.max_turns")
		})
	}
	for _, c := range []struct {
		name    string
		between []func()
		runs    int
		model   string
		most    int
	}{
		{"no change", nil, 1, "one", 1},
		{"a write with the values already there", []func(){func() { write("one", 1) }}, 1, "one", 1},
		{"one change", []func(){func() { write("two", 2) }}, 2, "two", 2},
		{"a change in each of two runs", []func(){func() { write("three", 3) }, func() { write("four", 4) }}, 3, "four", 4},
		{"a change in another profile", []func(){func() { cfg.Freshened("work") }}, 2, "four", 4},
	} {
		read(c.between...)
		if runs != c.runs || model != c.model || most != c.most {
			t.Errorf("%s: %d runs ending with %s and %d, want %d ending with %s and %d", c.name, runs, model, most, c.runs, c.model, c.most)
		}
	}
}

func TestFollowProfilesDetectsCreatedAndRemovedProfile(t *testing.T) {
	cfg, dir := setup(t)
	t.Cleanup(func() { cfg.Close() })

	profilesDir := filepath.Join(dir, "profiles")
	if err := os.MkdirAll(profilesDir, 0o700); err != nil {
		t.Fatal(err)
	}

	fired := make(chan struct{}, 4)
	stop := cfg.FollowProfiles(func() {
		select {
		case fired <- struct{}{}:
		default:
		}
	})
	t.Cleanup(stop)

	wait := func(step string) {
		t.Helper()
		select {
		case <-fired:
		case <-time.After(5 * time.Second):
			t.Fatalf("FollowProfiles did not fire after %s", step)
		}
	}

	// Moving the staged profile into profiles/ atomically ensures creation fires once.
	staged := filepath.Join(dir, "stage-x")
	if err := os.MkdirAll(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "config.yaml"), []byte("agent:\n  model: first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(profilesDir, "x")
	if err := os.Rename(staged, target); err != nil {
		t.Fatal(err)
	}
	wait("creating profiles/x/config.yaml")

	if err := os.Remove(filepath.Join(target, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	wait("removing profiles/x/config.yaml")

	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	wait("removing profiles/x")
}
