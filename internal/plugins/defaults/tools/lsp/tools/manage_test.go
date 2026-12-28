package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	packagesconfig "github.com/lotekrelay/icebath-server/v2/internal/packages/config"
	lspconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/config"
	lsppackages "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/packages"
	toolsconfig "github.com/lotekrelay/icebath-server/v2/internal/tools/config"
)

// managed creates a temporary config and LSP manager with initial YAML config text.
func managed(t *testing.T, text string) (*Servers, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(dir, "runtime"))
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	lspconfig.Register(cfg)
	pm := packages.New(cfg)
	lsppackages.Register(&pm.Registry, nil)
	m := newServers(nil, pm)
	t.Cleanup(func() { m.Close() })
	cfg.Register(sections{})
	guard(cfg, m)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return m, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// looked seeds an empty binary lookup cache for cfg's profile.
func looked(m *Servers, cfg *config.Config) {
	m.looksMu.Lock()
	defer m.looksMu.Unlock()
	m.looks[cfg.Profile()] = &look{m: m, cfg: cfg.In(cfg.Profile()), made: time.Now(), process: os.Getenv("PATH"), pathed: true,
		found: map[string]string{}, stored: map[string]string{}}
}

// Fixture config with env references, custom server settings, and built-in server overrides.
const servers = "tools:\n  trusted_workspaces:\n    - ${LSP_TEST_ROOT}/code\n" +
	"  lsp:\n    exclude_roots:\n      - ${LSP_TEST_ROOT}/vendor\n" +
	"    servers:\n      # custom server\n      mine:\n" +
	"        command: ${LSP_TEST_ROOT}/bin/mine --stdio\n        extensions:\n          - .mine\n" +
	"        description: Mine, from ${LSP_TEST_ROOT}\n" +
	"        env:\n          # auth token\n          MINE_TOKEN: ${MINE_TOKEN}\n          LITERAL: a-literal-secret\n" +
	"      gopls:\n        env:\n          GOPROXY: direct\n"

func TestServersListTheirVariablesMasked(t *testing.T) {
	_, cfg, _ := managed(t, servers)
	t.Setenv("MINE_TOKEN", "a-token-never-shown")
	t.Setenv("LSP_TEST_ROOT", "/opt/lsp-test")
	_, setting, _ := cfg.Setting(lspconfig.Servers)
	listed, _ := cfg.Listed(setting).(map[string]any)
	want := map[string]any{
		"gopls": map[string]any{"env": map[string]any{"GOPROXY": config.Hidden}},
		"mine": map[string]any{"command": "${LSP_TEST_ROOT}/bin/mine --stdio", "extensions": []any{".mine"},
			"description": "Mine, from ${LSP_TEST_ROOT}", "env": map[string]any{"MINE_TOKEN": "${MINE_TOKEN}", "LITERAL": config.Hidden}},
	}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("listed servers = %v, want %v", listed, want)
	}
	// Each server's settings derive from the same schema, with env vars marked secret.
	for key, secret := range map[string]bool{"tools.lsp.servers.mine.env": true, "tools.lsp.servers.gopls.env": true,
		"tools.lsp.servers.mine.command": false, "tools.lsp.servers.gopls.command": false, "tools.lsp.servers.mine.description": false} {
		_, field, ok := cfg.Setting(key)
		if !ok || config.Secretive(field) != secret {
			t.Fatalf("%s field = %+v, ok = %v", key, field, ok)
		}
	}
	_, env, _ := cfg.Setting("tools.lsp.servers.mine.env")
	if got := cfg.Listed(env); !reflect.DeepEqual(got, map[string]any{"MINE_TOKEN": "${MINE_TOKEN}", "LITERAL": config.Hidden}) {
		t.Fatalf("listed env = %v", got)
	}
}

