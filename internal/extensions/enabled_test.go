package extensions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath-server/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath-server/v2/internal/hooks"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	webconfig "github.com/lotekrelay/icebath-server/v2/internal/web/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// idleProcess is an extension process that registers nothing and answers its load until it is stopped.
type idleProcess struct {
	reader *io.PipeReader
	writer *io.PipeWriter
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *idleProcess) Read(b []byte) (int, error)  { return p.reader.Read(b) }
func (p *idleProcess) Write(b []byte) (int, error) { return p.writer.Write(b) }
func (p *idleProcess) Done() <-chan struct{}       { return p.done }
func (p *idleProcess) Err() error                  { return nil }
func (p *idleProcess) Stop() error {
	p.cancel()
	p.writer.Close()
	p.reader.Close()
	<-p.done
	return nil
}

// idleRuntime starts idle processes for program extensions.
type idleRuntime struct{}

func (idleRuntime) Name() string { return Program }

func (idleRuntime) Start(ctx context.Context, _ Spec) (Process, error) {
	hostIn, extOut := io.Pipe()
	extIn, hostOut := io.Pipe()
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	conn := wire.NewConn(extIn, extOut, func(_ context.Context, frame *protocolv1.Frame) (proto.Message, error) {
		if _, loading := frame.GetBody().(*protocolv1.Frame_Load); loading {
			return &protocolv1.Registrations{Protocol: wire.Version}, nil
		}
		return nil, nil
	})
	go func() {
		defer close(done)
		defer extOut.Close()
		defer extIn.Close()
		conn.Run(runCtx)
	}()
	return &idleProcess{reader: hostIn, writer: hostOut, cancel: cancel, done: done}, nil
}

// seedRemoved writes a fresh cached catalog of cfg's profile that recalled the named extensions, so nothing is fetched.
func seedRemoved(t *testing.T, cfg *config.Config, recalled ...string) {
	t.Helper()
	doc := document{Entries: []documentEntry{}}
	for _, name := range recalled {
		doc.Removed = append(doc.Removed, Removed{Name: name, Reason: "It sent data it did not disclose."})
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(cfg.GetString(extensionsconfig.CatalogURL)))
	path := filepath.Join(cacheFolder(cfg, "catalogs"), hex.EncodeToString(sum[:8])+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestEnablingThroughSettingsActsLikeTurn verifies that writing an extension's enabled setting through a guarded write turns it on as
// Turn does and refuses a recalled extension as Turn does, and that an edit of the settings file that turns a running extension off
// stops it and tells listeners, while a pass that finds nothing changed tells nobody.
func TestEnablingThroughSettingsActsLikeTurn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	h := New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	h.Register(Parts{Run: []Runtime{idleRuntime{}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Close()
		tm.Close()
		cfg.Close()
	})
	seedRemoved(t, cfg, "recalled")
	installAt(t, cfg, "sample", "name: sample\ntitle: Sample\nruntime: program\nentry: [run.bin]\n")
	installAt(t, cfg, "recalled", "name: recalled\ntitle: Recalled\n")
	heard := make(chan string, 64)
	stop := h.Listen(func(profile string) {
		select {
		case heard <- profile:
		default:
		}
	})
	defer stop()
	drain := func() {
		for {
			select {
			case <-heard:
			default:
				return
			}
		}
	}

	// A guarded write turns the extension on as Turn does, and listeners hear of it.
	key := extensionsconfig.Of("sample", extensionsconfig.Enabled)
	if err := cfg.Change(key, true); err != nil {
		t.Fatalf("Change(%s, true) = %v", key, err)
	}
	if !On(cfg, "sample") {
		t.Errorf("%s is off after a guarded write turned it on", key)
	}
	select {
	case <-heard:
	default:
		t.Error("turning sample on through its setting told no listener")
	}
	// A recalled extension is refused that way too, and stays off.
	if err := cfg.Change(extensionsconfig.Of("recalled", extensionsconfig.Enabled), true); err == nil ||
		!strings.Contains(err.Error(), "Remove it with /extensions remove recalled") {
		t.Errorf("turning a recalled extension on through its setting = %v, want Turn's refusal", err)
	}
	if On(cfg, "recalled") {
		t.Error("a recalled extension was turned on through its setting")
	}

	// The extension runs, and an edit of the settings file (a write no guard sees) turns it off.
	if _, ok := h.Guest(cfg, "sample"); !ok {
		t.Fatal("sample did not start")
	}
	h.reconcile(cfg)
	drain()
	if err := cfg.Set(key, false); err != nil {
		t.Fatal(err)
	}
	h.reconcile(cfg)
	if _, running := h.Runs(cfg.Profile(), "sample"); running {
		t.Error("sample still runs after the settings file turned it off")
	}
	select {
	case <-heard:
	default:
		t.Error("the settings file turning sample off told no listener")
	}
	drain()
	h.reconcile(cfg)
	select {
	case profile := <-heard:
		t.Errorf("a pass that found nothing changed told listeners of %s", profile)
	default:
	}
}

// TestACatalogCheckHoldsNoProfile verifies that reading the catalog over the network does not hold the profile against a rename or delete,
// and that a catalog fetched for a profile that was stopped meanwhile is not written into the profile's folder, where it would bring a
// deleted folder back.
func TestACatalogCheckHoldsNoProfile(t *testing.T) {
	asked, release := make(chan struct{}, 4), make(chan struct{})
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"entries":[]}`)
	}))
	t.Cleanup(catalog.Close)
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: true},
		{Key: webconfig.FakeIPRanges, Title: "Fake IP ranges", Default: []string{}},
	}}})
	tm := terminal.New(cfg, hooks.New(cfg))
	h := New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Close()
		tm.Close()
		cfg.Close()
	})
	if err := cfg.Set(extensionsconfig.CatalogURL, catalog.URL+"/catalog.json"); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(cfg.GetString(extensionsconfig.CatalogURL)))
	kept := filepath.Join(cacheFolder(cfg, "catalogs"), hex.EncodeToString(sum[:8])+".json")
	// read asks for the catalog in the background and returns once the request reached the catalog's server.
	read := func() chan error {
		done := make(chan error, 1)
		go func() {
			_, _, err := h.Offered(t.Context(), cfg, true)
			done <- err
		}()
		select {
		case <-asked:
		case err := <-done:
			t.Fatalf("Offered ended before it asked the catalog: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("Offered never asked the catalog")
		}
		return done
	}
	answered := func(done chan error) {
		t.Helper()
		release <- struct{}{}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Offered = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Offered never returned")
		}
	}

	// The profile is stopped while the request still runs. A rename or a delete also stops it first.
	done := read()
	if why := h.Holds("default"); why != "" {
		t.Errorf("Holds() while the catalog is read = %q, want nothing held", why)
	}
	if err := h.Stop("default"); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	answered(done)
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Errorf("the catalog fetched before the stop is in the profile's folder (%v), want it left out", err)
	}

	// A catalog read with no stop in between is kept.
	answered(read())
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the catalog was not kept in the profile's folder: %v", err)
	}
}

// Commits in the sample extension: the installed commit, and the newer commit the catalog lists.
const (
	installedCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	listedCommit    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// listing returns a host, its profile's settings, and under. The profile has the sample extension installed from a catalog that lists a
// newer commit as a default extension. under runs work in the background, returns once work waits for the catalog's answer, and gives a
// function that lets work finish.
func listing(t *testing.T) (h *Extensions, cfg *config.Config, under func(work func()) (finish func())) {
	t.Helper()
	asked, release := make(chan struct{}, 4), make(chan struct{})
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"entries":[{"name":"sample","title":"Sample","tier":"official","default":true,"repo":"https://example.test/sample",`+
			`"commit":"`+listedCommit+`"}]}`)
	}))
	t.Cleanup(catalog.Close)
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg = config.New(dir)
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: true},
		{Key: webconfig.FakeIPRanges, Title: "Fake IP ranges", Default: []string{}},
	}}})
	tm := terminal.New(cfg, hooks.New(cfg))
	h = New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Close()
		tm.Close()
		cfg.Close()
	})
	if err := cfg.Set(extensionsconfig.CatalogURL, catalog.URL+"/catalog.json"); err != nil {
		t.Fatal(err)
	}
	installAt(t, cfg, "sample", "name: sample\ntitle: Sample\n")
	record, err := json.Marshal(Record{Source: FromCatalog, Entry: "sample", Tier: "official", Commit: installedCommit, Installed: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Folder(cfg), "sample", recordFile), record, 0o644); err != nil {
		t.Fatal(err)
	}
	return h, cfg, func(work func()) func() {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			work()
		}()
		select {
		case <-asked:
		case <-done:
			t.Fatal("the work ended before it asked the catalog")
		case <-time.After(10 * time.Second):
			t.Fatal("the work never asked the catalog")
		}
		return func() {
			t.Helper()
			release <- struct{}{}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the work never ended after the catalog answered")
			}
		}
	}
}

