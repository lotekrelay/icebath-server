package server

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
)

// TestReceiptsAnswerARepeatOnce verifies that a request sent again with the same request ID gets the first answer, a copy of it, without
// the work running again, that another scope, another ID or no ID runs the work, that a failed request leaves no receipt, and that a
// request ID longer than RequestIDMost is refused.
func TestReceiptsAnswerARepeatOnce(t *testing.T) {
	var made Receipts[*wrapperspb.StringValue]
	var runs atomic.Int32
	work := func() (*wrapperspb.StringValue, error) {
		return wrapperspb.String("made " + strconv.Itoa(int(runs.Add(1)))), nil
	}
	ctx := t.Context()
	first, err := made.Once(ctx, "default", "request-a", work)
	if err != nil || first.GetValue() != "made 1" {
		t.Fatalf("first request = %v, %v, want made 1", first, err)
	}
	first.Value = "changed by the caller"
	again, err := made.Once(ctx, "default", "request-a", work)
	if err != nil || again.GetValue() != "made 1" || runs.Load() != 1 {
		t.Fatalf("repeated request = %v, %v after %d runs, want made 1 after one run", again, err, runs.Load())
	}
	if other, _ := made.Once(ctx, "work", "request-a", work); other.GetValue() != "made 2" {
		t.Errorf("the same ID in another scope = %v, want made 2", other)
	}
	if other, _ := made.Once(ctx, "default", "request-b", work); other.GetValue() != "made 3" {
		t.Errorf("another ID = %v, want made 3", other)
	}
	for want := 4; want <= 5; want++ {
		if bare, _ := made.Once(ctx, "default", "", work); bare.GetValue() != "made "+strconv.Itoa(want) {
			t.Errorf("a request with no ID = %v, want made %d", bare, want)
		}
	}
	refused := errors.New("refused")
	if _, err := made.Once(ctx, "default", "request-c", func() (*wrapperspb.StringValue, error) { return nil, refused }); !errors.Is(err, refused) {
		t.Fatalf("a failing request = %v, want its own error", err)
	}
	if retried, err := made.Once(ctx, "default", "request-c", work); err != nil || retried.GetValue() != "made 6" {
		t.Errorf("a request repeating a failed one = %v, %v, want made 6", retried, err)
	}
	long := strings.Repeat("x", RequestIDMost+1)
	if _, err := made.Once(ctx, "default", long, work); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a request ID of %d bytes = %v, want InvalidArgument", len(long), err)
	}
	if runs.Load() != 6 {
		t.Errorf("the work ran %d times, want 6", runs.Load())
	}
}

// TestReceiptsWaitForTheFirstRequest verifies that a repeat arriving while the first request with its ID still runs waits for it and
// gets its answer, that a repeat whose caller stops waiting is cancelled, and that a repeat of a first request that fails does the work.
func TestReceiptsWaitForTheFirstRequest(t *testing.T) {
	var made Receipts[*wrapperspb.StringValue]
	var runs atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	slow := func() (*wrapperspb.StringValue, error) {
		runs.Add(1)
		close(started)
		<-release
		return wrapperspb.String("slow"), nil
	}
	ctx := t.Context()
	done := make(chan *wrapperspb.StringValue, 1)
	go func() {
		answer, _ := made.Once(ctx, "default", "request-a", slow)
		done <- answer
	}()
	<-started
	waited, stop := context.WithCancel(ctx)
	stop()
	if _, err := made.Once(waited, "default", "request-a", slow); connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("a repeat whose caller stopped waiting = %v, want Canceled", err)
	}
	repeated := make(chan *wrapperspb.StringValue, 1)
	go func() {
		answer, _ := made.Once(ctx, "default", "request-a", slow)
		repeated <- answer
	}()
	close(release)
	for _, got := range []chan *wrapperspb.StringValue{done, repeated} {
		select {
		case answer := <-got:
			if answer.GetValue() != "slow" {
				t.Errorf("answer = %v, want slow", answer)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a request under the receipt never answered")
		}
	}
	if runs.Load() != 1 {
		t.Errorf("the work ran %d times, want once", runs.Load())
	}

	failing, letFail := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = made.Once(ctx, "default", "request-b", func() (*wrapperspb.StringValue, error) {
			close(failing)
			<-letFail
			return nil, errors.New("refused")
		})
	}()
	<-failing
	after := make(chan *wrapperspb.StringValue, 1)
	go func() {
		answer, _ := made.Once(ctx, "default", "request-b", func() (*wrapperspb.StringValue, error) { return wrapperspb.String("again"), nil })
		after <- answer
	}()
	close(letFail)
	select {
	case answer := <-after:
		if answer.GetValue() != "again" {
			t.Errorf("a repeat of a failed request = %v, want again", answer)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a repeat of a failed request never answered")
	}
}