func TestFieldWritesChangeThatField(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	// Updating a single field preserves comments and env references in other fields.
	if err := cfg.Change("tools.lsp.servers.mine.command", "new-ls --stdio"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "command: ${LSP_TEST_ROOT}/bin/mine --stdio", "command: new-ls --stdio", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after field change, file =\n%s\nwant:\n%s", got, want)
	}
	before = file(t, path)
	if err := m.Turn(cfg, "gopls", false); err != nil {
		t.Fatal(err)
	}
	want = strings.Replace(before, "          GOPROXY: direct\n", "          GOPROXY: direct\n        disabled: true\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after Turn(false), file =\n%s\nwant:\n%s", got, want)
	}
	if err := m.Turn(cfg, "gopls", true); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("after Turn(true), file =\n%s\nwant:\n%s", got, before)
	}
	// Individual env vars are updated by dotted key.
	if err := cfg.Change("tools.lsp.servers.gopls.env.GOPROXY", "off-site"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "GOPROXY: direct", "GOPROXY: off-site", 1); got != want {
		t.Fatalf("after env change, file =\n%s\nwant:\n%s", got, want)
	}
	// Built-in servers reject extension edits, and empty entries are pruned.
	before = file(t, path)
	if err := cfg.Change("tools.lsp.servers.gopls.extensions", []any{".x"}); err == nil {
		t.Fatal("expected built-in server to reject extensions edit")
	}
	if err := cfg.Change("tools.lsp.servers.gopls.env", nil); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      gopls:\n        env:\n          GOPROXY: off-site\n", "", 1); got != want {
		t.Fatalf("after clearing env, file =\n%s\nwant:\n%s", got, want)
	}
}

func TestVariablesSavedAsListedKeepTheFile(t *testing.T) {
	_, cfg, path := managed(t, servers)
	_, env, _ := cfg.Setting("tools.lsp.servers.mine.env")
	keep := func(sent any) {
		t.Helper()
		if err := cfg.Plan(env, "", env.Key, sent, sent, sent).Keep(); err != nil {
			t.Fatal(err)
		}
	}
	// Saving the listed map unchanged preserves masked secrets in the file.
	before := file(t, path)
	listed, _ := cfg.Listed(env).(map[string]any)
	keep(listed)
	if got := file(t, path); got != before {
		t.Fatalf("saving unchanged listing modified file:\n%s", got)
	}
	// Adding and updating env vars modifies only those entries while preserving masked secrets.
	listed["ADDED"] = "plain"
	listed["MINE_TOKEN"] = "${env:MINE_TOKEN}"
	keep(listed)
	want := strings.Replace(before, "MINE_TOKEN: ${MINE_TOKEN}", "MINE_TOKEN: ${env:MINE_TOKEN}", 1)
	want = strings.Replace(want, "          LITERAL: a-literal-secret\n", "          LITERAL: a-literal-secret\n          ADDED: plain\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after env update, file =\n%s\nwant:\n%s", got, want)
	}
}

