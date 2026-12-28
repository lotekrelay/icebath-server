package tree

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/worktrees"
	projectsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/projects/v1"
	sessionsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/sessions/v1"
)

// TestSnapshotEndsWithAProjectChange verifies that a cached snapshot serves pages only while the projects stand as they did when it was
// built, and never when they could not be read.
func TestSnapshotEndsWithAProjectChange(t *testing.T) {
	snap := &snapshot{made: time.Now(), stale: map[string]bool{}, catalog: "digest-a"}
	if !snap.serves("project-a", "digest-a") {
		t.Error("serves() refused a snapshot of unchanged projects")
	}
	if snap.serves("project-a", "digest-b") {
		t.Error("serves() kept serving after a project changed")
	}
	if unread := (&snapshot{made: time.Now(), stale: map[string]bool{}}); unread.serves("project-a", "") {
		t.Error("serves() served a snapshot whose projects could not be read")
	}
}

// TestForgetDropsEverySnapshot verifies that Forget drops and closes the snapshots of every profile.
func TestForgetDropsEverySnapshot(t *testing.T) {
	trees := New()
	stopped := 0
	for _, profile := range []string{"profile-a", "profile-b"} {
		trees.keep(profile, &snapshot{stale: map[string]bool{}, stop: func() { stopped++ }}, true)
	}
	trees.Forget()
	if len(trees.snapshots) != 0 || len(trees.order) != 0 || stopped != 2 {
		t.Errorf("Forget() left %d snapshots and %d profiles, stopped %d feeds", len(trees.snapshots), len(trees.order), stopped)
	}
}

type emptyStore struct {
	sessions.Store
}

func (emptyStore) BySource(context.Context, *sessionsv1.Filter) (map[string]int, error) {
	return map[string]int{}, nil
}

func (emptyStore) Bare(context.Context, *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return nil, false, nil
}