// TestReceiptsForgetTheOldest verifies that a Receipts keeps the answers of the latest ReceiptsKept request IDs and runs the work again
// for an ID older than those.
func TestReceiptsForgetTheOldest(t *testing.T) {
	var made Receipts[*wrapperspb.StringValue]
	var runs atomic.Int32
	work := func() (*wrapperspb.StringValue, error) {
		return wrapperspb.String(strconv.Itoa(int(runs.Add(1)))), nil
	}
	ctx := t.Context()
	for i := range ReceiptsKept + 1 {
		if _, err := made.Once(ctx, "default", "request-"+strconv.Itoa(i), work); err != nil {
			t.Fatal(err)
		}
	}
	if kept, _ := made.Once(ctx, "default", "request-"+strconv.Itoa(ReceiptsKept), work); kept.GetValue() != strconv.Itoa(ReceiptsKept+1) {
		t.Errorf("the newest ID = %v, want its first answer %d", kept, ReceiptsKept+1)
	}
	if forgotten, _ := made.Once(ctx, "default", "request-0", work); forgotten.GetValue() != strconv.Itoa(ReceiptsKept+2) {
		t.Errorf("the oldest ID = %v, want the work run again as %d", forgotten, ReceiptsKept+2)
	}
}

// TestTheLedgerAnswersARepeatAfterARestart verifies that a request sent again with the same request ID gets the first answer without the
// work running again. Fresh receipts over the same ledger file give the first answer too, which is the case after the restart that the work
// causes. The work runs for another request ID, for another scope and without a request ID. Failed work leaves nothing behind, an answer
// that the caller marks as not lasting is not on disk, and an answer given ledgerFor ago or longer is forgotten.
func TestTheLedgerAnswersARepeatAfterARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service", "requests.json")
	var runs atomic.Int32
	work := func() (*wrapperspb.StringValue, error) {
		return wrapperspb.String("run " + strconv.Itoa(int(runs.Add(1)))), nil
	}
	ctx := t.Context()
	l := NewLedger(path)
	var receipts Receipts[*wrapperspb.StringValue]
	if first, err := receipts.OnceLasting(ctx, l, "folder-a", "request-a", nil, work); err != nil || first.GetValue() != "run 1" {
		t.Fatalf("first request = %v, %v, want run 1", first, err)
	}
	if again, err := receipts.OnceLasting(ctx, l, "folder-a", "request-a", nil, work); err != nil || again.GetValue() != "run 1" || runs.Load() != 1 {
		t.Errorf("the same request sent again = %v, %v after %d runs, want run 1 after one run", again, err, runs.Load())
	}
	// Fresh receipts over the same file stand for the server that takes the settings folder over after a restart.
	var restarted Receipts[*wrapperspb.StringValue]
	if after, err := restarted.OnceLasting(ctx, NewLedger(path), "folder-a", "request-a", nil, work); err != nil || after.GetValue() != "run 1" ||
		runs.Load() != 1 {
		t.Errorf("the same request sent again after a restart = %v, %v after %d runs, want run 1 after one run", after, err, runs.Load())
	}
	for i, c := range []struct{ scope, id string }{{"folder-a", "request-b"}, {"folder-b", "request-a"}, {"folder-a", ""}} {
		if other, err := receipts.OnceLasting(ctx, l, c.scope, c.id, nil, work); err != nil || other.GetValue() != "run "+strconv.Itoa(i+2) {
			t.Errorf("request %q in scope %q = %v, %v, want run %d", c.id, c.scope, other, err, i+2)
		}
	}
	refused := errors.New("refused")
	failing := func() (*wrapperspb.StringValue, error) { return nil, refused }
	if _, err := receipts.OnceLasting(ctx, l, "folder-a", "request-c", nil, failing); !errors.Is(err, refused) {
		t.Fatalf("a failing request = %v, want its own error", err)
	}
	fresh := NewLedger(path)
	if retried, err := restarted.OnceLasting(ctx, fresh, "folder-a", "request-c", nil, work); err != nil || retried.GetValue() != "run 5" {
		t.Errorf("a request repeating a failed one after a restart = %v, %v, want run 5", retried, err)
	}
	brief := func() bool { return false }
	if once, err := receipts.OnceLasting(ctx, l, "folder-a", "request-d", brief, work); err != nil || once.GetValue() != "run 6" {
		t.Fatalf("a request with an answer that does not last = %v, %v, want run 6", once, err)
	}
	if again, err := receipts.OnceLasting(ctx, l, "folder-a", "request-d", brief, work); err != nil || again.GetValue() != "run 6" {
		t.Errorf("the same request sent again to the same server = %v, %v, want run 6", again, err)
	}
	if after, err := restarted.OnceLasting(ctx, fresh, "folder-a", "request-d", brief, work); err != nil || after.GetValue() != "run 7" {
		t.Errorf("the same request sent again after a restart = %v, %v, want run 7", after, err)
	}
	data, err := proto.Marshal(wrapperspb.String("run 0"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.UpdateJSON(path, 0o600, func(held *map[string]entry) error {
		if *held == nil {
			*held = map[string]entry{}
		}
		(*held)["folder-a\x00request-old"] = entry{Answer: data, At: time.Now().Add(-ledgerFor - time.Minute)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if aged, err := restarted.OnceLasting(ctx, fresh, "folder-a", "request-old", nil, work); err != nil || aged.GetValue() != "run 8" {
		t.Errorf("a request with an answer given longer than ledgerFor ago = %v, %v, want run 8", aged, err)
	}
}

// TestTheLedgerHoldsTheNewestAnswers verifies that a ledger that would hold more than ledgerMost answers drops the oldest one.
func TestTheLedgerHoldsTheNewestAnswers(t *testing.T) {
	l := NewLedger(filepath.Join(t.TempDir(), "service", "requests.json"))
	given := time.Now().Add(-time.Hour)
	if err := fsx.UpdateJSON(l.path, 0o600, func(held *map[string]entry) error {
		*held = map[string]entry{}
		for i := range ledgerMost {
			data, err := proto.Marshal(wrapperspb.String(strconv.Itoa(i)))
			if err != nil {
				return err
			}
			(*held)["scope-a\x00request-"+strconv.Itoa(i)] = entry{Answer: data, At: given.Add(time.Duration(i) * time.Second)}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	l.Keep("scope-a\x00request-new", wrapperspb.String("new"))
	if _, ok := Recall[*wrapperspb.StringValue](l, "scope-a\x00request-0"); ok {
		t.Error("the oldest answer is still held past ledgerMost answers")
	}
	for _, key := range []string{"scope-a\x00request-1", "scope-a\x00request-new"} {
		if _, ok := Recall[*wrapperspb.StringValue](l, key); !ok {
			t.Errorf("the answer under %q is gone, want only the oldest dropped", key)
		}
	}
}