func TestRenameKeepsTheServer(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	first := m.service(cfg)
	if first.byID("mine") == nil {
		t.Fatal("custom server 'mine' not registered")
	}
	m.warnOnce("custom:mine", "a warning about mine")
	looked(m, cfg)
	if err := cfg.Rename("tools.lsp.servers.mine", "yours"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      mine:\n", "      yours:\n", 1); got != want {
		t.Fatalf("after rename, file =\n%s\nwant:\n%s", got, want)
	}
	// The service reloads under the new server name, shuts down the old service, and clears cached state.
	now := m.service(cfg)
	if now == first || now.byID("yours") == nil || now.byID("mine") != nil {
		t.Fatal("service did not switch to renamed server")
	}
	for deadline := time.Now().Add(5 * time.Second); first.ctx.Err() == nil && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if first.ctx.Err() == nil {
		t.Fatal("old service still running after rename")
	}
	m.looksMu.Lock()
	kept := m.looks[cfg.Profile()]
	m.looksMu.Unlock()
	m.announce.mu.Lock()
	warned := m.announce.warned["custom:mine"]
	m.announce.mu.Unlock()
	if kept != nil || warned {
		t.Fatal("stale look cache or warning state remained after rename")
	}
	// Renaming an env var preserves its position and value.
	before = file(t, path)
	if err := cfg.Rename("tools.lsp.servers.yours.env.LITERAL", "RENAMED"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "LITERAL: a-literal-secret", "RENAMED: a-literal-secret", 1); got != want {
		t.Fatalf("after env rename, file =\n%s\nwant:\n%s", got, want)
	}
	// Reject renames to duplicate names, built-in names, invalid names, or renaming built-in servers to custom names.
	before = file(t, path)
	for _, rename := range [][2]string{{"yours", "gopls"}, {"yours", "pyright"}, {"yours", "Yours"}, {"gopls", "mygo"}} {
		if err := cfg.Rename("tools.lsp.servers."+rename[0], rename[1]); err == nil {
			t.Fatalf("expected rename %s -> %s to fail", rename[0], rename[1])
		}
	}
	if got := file(t, path); got != before {
		t.Fatalf("rejected renames modified file:\n%s", got)
	}
	// Built-in overrides can be moved to another built-in server name in place.
	if err := cfg.Rename("tools.lsp.servers.gopls", "pyright"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      gopls:\n", "      pyright:\n", 1); got != want {
		t.Fatalf("after built-in override move, file =\n%s\nwant:\n%s", got, want)
	}
}

func TestTableSavedRenamedAndChangedKeepsTheEntry(t *testing.T) {
	_, cfg, path := managed(t, servers)
	before := file(t, path)
	_, setting, _ := cfg.Setting(lspconfig.Servers)
	listed, _ := cfg.Listed(setting).(map[string]any)
	// Rename the server, update its command, and preserve masked env vars from the listing.
	entry, _ := listed["mine"].(map[string]any)
	delete(listed, "mine")
	entry["command"] = "renamed-ls --stdio"
	listed["yours"] = entry
	if err := cfg.Plan(setting, "", setting.Key, listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "      mine:\n", "      yours:\n", 1)
	want = strings.Replace(want, "command: ${LSP_TEST_ROOT}/bin/mine --stdio", "command: renamed-ls --stdio", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after table save, file =\n%s\nwant:\n%s", got, want)
	}
}

func TestStatusShowsWhatIsWritten(t *testing.T) {
	other := "      other:\n        command: ${LSP_TEST_NEVER_SET}/bin/other\n        extensions:\n          - .other\n"
	m, cfg, _ := managed(t, servers+other)
	t.Setenv("LSP_TEST_ROOT", "/opt/lsp-test")
	looked(m, cfg)
	report := m.Report(cfg)
	if !slices.Equal(report.Excludes, []string{"${LSP_TEST_ROOT}/vendor"}) ||
		!slices.Equal(report.Trusted, []string{"${LSP_TEST_ROOT}/code"}) {
		t.Fatalf("excludes = %v, trusted = %v", report.Excludes, report.Trusted)
	}
	byID := map[string]ServerState{}
	for _, st := range report.Servers {
		byID[st.ID] = st
	}
	mine := byID["mine"]
	if mine.Command != "${LSP_TEST_ROOT}/bin/mine --stdio" || mine.Description != "Mine, from ${LSP_TEST_ROOT}" ||
		!slices.Equal(mine.Extensions, []string{".mine"}) || !mine.Added {
		t.Fatalf("custom server state = %+v", mine)
	}
	if mine.Install != "Install ${LSP_TEST_ROOT}/bin/mine manually; custom servers are not installed automatically." {
		t.Fatalf("mine.Install = %q", mine.Install)
	}
	// An unset env reference in command reports the missing variable instead of suggesting an install.
	if install := byID["other"].Install; !strings.HasPrefix(install, "LSP_TEST_NEVER_SET is not set") {
		t.Fatalf("other.Install = %q", install)
	}
	// Runtime config expands env references.
	s := m.service(cfg)
	if !slices.Equal(s.settings.commands["mine"], []string{"/opt/lsp-test/bin/mine", "--stdio"}) ||
		!slices.Equal(s.settings.excludes, []string{"/opt/lsp-test/vendor"}) {
		t.Fatalf("resolved command = %v, excludes = %v", s.settings.commands["mine"], s.settings.excludes)
	}
}

