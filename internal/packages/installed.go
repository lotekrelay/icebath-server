package packages

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
)

// Dependency describes an installed package tracked by OSV across the store, Python sets, and side environments.
type Dependency struct {
	// Ecosystem (PyPI, npm, crates.io, Go) and ecosystem-specific name and version.
	Ecosystem, Name, Version string
	// Human-readable owner label (program, Python set, or environment).
	Of string
	// Package or extra name used to update this dependency, empty if updated only globally.
	Update string
	// True if shared across all profiles.
	Shared bool
}

// Dependencies inspects installed store packages, the packages that a package manager installed beside them, Python extras, and side
// environments for the active profile. It does not run subprocesses.
func (h *Packages) Dependencies(cfg *config.Config) ([]Dependency, error) {
	var out []Dependency
	var errs []error
	byName, extras := h.index()
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		errs = append(errs, err)
	} else {
		for _, name := range slices.Sorted(maps.Keys(byName)) {
			p := byName[name]
			got, ok := f.get(name)
			if ok && p.Via != nil {
				for _, d := range p.Via.brought(s.entry(got.Entry), got.Version) {
					d.Of, d.Update, d.Shared = "program "+p.Name, p.Name, true
					out = append(out, d)
				}
			}
			if p.Ecosystem == "" || !ok || got.Version == "" {
				continue
			}
			version := got.Version
			// Strip Debian epoch/revision on Termux to recover the upstream version.
			if p.termux(got.Target) {
				version = termuxUpstream(version)
			}
			out = append(out, Dependency{Ecosystem: p.Ecosystem, Name: cmp.Or(p.Project, p.Name), Version: version,
				Of: "program " + p.Name, Update: p.Name, Shared: true})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(extras)) {
		e := extras[name]
		found, err := distributions(filepath.Join(h.extrasRoot(), e.Name))
		errs = append(errs, err)
		for _, d := range found {
			out = append(out, Dependency{Ecosystem: "PyPI", Name: d[0], Version: d[1], Of: "Python set " + cmp.Or(e.Title, e.Name),
				Update: e.Name, Shared: true})
		}
	}
	if entries, err := os.ReadDir(environmentsDir(cfg)); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			found, err := distributions(filepath.Join(environmentsDir(cfg), entry.Name()))
			errs = append(errs, err)
			for _, d := range found {
				out = append(out, Dependency{Ecosystem: "PyPI", Name: d[0], Version: d[1], Of: "Python environment " + entry.Name()})
			}
		}
	}
	return out, errors.Join(errs...)
}

// brought returns the packages that a package manager installed into entry, with their ecosystem. They include the package itself at
// version. pnpm and yarn do not leave a list that icebath reads, so for them brought knows only the package itself.
func (v *Via) brought(entry, version string) []Dependency {
	var out []Dependency
	switch v.With {
	case ViaNode:
		for _, d := range NodeModules(entry) {
			out = append(out, Dependency{Ecosystem: "npm", Name: d[0], Version: d[1]})
		}
		if len(out) == 0 && v.Module != "" {
			out = append(out, Dependency{Ecosystem: "npm", Name: v.Module, Version: version})
		}
	case ViaPython:
		for _, d := range distributionsIn(filepath.Join(entry, "venv")) {
			out = append(out, Dependency{Ecosystem: "PyPI", Name: d[0], Version: d[1]})
		}
	}
	return out
}

// distributions reads installed package names and versions from dist-info METADATA in the active venv under root.
func distributions(root string) ([][2]string, error) {
	record, err := selected(root)
	if err != nil || len(record) == 0 {
		return nil, err
	}
	generation, _ := record["generation"].(string)
	return distributionsIn(filepath.Join(root, generation, "venv")), nil
}

// distributionsIn reads installed package names and versions from dist-info METADATA in venv.
func distributionsIn(venv string) [][2]string {
	var infos []string
	for _, pattern := range []string{filepath.Join(venv, "lib", "python*", "site-packages", "*.dist-info"),
		filepath.Join(venv, "Lib", "site-packages", "*.dist-info")} {
		found, _ := filepath.Glob(pattern)
		infos = append(infos, found...)
	}
	var out [][2]string
	for _, info := range infos {
		if name, version := described(filepath.Join(info, "METADATA")); name != "" && version != "" {
			out = append(out, [2]string{name, version})
		}
	}
	return out
}

// described extracts Name and Version headers from a dist-info METADATA file.
func described(path string) (string, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var name, version string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			break
		}
		if value, ok := strings.CutPrefix(line, "Name:"); ok && name == "" {
			name = strings.TrimSpace(value)
		}
		if value, ok := strings.CutPrefix(line, "Version:"); ok && version == "" {
			version = strings.TrimSpace(value)
		}
	}
	return name, version
}

// NodeModules reads installed npm package names and versions from node_modules/.package-lock.json or package-lock.json.
func NodeModules(tree string) [][2]string {
	var lock struct {
		Packages map[string]struct {
			Version string `json:"version"`
			Link    bool   `json:"link"`
		} `json:"packages"`
	}
	for _, path := range []string{filepath.Join(tree, "node_modules", ".package-lock.json"), filepath.Join(tree, "package-lock.json")} {
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &lock) != nil || len(lock.Packages) == 0 {
			continue
		}
		var out [][2]string
		for _, key := range slices.Sorted(maps.Keys(lock.Packages)) {
			entry := lock.Packages[key]
			at := strings.LastIndex(key, "node_modules/")
			if at < 0 || entry.Link || entry.Version == "" {
				continue
			}
			out = append(out, [2]string{key[at+len("node_modules/"):], entry.Version})
		}
		return out
	}
	return nil
}
