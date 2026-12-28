// Package packages declares the language servers icebath can install as programs, each through its own package manager.
package packages

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	lspconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
)

// Names of the language server programs.
const (
	Ty           = "ty"
	Pyright      = "pyright"
	Tsrs         = "tsrs"
	TypeScript   = "typescript-language-server"
	Vue          = "vue-language-server"
	Svelte       = "svelte-language-server"
	Astro        = "astro-language-server"
	YAML         = "yaml-language-server"
	Bash         = "bash-language-server"
	Intelephense = "intelephense"
	Dockerfile   = "dockerfile-language-server"
	Gopls        = "gopls"
)

// typescriptSDK is the last TypeScript 6.x package. The TypeScript-based servers cannot load a newer SDK.
const typescriptSDK = "typescript@6.0.3"

// servers declares the language servers and stops the running ones while their program is replaced.
type servers struct {
	packages.Declared
	// Stops the language servers that run a program and returns how many it stopped, or nil when none are kept running
	stop func(name string) int
}

// Pause stops the language servers that run the program name. The next edit that needs one starts it again, on the new files.
func (s servers) Pause(_ context.Context, name string) func() {
	if s.stop == nil || s.stop(name) == 0 {
		return nil
	}
	return func() {}
}

// Register declares every language server icebath can install. stop stops the running ones that use a program before it is replaced.
func Register(registry *packages.Registry, stop func(name string) int) {
	registry.Register(servers{stop: stop, Declared: packages.Declared{Tools: []packages.Package{
		through(Ty, "0.0.112", "Checks Python code with ty", packages.Via{With: packages.ViaPython, Module: "ty", Program: "ty"}),
		node(Pyright, "1.1.414", "Checks Python code with pyright", "pyright", "pyright-langserver"),
		node(Tsrs, "7.1.0-beta.tsrs3", "Checks JavaScript and TypeScript code with TypeScript 7", "tsrs", "tsrs"),
		node(TypeScript, "6.0.2", "Checks JavaScript and TypeScript code", "typescript-language-server", "typescript-language-server", typescriptSDK),
		node(Vue, "2.2.12", "Checks Vue files", "@vue/language-server", "vue-language-server", typescriptSDK),
		node(Svelte, "0.18.5", "Checks Svelte files", "svelte-language-server", "svelteserver"),
		node(Astro, "2.17.3", "Checks Astro files", "@astrojs/language-server", "astro-ls"),
		node(YAML, "2.0.0", "Checks YAML files", "yaml-language-server", "yaml-language-server"),
		node(Bash, "5.8.1", "Checks shell scripts", "bash-language-server", "bash-language-server"),
		node(Intelephense, "1.18.5", "Checks PHP code", "intelephense", "intelephense"),
		node(Dockerfile, "0.15.0", "Checks Dockerfiles", "dockerfile-language-server-nodejs", "docker-langserver"),
		gopls(),
	}}})
}

// through declares the language server name at version, installed the way via says. It keeps off PATH, so the commands a person and the
// agent run stay their own, and a run that names it is held to Managing.
func through(name, version, about string, via packages.Via) packages.Package {
	return packages.Package{Name: name, About: about, Feature: "Language servers", Section: lspconfig.Key, Optional: true, OffPath: true, NoProbe: true,
		Pin: packages.Pin{Version: version}, Via: &via, Holds: Managing}
}

// node declares a language server published as the Node package module, with the packages beside it. Its command is program. Its updates
// stay within the major version icebath knows how to run.
func node(name, version, about, module, program string, beside ...string) packages.Package {
	return through(name, version, about, packages.Via{With: packages.ViaNode, Module: module, Program: program, Beside: beside, Manager: Manager,
		ManagerKey: lspconfig.PackageManager, SameMajor: true})
}

func gopls() packages.Package {
	const module = "golang.org/x/tools/gopls"
	p := through(Gopls, "0.24.0", "Checks Go code", packages.Via{With: packages.ViaGo, Module: module, Program: "gopls"})
	p.Ecosystem, p.Project = "Go", module
	return p
}

// Manager returns the Node package manager that installs language servers for the profile in cfg, or an error that says how to set it.
func Manager(cfg *config.Config) (string, error) {
	switch manager := strings.ToLower(strings.TrimSpace(cfg.GetString(lspconfig.PackageManager))); manager {
	case "":
		return "npm", nil
	case "npm", "pnpm", "yarn":
		return manager, nil
	}
	written := strings.TrimSpace(cast.ToString(cfg.Written(lspconfig.PackageManager)))
	return "", errors.New("Set Installer under Advanced in /lsp to one of them, not “" + written + "”.")
}

// Managing refuses a caller that may not install, stop, add, turn, remove or trust the language servers of cfg's profile: only a client on
// the server's computer manages them, and a hosted profile does not have any there. LspService and /lsp check their callers with it, and
// PackageService and /programs check a caller who asks for a language server.
func Managing(ctx context.Context, cfg *config.Config) error {
	if !server.Local(ctx) {
		return connect.NewError(connect.CodePermissionDenied, "Language servers on the server's computer can only be managed from a client on that computer.")
	}
	if tools.HostedProfile(cfg) {
		return connect.NewError(connect.CodePermissionDenied, "Language servers on the server's computer are not available for a hosted profile.")
	}
	return nil
}
