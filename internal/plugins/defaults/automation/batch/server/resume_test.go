package server

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	batchconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/lotekrelay/icebath-server/v2/internal/runner"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	batchv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/batch/v1"
)

// resumable is a profile's batch service with a stopped batch "demo", which has a dataset of four prompts. dir is the batch folder. The
// runner does not have an agent driver, so every row it runs fails at once.
type resumable struct {
	batches *Batches
	// root is the settings folder's config, and cfg is the default profile's config
	root    *config.Config
	cfg     *config.Config
	dir     string
	prompts []string
}

// newResumable returns a resumable. Its batch file has the lines for the first two rows, but its checkpoint and its row file list all four
// rows as completed. A backup looks like this when the batch's first chunk finished after the batch file was copied and before the
// checkpoint was copied.
func newResumable(t *testing.T) *resumable {
	t.Helper()
	dir := fsx.Written(t.TempDir())
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	batchconfig.Register(cfg, Choices)
	toolset := tools.New(cfg, nil)
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, nil)
	host.Serve()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &resumable{batches: New(cfg, host, &toolset.Registry, nil, nil), root: cfg, cfg: cfg.In("default"),
		prompts: []string{"First prompt.", "Second prompt.", "Third prompt.", "Fourth prompt."}}
	s.batches.ctx = ctx
	t.Cleanup(func() {
		cancel()
		s.batches.group.Wait()
		host.Close()
		stores.Close()
		cfg.Close()
	})
	dataset := filepath.Join(dir, "prompts.jsonl")
	var lines []string
	for _, prompt := range s.prompts {
		lines = append(lines, `{"prompt":"`+prompt+`"}`)
	}
	if err := os.WriteFile(dataset, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.dir = filepath.Join(Folder(s.cfg), "demo")
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-time.Hour)
	record := &Record{Options: Options{Name: "demo", Dataset: dataset, Size: 4, Workers: 1, Restricted: true, Speed: "normal"},
		State: Stopped, Started: started, Ended: started.Add(time.Minute), Folder: s.dir}
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	for index, prompt := range s.prompts[:2] {
		line := `{"prompt_index":` + strconv.Itoa(index) + `,"conversations":[{"from":"system","value":"You are a helpful agent."},` +
			`{"from":"human","value":"` + prompt + `"},{"from":"gpt","value":"Done."}],"completed":true}`
		if err := appendLine(batchFile(s.dir, 0), []byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	for index, prompt := range s.prompts {
		if err := appendRow(s.dir, Row{Index: index, State: rowDone, Attempts: 1, Started: started, Ended: started, Prompt: prompt}); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := `{"run_name":"demo","completed_prompts":[0,1,2,3],"batch_stats":{"0":{"processed":4,"skipped":0,"discarded_no_reasoning":0}}}`
	if err := os.WriteFile(filepath.Join(s.dir, checkpointFile), []byte(checkpoint), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// finished waits until the batch name in s no longer runs in this process.
func (s *resumable) finished(name string) {
	if r := s.batches.going(s.cfg.Profile(), name); r != nil {
		<-r.over
	}
}

// resume continues the batch and waits for its run to end.
func (s *resumable) resume(t *testing.T) *Record {
	t.Helper()
	if _, err := s.batches.Continue(s.cfg, "demo"); err != nil {
		t.Fatal(err)
	}
	if r := s.batches.going(s.cfg.Profile(), "demo"); r != nil {
		<-r.over
	}
	record, err := s.batches.Record(s.cfg, "demo")
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// When the checkpoint lists a row as completed but the batch files lack its line, there is no trajectory to combine. A resumed batch runs
// that row again, and does not skip it and report the batch done without it. The rows with their lines there stay done.
func TestAResumedBatchRunsTheRowsItsCheckpointListsWithoutALine(t *testing.T) {
	s := newResumable(t)
	record := s.resume(t)
	if record.State != Done {
		t.Fatalf("the resumed batch ended %q (%s), want done", record.State, record.Reason)
	}
	rows := readRows(s.dir)
	for _, index := range []int{2, 3} {
		if row := rows[index]; row.State != rowFailed || !row.Started.After(record.Started.Add(-time.Second)) {
			t.Errorf("row %d without a line reads %q started %v, want it run again by the resumed batch (failed here, as no agent runs)",
				index, row.State, row.Started)
		}
	}
	if record.Failed != 2 || record.Skipped != 2 {
		t.Errorf("the resumed batch ran %d failed rows and skipped %d, want rows 2 and 3 run again and rows 0 and 1 skipped",
			record.Failed, record.Skipped)
	}
	cp, _ := readCheckpoint(s.dir, "demo")
	if cp.completed[2] || cp.completed[3] || !cp.completed[0] || !cp.completed[1] {
		t.Errorf("the checkpoint lists %v after the resumed batch, want rows 0 and 1 only", cp.completed)
	}
}

// A batch that finished with no failed rows has nothing left to run, and a run starts every count again, so Continue refuses it as a
// FailedPrecondition and leaves its record unchanged. Its job offers only remove. Once it has failed rows, its job offers resume and
// Continue runs them.
func TestContinueRefusesACompleteBatchAndKeepsItsCounts(t *testing.T) {
	s := newResumable(t)
	record, err := readRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	record.State, record.Total, record.Done = Done, 4, 4
	record.Usage = Usage{Input: 1200, Output: 300, Calls: 4, Cost: 0.5}
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(s.dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	const complete = "Batch demo is complete. Remove it or start another."
	if _, err := s.batches.Continue(s.cfg, "demo"); err == nil || err.Error() != complete ||
		connect.CodeOf(Refused(err)) != connect.CodeFailedPrecondition {
		t.Fatalf("Continue on a complete batch = %v, want FailedPrecondition saying %q", err, complete)
	}
	if s.batches.going(s.cfg.Profile(), "demo") != nil {
		t.Fatal("a refused Continue started the batch")
	}
	after, err := os.ReadFile(filepath.Join(s.dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("a refused Continue changed the batch record:\n%s\nwant\n%s", after, before)
	}
	offers := func(resumable bool) {
		t.Helper()
		record, err := s.batches.Record(s.cfg, "demo")
		if err != nil {
			t.Fatal(err)
		}
		job, batch := s.batches.current(s.cfg, record)
		if job.Stoppable || job.Resumable != resumable || !job.Removable {
			t.Errorf("the job for a batch with %d failed rows offers stop %v, resume %v, remove %v, want resume %v and remove", record.Failed,
				job.Stoppable, job.Resumable, job.Removable, resumable)
		}
		want := []string{ActionRemove}
		if resumable {
			want = []string{ActionContinue, ActionRemove}
		}
		if got := batch.GetActions(); !slices.Equal(got, want) {
			t.Errorf("actions for a batch with %d failed rows = %v, want %v", record.Failed, got, want)
		}
	}
	offers(false)
	record.Done, record.Failed = 2, 2
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	offers(true)
	if again := s.resume(t); again.Skipped != 2 {
		t.Errorf("the continued batch skipped %d rows, want the 2 completed rows", again.Skipped)
	}
}

// A Start over the RPC without a name takes the batch name from its dataset and makes it unique. It takes the batch settings for the
// optional fields it leaves unset, and keeps the fields it sets, even to their zero value.
func TestStartNamesABatchAfterItsDatasetAndTakesUnsetSettings(t *testing.T) {
	s := newResumable(t)
	demo, err := readRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	rpc := service{config: s.root, batches: s.batches}
	// A setting other than 0 tells a retries field left unset from one set to 0.
	if err := s.cfg.Set(batchconfig.Retries, 2); err != nil {
		t.Fatal(err)
	}
	defaults := Defaults(s.cfg)
	if defaults.Retries != 2 {
		t.Fatalf("the retries setting reads %d after setting it to 2", defaults.Retries)
	}
	// ran returns the options for the batch called started, once its run ended.
	ran := func(started *batchv1.StartResponse) *batchv1.Options {
		t.Helper()
		name := started.GetBatch().GetOptions().GetName()
		s.finished(name)
		read, err := rpc.Get(t.Context(), &batchv1.GetRequest{Profile: "default", Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if got := started.GetBatch().GetOptions(); !proto.Equal(got, read.GetOptions()) || !proto.Equal(got, read.GetBatch().GetOptions()) {
			t.Errorf("options from Start = %v, want the ones from Get: %v", got, read)
		}
		return started.GetBatch().GetOptions()
	}
	first, err := rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default", Options: &batchv1.Options{Dataset: demo.Dataset}})
	if err != nil {
		t.Fatal(err)
	}
	if got := ran(first); got.GetName() != "prompts" || int(got.GetRetries()) != defaults.Retries {
		t.Errorf("Start without a name = %q with %d retries, want prompts with the %d from the setting", got.GetName(), got.GetRetries(),
			defaults.Retries)
	}
	second, err := rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default",
		Options: &batchv1.Options{Dataset: demo.Dataset, Retries: proto.Int32(0)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := ran(second); got.GetName() != "prompts-2" || got.Retries == nil || got.GetRetries() != 0 {
		t.Errorf("second Start = %q with retries %v, want prompts-2 with the 0 asked for", got.GetName(), got.Retries)
	}
	_, err = rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default", Options: &batchv1.Options{Name: "demo", Dataset: demo.Dataset}})
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("Start under a taken name = %v, want AlreadyExists", err)
	}
}

// TestAStartSentAgainStartsOneBatch verifies that a start sent again with the same request ID gets the first batch without starting
// another, while another request ID and no request ID each start a new batch.
func TestAStartSentAgainStartsOneBatch(t *testing.T) {
	s := newResumable(t)
	demo, err := readRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	rpc := service{config: s.root, batches: s.batches}
	start := func(request string) string {
		t.Helper()
		started, err := rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default", Options: &batchv1.Options{Dataset: demo.Dataset},
			RequestId: request})
		if err != nil {
			t.Fatalf("Start with request ID %q: %v", request, err)
		}
		name := started.GetBatch().GetOptions().GetName()
		s.finished(name)
		return name
	}
	first := start("go-1")
	if again := start("go-1"); again != first {
		t.Fatalf("a start sent again answered batch %q, want %q", again, first)
	}
	if got := len(s.batches.Records(s.cfg)); got != 2 {
		t.Fatalf("the profile has %d batches after two starts with one request ID, want demo and %s", got, first)
	}
	other, bare := start("go-2"), start("")
	if other == first || bare == first || bare == other || len(s.batches.Records(s.cfg)) != 4 {
		t.Fatalf("another request ID started %q and none started %q beside %q, want three batches beside demo", other, bare, first)
	}
}

// TestAStartWithoutItsDatasetSaysWhatToGive verifies that a start is refused when its dataset does not exist or is a folder, with a
// sentence that quotes the dataset path and asks for the path to a JSONL file, and that it starts nothing.
func TestAStartWithoutItsDatasetSaysWhatToGive(t *testing.T) {
	s := newResumable(t)
	rpc := service{config: s.root, batches: s.batches}
	before := len(s.batches.Records(s.cfg))
	for _, dataset := range []string{filepath.Join(t.TempDir(), "gone.jsonl"), t.TempDir()} {
		_, err := rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default", Options: &batchv1.Options{Dataset: dataset}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "The dataset "+dataset+" ") ||
			!strings.Contains(err.Error(), "Give the path to a JSONL file with a prompt object on each line") {
			t.Errorf("Start with the dataset %s = %v, want it refused, asking for a JSONL file", dataset, err)
		}
	}
	if got := len(s.batches.Records(s.cfg)); got != before {
		t.Errorf("the refused starts left %d batches, want %d", got, before)
	}
}
