package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// dir returns the profile's folder for what language servers keep, such as the PowerShell bundle and session files.
func (m *Servers) dir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "lsp")
}

// Cache lifetime for binary lookups used by status reporting.
const lookFresh = 2 * time.Second

// look caches PATH and program store lookups for a profile.
type look struct {
	m   *Servers
	cfg *config.Config
	// Creation time and process PATH when the cache was created.
	made    time.Time
	process string

	mu     sync.Mutex
	path   string
	pathed bool
	// Paths, kept in found by command for the commands on PATH and in stored by program name for the managed programs. An empty path means
	// the program was not found.
	found  map[string]string
	stored map[string]string
}

// fresh creates an unshared binary lookup cache.
func (m *Servers) fresh(cfg *config.Config) *look {
	return &look{m: m, cfg: cfg, made: time.Now(), process: os.Getenv("PATH"), found: map[string]string{}, stored: map[string]string{}}
}

// recent returns a cached lookup if it is still within lookFresh and PATH has not changed.
func (m *Servers) recent(cfg *config.Config) *look {
	profile, process := cfg.Profile(), os.Getenv("PATH")
	m.looksMu.Lock()
	defer m.looksMu.Unlock()
	if l := m.looks[profile]; l != nil && l.process == process && time.Since(l.made) < lookFresh {
		return l
	}
	l := m.fresh(cfg)
	m.looks[profile] = l
	return l
}

// lookAgain invalidates the cached binary lookup for profile.
func (m *Servers) lookAgain(profile string) {
	m.looksMu.Lock()
	defer m.looksMu.Unlock()
	delete(m.looks, profile)
}

// searchPath returns the child environment's PATH for this profile.
func (l *look) searchPath() string {
	l.mu.Lock()
	path, pathed := l.path, l.pathed
	l.mu.Unlock()
	if pathed {
		return path
	}
	env := l.m.terminal.ChildEnv(l.cfg, nil)
	key, _ := terminal.PathKey(env)
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.pathed {
		l.path, l.pathed = env[key], true
	}
	return l.path
}

// which returns the first executable found on searchPath for names.
func (l *look) which(names ...string) string {
	for _, name := range names {
		l.mu.Lock()
		path, looked := l.found[name]
		l.mu.Unlock()
		if !looked {
			path = packages.Which(name, l.searchPath())
			l.mu.Lock()
			l.found[name] = path
			l.mu.Unlock()
		}
		if path != "" {
			return path
		}
	}
	return ""
}

// managed returns the command that runs the managed program name, or "" when it is not installed. A copy at an earlier pin still runs.
func (l *look) managed(name string) string {
	l.mu.Lock()
	path, looked := l.stored[name]
	l.mu.Unlock()
	if looked {
		return path
	}
	if got, err := l.m.packages.Installed(name, true); err == nil && got != nil {
		path = got.Binary
	}
	l.mu.Lock()
	l.stored[name] = path
	l.mu.Unlock()
	return path
}

// installs remembers the installs on first use that failed, so each is tried once per profile and program while the server runs.
type installs struct {
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	failed map[string]bool
}

// lock returns the lock that lets one install of id run at a time.
func (i *installs) lock(id string) *sync.Mutex {
	i.mu.Lock()
	defer i.mu.Unlock()
	lock := i.locks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		i.locks[id] = lock
	}
	return lock
}

// tried reports whether an install of id failed before.
func (i *installs) tried(id string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.failed[id]
}

// fail remembers that an install of id failed.
func (i *installs) fail(id string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.failed[id] = true
}

// install returns the command that runs the language server program name. When auto is set and the program is not installed, the packages
// host installs it first.
func (m *Servers) install(ctx context.Context, cfg *config.Config, name string, auto bool) string {
	if found := m.fresh(cfg).managed(name); found != "" || !auto {
		return found
	}
	id := cfg.Profile() + "\x00" + name
	lock := m.installs.lock(id)
	lock.Lock()
	defer lock.Unlock()
	if found := m.fresh(cfg).managed(name); found != "" || m.installs.tried(id) {
		return found
	}
	// With the Autoinstall setting on, the user approves the language server itself. A runtime or package manager it needs is another
	// program, and nobody is there to approve that one while a file is checked.
	ctx = packages.WithConsent(ctx, func(_ context.Context, program, _ string) error {
		if program == name {
			return nil
		}
		return fmt.Errorf("%s needs %s, which is installed only when you ask for it. Install both with /programs install %s.", name, program, name)
	})
	path, err := m.packages.Stored(ctx, cfg, name, true)
	m.lookAgain(cfg.Profile())
	if err != nil {
		m.installs.fail(id)
		m.logf(zerolog.WarnLevel, "[install] %s", strs.Full(err.Error()))
	}
	return path
}

