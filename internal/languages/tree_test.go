package languages

import (
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/languages/internal/guard"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// speakers are the catalog directories in the repository: the host's directory, and the terminal client's directory when the tree has a
// terminal client. The client's directory has the client's own words.
var speakers = spoken()

// spoken returns the host's catalog directory, and the terminal client's catalog directory when it is a folder in the tree.
func spoken() []string {
	out := []string{guard.Host}
	if root, err := guard.Root(); err == nil && fsx.IsDir(filepath.Join(root, filepath.FromSlash(guard.Client))) {
		out = append(out, guard.Client)
	}
	return out
}

// read parses and type-checks the repository tree once against every speaker's domains.
var read = sync.OnceValues(func() (*guard.Tree, error) {
	root, err := guard.Root()
	if err != nil {
		return nil, err
	}
	facts := guard.Facts{Copy: guard.HostCopy()}
	maps.Copy(facts.Copy, guard.ClientCopy())
	for _, catalogs := range speakers {
		speaker, err := guard.ReadSpeaker(root, catalogs)
		if err != nil {
			return nil, err
		}
		facts.Domains = append(facts.Domains, speaker.Domains...)
	}
	return guard.Read(root, "", facts)
})

// readTree returns the scanned source tree or skips if parsing failed (reported by TestEveryGoFileParses).
func readTree(t *testing.T) *guard.Tree {
	t.Helper()
	tr, err := read()
	if why := guard.Skip(tr, err); why != "" {
		t.Skip(why)
	}
	return tr
}

// hostFiles loads all host catalog files once.
var hostFiles = sync.OnceValues(func() (guard.Files, []string) {
	root, err := guard.Root()
	if err != nil {
		return nil, []string{err.Error()}
	}
	return guard.LoadCatalogs(root, guard.Host)
})

// clientFiles loads all terminal client catalog files once. The result is empty when the tree does not have a terminal client.
var clientFiles = sync.OnceValues(func() (guard.Files, []string) {
	root, err := guard.Root()
	if err != nil {
		return nil, []string{err.Error()}
	}
	if !slices.Contains(speakers, guard.Client) {
		return guard.Files{}, nil
	}
	return guard.LoadCatalogs(root, guard.Client)
})

// readCatalogs returns loaded host catalogs or skips if any catalog file failed to parse.
func readCatalogs(t *testing.T) guard.Files {
	t.Helper()
	files, problems := hostFiles()
	if len(problems) > 0 {
		t.Skipf("%d catalog files failed to parse (reported by TestCatalogFilesAreWhole)", len(problems))
	}
	return files
}

// readSpeakers returns every speaker's loaded catalogs by catalog directory, or skips if any catalog file failed to parse.
func readSpeakers(t *testing.T) map[string]guard.Files {
	t.Helper()
	client, problems := clientFiles()
	if len(problems) > 0 {
		t.Skipf("%d catalog files failed to parse (reported by TestCatalogFilesAreWhole)", len(problems))
	}
	files := map[string]guard.Files{guard.Host: readCatalogs(t)}
	if slices.Contains(speakers, guard.Client) {
		files[guard.Client] = client
	}
	return files
}

// TestEveryGoFileParses verifies that all Go source files in the scanned tree parse cleanly.
func TestEveryGoFileParses(t *testing.T) {
	tr, err := read()
	if err != nil {
		t.Fatalf("failed to load source tree: %v", err)
	}
	for _, unread := range tr.Unread {
		t.Errorf("%s: failed to parse Go file", unread)
	}
}

// TestNoTextLeftOutside verifies that user-facing sentences in whole domains use localization calls.
func TestNoTextLeftOutside(t *testing.T) {
	for _, outside := range readTree(t).Outside {
		t.Error(outside.String())
	}
}

// TestEveryMessageCallIsTyped verifies that every potential localization call is resolved by at least one build target.
func TestEveryMessageCallIsTyped(t *testing.T) {
	for _, call := range readTree(t).Untyped {
		t.Error(call.String())
	}
}