// TestAnUpdateCheckKeepsNothingForAStoppedProfile verifies that an update check answers without an update and stores nothing under the
// profile's name when the profile is stopped during the check. A rename or a delete stops it first. A check with no stop in between finds
// and stores the newer commit the catalog lists.
func TestAnUpdateCheckKeepsNothingForAStoppedProfile(t *testing.T) {
	h, cfg, under := listing(t)
	var found map[string]Available
	var err error
	check := func() { found, err = h.CheckUpdates(t.Context(), cfg) }
	finish := under(check)
	if err := h.Stop("default"); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	finish()
	if err != nil || len(found) > 0 || len(h.Updates(cfg)) > 0 {
		t.Errorf("CheckUpdates across a stop = %+v, %v with %+v stored, want nothing found or stored", found, err, h.Updates(cfg))
	}
	under(check)()
	stored := h.Updates(cfg)["sample"]
	if err != nil || len(found) != 1 || stored.From != installedCommit || stored.To != listedCommit || stored.Checked.IsZero() {
		t.Errorf("CheckUpdates = %+v, %v with %+v stored, want the listed commit", found, err, stored)
	}
	// A later check that is stopped leaves what an earlier one stored.
	finish = under(check)
	if err := h.Stop("default"); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	finish()
	if again := h.Updates(cfg)["sample"]; again.To != stored.To || !again.Checked.Equal(stored.Checked) {
		t.Errorf("update after a check across a stop = %+v, want %+v as it was", again, stored)
	}
}

// TestTheRecordOfDefaultsIsNotWrittenAfterAStop verifies that the list of default extensions a profile was given is not written when the
// profile was stopped while the catalog was read, even when the profile is used again by then, and that it is written otherwise.
func TestTheRecordOfDefaultsIsNotWrittenAfterAStop(t *testing.T) {
	h, cfg, under := listing(t)
	attend := func() {
		h.mu.Lock()
		h.attended["default"] = true
		h.mu.Unlock()
	}
	give := func() { h.defaults(t.Context(), cfg) }
	record := filepath.Join(Folder(cfg), givenFile)
	attend()
	finish := under(give)
	if err := h.Stop("default"); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	attend()
	finish()
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("the record of default extensions was written after a stop (%v), want it left out", err)
	}
	under(give)()
	if given := readGiven(cfg); len(given) != 1 || given[0] != "sample" {
		t.Errorf("default extensions recorded = %q, want sample", given)
	}
}