// TestBuildPropagatesPanicAndHonorsWaitCancel verifies that a recovered panic in build is returned to both the leader and concurrent
// followers, and cancelling a waiting leader releases its followers with the context error.
func TestBuildPropagatesPanicAndHonorsWaitCancel(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	src := Source{Config: cfg, Store: emptyStore{}, Projects: nil}
	ask := Ask{Window: 10}

	// Fill build slots so the leader queues and a follower deterministically joins the same call before build runs.
	trees := New()
	for range buildSlots {
		trees.slots <- struct{}{}
	}
	leaderErr := make(chan error, 1)
	go func() {
		_, err := trees.Build(t.Context(), src, ask)
		leaderErr <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		trees.mu.Lock()
		queued := len(trees.builds) > 0
		trees.mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for leader to queue build")
		}
		time.Sleep(time.Millisecond)
	}
	followerErr := make(chan error, 1)
	go func() {
		_, err := trees.Build(t.Context(), src, ask)
		followerErr <- err
	}()
	for range buildSlots {
		<-trees.slots
	}
	for label, ch := range map[string]chan error{"leader": leaderErr, "follower": followerErr} {
		select {
		case err := <-ch:
			if err == nil || !strings.Contains(err.Error(), "project tree build panic") {
				t.Errorf("%s error = %v, want project tree build panic", label, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s result", label)
		}
	}

	// Cancelling a leader waiting for a build slot releases queued followers and cleans up the slot entry.
	for range buildSlots {
		trees.slots <- struct{}{}
	}
	defer func() {
		for range buildSlots {
			<-trees.slots
		}
	}()
	cancelCtx, cancel := context.WithCancel(t.Context())
	leaderCanceled := make(chan error, 1)
	go func() {
		_, err := trees.Build(cancelCtx, src, ask)
		leaderCanceled <- err
	}()
	var queued *call
	deadline = time.Now().Add(5 * time.Second)
	for {
		trees.mu.Lock()
		for _, s := range trees.builds {
			if s.queued != nil {
				queued = s.queued
				break
			}
		}
		trees.mu.Unlock()
		if queued != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for cancellable leader to queue")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-leaderCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled leader error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled leader")
	}
	select {
	case <-queued.done:
		if !errors.Is(queued.err, context.Canceled) {
			t.Errorf("cancelled queued call error = %v, want context.Canceled", queued.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled leader did not close c.done to release followers")
	}
	trees.mu.Lock()
	remaining := len(trees.builds)
	trees.mu.Unlock()
	if remaining != 0 {
		t.Errorf("trees.builds has %d entries after cancel, want 0", remaining)
	}
}

// TestWorktreesStandInTheLaneOfTheirPurpose verifies that a session in a worktree is placed on a lane with a kind and an owner when the
// worktree's maker said why it was made. An owner's worktrees that are shown together share one lane, which comes last in the repository,
// also after they were removed. A worktree without a stated purpose, the main checkout and a paged tree keep their lanes.
func TestWorktreesStandInTheLaneOfTheirPurpose(t *testing.T) {
	const repo = "/work/app"
	made := map[string]worktrees.Purposed{}
	for _, tree := range []worktrees.Purposed{
		{Path: repo + "/.worktrees/one", Repo: repo, Purpose: worktrees.Purpose{Kind: worktrees.KindTask, Owner: "errands", Title: "Errands",
			Shared: true}},
		{Path: repo + "/.worktrees/gone", Repo: repo, Purpose: worktrees.Purpose{Kind: worktrees.KindTask, Owner: "errands", Title: "Errands",
			Shared: true}},
		{Path: repo + "/.worktrees/own", Repo: repo, Purpose: worktrees.Purpose{Kind: worktrees.KindSession, Owner: "session-a"}},
	} {
		made[tree.Path] = tree
	}
	live := []string{repo + "/.worktrees/one", repo + "/.worktrees/own", repo + "/.worktrees/hand"}
	in := Input{Hydrate: true, Exists: func(path string) bool { return path == repo },
		Resolve: func(path string) (Checkout, bool) {
			if path == repo {
				return Checkout{Repo: repo, Tree: repo, Main: true}, true
			}
			return Checkout{Repo: repo, Tree: path}, slices.Contains(live, path)
		},
		Purpose: func(path string) (worktrees.Purposed, bool) { tree, ok := made[path]; return tree, ok }}
	for i, dir := range append([]string{repo + "/.worktrees/gone", repo}, live...) {
		in.Sessions = append(in.Sessions, &sessionsv1.Session{Id: strconv.Itoa(i), Directory: dir, GitRoot: repo, GitBranch: "main"})
	}
	built := Build(in)
	if len(built.Nodes) != 1 || len(built.Nodes[0].GetRepos()) != 1 {
		t.Fatalf("Build = %v, want one project with one repository", built.Nodes)
	}
	lanes := map[string]*projectsv1.TreeLane{}
	listed := built.Nodes[0].GetRepos()[0].GetLanes()
	for _, lane := range listed {
		lanes[lane.GetId()] = lane
	}
	errands := lanes[repo+"::owner::errands"]
	if errands.GetCount() != 2 || errands.GetKind() != worktrees.KindTask || errands.GetOwner() != "errands" || !errands.GetShared() ||
		errands.GetLabel() != "Errands" || listed[len(listed)-1] != errands {
		t.Errorf("the errands lane = %v among %v, want both worktrees on it and it last", errands, listed)
	}
	if own := lanes[repo+"/.worktrees/own"]; own.GetKind() != worktrees.KindSession || own.GetOwner() != "session-a" || own.GetShared() {
		t.Errorf("the lane for a session's worktree = %v, want its kind and owner", own)
	}
	if hand := lanes[repo+"/.worktrees/hand"]; hand.GetCount() != 1 || hand.GetKind() != "" || hand.GetOwner() != "" {
		t.Errorf("the lane for a worktree without a stated purpose = %v, want a blank kind and owner", hand)
	}
	if trunk := lanes[repo+"::branch::main"]; !trunk.GetMain() || trunk.GetCount() != 1 || trunk.GetKind() != "" {
		t.Errorf("the main checkout lane = %v, want only its own session", trunk)
	}
}