func TestTrustAddsToTheListAsWritten(t *testing.T) {
	_, cfg, path := managed(t, servers)
	t.Setenv("LSP_TEST_ROOT", "/opt/lsp-test")
	before := file(t, path)
	// Skip folders that are already trusted via env references and append new ones while preserving list formatting.
	if err := addTrusted(cfg, []string{"/opt/lsp-test/code", "/srv/project"}); err != nil {
		t.Fatal(err)
	}
	line := "- ${LSP_TEST_ROOT}/code\n"
	at := strings.Index(before, line)
	indent := before[strings.LastIndex(before[:at], "\n")+1 : at]
	if got, want := file(t, path), strings.Replace(before, indent+line, indent+line+indent+"- /srv/project\n", 1); got != want {
		t.Fatalf("after addTrusted, file =\n%s\nwant:\n%s", got, want)
	}
	before = file(t, path)
	if err := addTrusted(cfg, []string{"/srv/project", "/opt/lsp-test/code"}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("duplicate addTrusted modified file:\n%s", got)
	}
}

func TestUnknownInstallerIsToldAsWritten(t *testing.T) {
	m, cfg, _ := managed(t, servers)
	if err := cfg.Set(lspconfig.PackageManager, "${LSP_TEST_PM}"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LSP_TEST_PM", "bogus")
	// Installing a Node server asks for the installer before it downloads anything.
	pm, err := lsppackages.Manager(cfg)
	if err == nil {
		t.Fatalf("expected unknown package manager to be rejected, got %q", pm)
	}
	if !strings.Contains(err.Error(), "“${LSP_TEST_PM}”") || strings.Contains(err.Error(), "bogus") {
		t.Fatalf("unexpected blocker message: %q", err)
	}
	if ok, err := m.packages.Install(t.Context(), cfg, packages.InstallArgs{Names: []string{lsppackages.Pyright}}, nil); ok || err != nil {
		t.Fatalf("installing pyright with an unknown installer = %v, %v, want it refused", ok, err)
	}
	if runs := m.packages.History(cfg); len(runs) != 1 || len(runs[0].Steps) != 1 || !strings.Contains(runs[0].Steps[0].Detail, "“${LSP_TEST_PM}”") {
		t.Fatalf("the refused install left %+v, want one failed step naming the installer as written", runs)
	}
	_, blocked := m.provide(t.Context(), cfg, m.service(cfg).byID("pyright"), func(string) {})
	if blocked == nil {
		t.Fatal("pyright was installed with an unknown installer")
	}
	if blocked.what != "npm, pnpm or yarn" || blocked.setting != lspconfig.PackageManager || blocked.value != "npm" {
		t.Fatalf("unexpected blocker: %+v", blocked)
	}
	if !strings.Contains(blocked.say, "“${LSP_TEST_PM}”") || strings.Contains(blocked.say, "bogus") {
		t.Fatalf("unexpected blocker message: %q", blocked.say)
	}
}

// TestServersBlockedByTheSameThingShareANeed verifies that servers stopped by the same missing runtime or the same setting are told in one
// need, in the order they were tried, with the setting and value that lift it, and that a server whose own install failed is told alone.
func TestServersBlockedByTheSameThingShareANeed(t *testing.T) {
	m, _, _ := managed(t, "")
	blocked := func(server, program string, failure *packages.InstallError) attempt {
		l := m.lacking(program, packages.Step{Name: program, Detail: failure.Error(), Failure: failure})
		return attempt{server: server, lack: &l}
	}
	npm := packages.Failure(packages.NPM, "The download failed.", "Try again.")
	off := packages.Failure(lsppackages.Ty, "Requires uv.", "Turn on Download when needed.")
	off.Lack = &packages.Lack{What: "uv", Say: "Turn on Download when needed.", Setting: packagesconfig.LazyInstalls, Value: "true"}
	own := packages.Failure(lsppackages.Gopls, "go ended with exit code 1.", "none")
	own.Log = "/srv/gopls.log"
	got := gather([]attempt{blocked("pyright", lsppackages.Pyright, npm), blocked("ty", lsppackages.Ty, off), {server: "mine", path: "/srv/mine"},
		blocked("gopls", lsppackages.Gopls, own), blocked("dockerfile-ls", lsppackages.Dockerfile, npm),
		{server: "clangd", lack: &lack{say: "Install clangd.", byHand: true}}})
	want := Outcome{Installed: []Installed{{Server: "mine", Path: "/srv/mine"}}, Done: "Installed mine.", Needs: []Need{
		{Servers: []string{"pyright", "dockerfile-ls"}, Text: "pyright and dockerfile-ls need npm. icebath could not set up npm. The download failed. Try again."},
		{Servers: []string{"ty"}, Text: "ty needs uv. Turn on Download when needed.", Setting: packagesconfig.LazyInstalls, Value: "true"},
		{Servers: []string{"gopls"}, Text: "gopls could not be installed. Go ended with exit code 1. Full output saved to /srv/gopls.log."},
		{Servers: []string{"clangd"}, Text: "Install clangd.", ByHand: true}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("gather = %+v, want %+v", got, want)
	}
}

// TestEntriesOfBuiltInServersKeepTheirFileDetection verifies that a built-in server entry refuses the fields only custom servers have,
// named in words, refuses unknown fields and accepts the fields every server has.
func TestEntriesOfBuiltInServersKeepTheirFileDetection(t *testing.T) {
	for field, want := range map[string]string{
		lspconfig.Extensions:  "gopls uses built-in file detection, so its file types cannot be changed.",
		lspconfig.RootMarkers: "gopls uses built-in file detection, so its project files cannot be changed.",
		"surprise":            `Unknown language server setting "surprise".`,
	} {
		if err := checkEntry("gopls", map[string]any{field: []any{}}, nil); err == nil || err.Error() != want {
			t.Errorf("checkEntry(gopls, %s) = %v, want %q", field, err, want)
		}
	}
	if err := checkEntry("gopls", map[string]any{lspconfig.Env: map[string]any{"GOPROXY": "direct"}}, nil); err != nil {
		t.Errorf("checkEntry(gopls, env) = %v, want it accepted", err)
	}
}

// TestServersNameTheirPrograms verifies that the packages host declares a program for each language server icebath installs, and that
// icebath looks for the server under that program's command. It also verifies that installers have display names, and that a server icebath
// does not install says how to install it.
func TestServersNameTheirPrograms(t *testing.T) {
	m, cfg, _ := managed(t, "")
	s := m.service(cfg)
	programs := map[string]string{}
	for _, srv := range builtins() {
		if srv.managed == "" {
			if srv.install == "" {
				t.Errorf("%s has neither a program nor instructions to install it", srv.id)
			}
			continue
		}
		programs[srv.id] = srv.managed
		p, err := m.packages.Package(srv.managed)
		if err != nil {
			t.Errorf("%s refers to a program that is not declared: %v", srv.id, err)
			continue
		}
		if p.Via == nil || !slices.Contains(srv.names, p.Via.Program) || p.Holds == nil || !p.OffPath || !p.Optional {
			t.Errorf("%s has the program %+v, want one kept off PATH, held to the server's computer and run as one of %v", srv.id, p.Via, srv.names)
		}
	}
	for id, want := range map[string]string{"typescript": lsppackages.TypeScript, "vue-language-server": lsppackages.Vue, "gopls": lsppackages.Gopls,
		"dockerfile-ls": lsppackages.Dockerfile, "rust-analyzer": ""} {
		if programs[id] != want {
			t.Errorf("%s has the program %q, want %q", id, programs[id], want)
		}
	}
	for id, want := range map[string]string{"pyright": "npm", "gopls": "Go", "ty": "uv"} {
		if got := s.installer(s.byID(id)); got != want {
			t.Errorf("%s has the installer %q, want %q", id, got, want)
		}
	}
	if m.Drop(lsppackages.Gopls) != 0 {
		t.Error("Drop stopped a language server while none runs")
	}
}

// TestDiagnosticsReadTheirSeverity verifies that LSP severities are named with unknown ones read as errors, that tsserver categories
// map to LSP severities, and that missing-attribute diagnostics are recognized for each Python type checker.
func TestDiagnosticsReadTheirSeverity(t *testing.T) {
	for severity, want := range map[int]string{0: "ERROR", 2: "WARN", 4: "HINT", 9: "ERROR"} {
		if got := (diagnostic{Severity: severity, Message: "unused"}).format(); got != want+" [1:1] unused" {
			t.Errorf("format with severity %d = %q, want %s [1:1] unused", severity, got, want)
		}
	}
	for category, want := range map[string]int{"error": 1, "warning": 2, "suggestion": 4} {
		if got, ok := tsSeverity(category); !ok || got != want {
			t.Errorf("tsSeverity(%q) = %d, %v, want %d", category, got, ok, want)
		}
	}
	if _, ok := tsSeverity("odd"); ok {
		t.Error("tsSeverity knows the category odd")
	}
	for code, message := range map[string]string{"attr-defined": `"Foo" has no attribute "bar"`,
		"missing-attribute":          "Foo has no attribute bar",
		"reportAttributeAccessIssue": `Cannot access attribute "bar" for class "Foo": Attribute "bar" is unknown`} {
		if !isMissingAttribute(diagnostic{Code: text(code), Message: text(message)}) {
			t.Errorf("diagnostic %s %q is not a missing attribute", code, message)
		}
	}
	if isMissingAttribute(diagnostic{Code: "attr-defined", Message: "is unknown"}) {
		t.Error("attr-defined diagnostic without its marker is a missing attribute")
	}
}

// TestServersKnowTheirLanguages verifies that files get their extension's language ID, compound extensions first and plain text
// otherwise, that built-in servers are found by ID and extension, that compiler options removed in TypeScript 7 are found, and that the
// client declares UTF-16 positions.
func TestServersKnowTheirLanguages(t *testing.T) {
	var none *server
	for path, want := range map[string]string{"web/app.tsx": "typescriptreact", "views/home.blade.php": "blade", "main.go": "go",
		"Makefile": "plaintext"} {
		if got := none.languageFor(path); got != want {
			t.Errorf("languageFor(%q) = %q, want %q", path, got, want)
		}
	}
	if !builtin("gopls") || builtin("nope") || !builtinHandles(".rs") || builtinHandles(".nope") {
		t.Error("built-in servers should include gopls and handle .rs, and nothing named nope or handling .nope")
	}
	for _, options := range []map[string]any{{"baseUrl": "."}, {"target": "ES5"}, {"esModuleInterop": false}} {
		if !usesRemovedOption(options) {
			t.Errorf("usesRemovedOption(%v) = false, want true", options)
		}
	}
	if usesRemovedOption(map[string]any{"esModuleInterop": true, "target": "es2022", "strict": true}) || usesRemovedOption("not options") {
		t.Error("usesRemovedOption found a removed option in supported options")
	}
	general, _ := capabilities()["general"].(map[string]any)
	if encodings, _ := general["positionEncodings"].([]string); !slices.Equal(encodings, []string{"utf-16"}) {
		t.Errorf("position encodings = %v, want utf-16", encodings)
	}
}
