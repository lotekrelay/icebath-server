package server

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
)

// watchPoll is how often Follow reads the batches again while file notifications cannot be trusted to report another process's changes.
const watchPoll = 2 * time.Second

// moves broadcasts that a batch of this process changed: it started, saved its record, began or ended a row, ended, or was removed.
// The zero value is ready to use.
type moves struct {
	mu sync.Mutex
	// ch closes at the next change, and stays nil until someone waits for one
	ch chan struct{}
}

// next returns the channel that closes at the next change.
func (m *moves) next() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch == nil {
		m.ch = make(chan struct{})
	}
	return m.ch
}

// tell closes the channel next returned, waking every Follow, without blocking.
func (m *moves) tell() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch != nil {
		close(m.ch)
		m.ch = nil
	}
}

// watched lists the files that change with cfg's batches: the batch folder, for batches added and removed, and each batch's record and row
// files. The icebath process that runs a batch writes those files.
func watched(cfg *config.Config) []string {
	root := Folder(cfg)
	paths := []string{root}
	for _, record := range records(cfg) {
		paths = append(paths, filepath.Join(record.Folder, stateFile), filepath.Join(record.Folder, rowsFile))
	}
	return paths
}

// Follow calls moved at once and again each time the batches of cfg's profile may have changed, until ctx ends: a batch of this process
// starting, saving its progress, beginning or ending a row, ending or being removed wakes it at once, as do a settings change and another
// icebath process starting or exiting. Another process's batches reach it through file notifications on their record and row files, which
// are read again every two seconds while those notifications cannot be trusted.
func (b *Batches) Follow(ctx context.Context, cfg *config.Config, moved func()) {
	watch := fsx.NewWatch()
	defer watch.Close()
	settings := make(chan struct{}, 1)
	stop := b.config.Follow(func() {
		select {
		case settings <- struct{}{}:
		default:
		}
	})
	defer stop()
	for {
		// The signals are taken before moved is called, so a change made while the caller reads is never missed.
		changed, shifted := b.moves.next(), b.host.Shifted()
		watch.Set(watched(cfg)...)
		moved()
		var timer *time.Timer
		var poll <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(watchPoll)
			poll = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-settings:
		case <-changed:
		case <-shifted:
		case <-poll:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}