// lack says why a server was not installed. Servers with the same lack are told together.
type lack struct {
	// What is missing, such as yarn, or empty for any other failure
	what string
	// How to get it, or how the install failed
	say string
	// True for a server that a person installs, where say is the whole text
	byHand bool
	// Setting key and value that lift the block, both empty when no setting does
	setting, value string
}

// text says for servers what blocks them and what to do about it.
func (l lack) text(servers []string) string {
	names := strs.And(servers)
	switch {
	case l.byHand:
		return l.say
	case l.what == "":
		return names + " could not be installed. " + l.say
	case len(servers) == 1:
		return names + " needs " + l.what + ". " + l.say
	}
	return names + " need " + l.what + ". " + l.say
}

// lacking works out from step, the failed step of an install through the packages host, what the language server program name lacks.
func (m *Servers) lacking(name string, step packages.Step) lack {
	failure := step.Failure
	if failure == nil {
		return lack{say: strs.Full(strings.TrimPrefix(step.Detail, name+": "))}
	}
	if l := failure.Lack; l != nil {
		return lack{what: l.What, say: l.Say, setting: l.Setting, value: l.Value}
	}
	said := strings.TrimPrefix(failure.Error(), failure.Package+": ")
	if failure.Log != "" {
		said += " Full output saved to " + failure.Log + "."
	}
	if failure.Package == name {
		return lack{say: said}
	}
	// A runtime or package manager the server needs failed, and every server that needs it is blocked by the same thing.
	if _, err := m.packages.Package(failure.Package); err == nil {
		return lack{what: failure.Package, say: "icebath could not set up " + failure.Package + ". " + said}
	}
	return lack{say: "icebath could not set up the " + failure.Package + ". " + said}
}

// installing passes the lines of one server's install on to out and keeps the step that failed.
type installing struct {
	out    func(text string)
	mu     sync.Mutex
	failed *packages.Step
}

func (i *installing) Line(text string, _ packages.Tone) { i.out(text + "\n") }

func (i *installing) Status(string) {}

// Live reports true, so progress arrives as Status, which has no place in the text of an answer, rather than as lines.
func (i *installing) Live() bool { return true }

func (i *installing) Stepped(step packages.Step) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !step.OK {
		i.failed = &step
	}
}

func (i *installing) Warned(message string) { i.out(message + "\n") }

func (i *installing) Refused(detail string) { i.out(detail + "\n") }

// last returns the step that failed, or nil when the run recorded none.
func (i *installing) last() *packages.Step {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.failed
}

// provide has the packages host install the program that is srv, as /programs install does, and returns its command or what blocks it.
func (m *Servers) provide(ctx context.Context, cfg *config.Config, srv *server, out func(text string)) (string, *lack) {
	run := &installing{out: out}
	_, err := m.packages.Install(ctx, cfg, packages.InstallArgs{Names: []string{srv.managed}}, run)
	m.lookAgain(cfg.Profile())
	if err != nil {
		message, known := m.packages.Failed(err)
		if !known {
			message = strs.Full(err.Error())
		}
		return "", &lack{say: message}
	}
	if step := run.last(); step != nil {
		l := m.lacking(srv.managed, *step)
		return "", &l
	}
	if path := m.fresh(cfg).managed(srv.managed); path != "" {
		return path, nil
	}
	return "", &lack{say: "/programs history says how the install ended."}
}

// warnings returns configuration warnings for active servers, such as missing shellcheck.
func (l *look) warnings(s *service) []string {
	const bash = "bash-language-server"
	if s.settings.disabled[bash] {
		return nil
	}
	if _, text := shellcheckWarning(shellcheckOf(s.settings.inits[bash], l.which)); text != "" {
		return []string{text}
	}
	return nil
}
