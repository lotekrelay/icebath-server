package worktrees

import (
	"cmp"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
)

// Kinds of worktree purpose. A feature that makes worktrees may add another kind.
const (
	// A session starts in it, or had it made.
	KindSession = "session"
	// A subagent works in it.
	KindSubagent = "subagent"
	// A task somebody assigned is worked on in it.
	KindTask = "task"
)

// purposesName is the file in the icebath folder that says what each worktree from a feature is for. Every profile reads it, since a
// session from any profile can work in such a worktree. The file outlives the trees, so icebath can still place a session that worked in a
// removed worktree.
const purposesName = "worktree_purposes.json"

// purposesRest is how long a declared purpose stays after its tree is gone. purposesMax limits how many purposes the file keeps, and the
// oldest purposes are dropped first.
const (
	purposesRest = 90 * 24 * time.Hour
	purposesMax  = 2000
)

// Purpose says what a worktree is for and who owns it. The feature that made the tree declares both.
type Purpose struct {
	// Kind is what the tree is for, such as KindTask.
	Kind string `json:"kind"`
	// Owner is the tree's owner: a feature that makes its own trees, a session's conversation, or a subagent.
	Owner string `json:"owner"`
	// Title is the owner's display name, or empty.
	Title string `json:"title,omitempty"`
	// Shared reports that all the owner's trees in one repository are shown as one group.
	Shared bool `json:"shared,omitempty"`
	// Managed reports that the owner removes its trees itself, so pruning and upkeep leave them alone.
	Managed bool `json:"managed,omitempty"`
}

// Purposed is a worktree and its purpose.
type Purposed struct {
	Purpose
	// The tree's folder and its repository
	Path string    `json:"path"`
	Repo string    `json:"repo_root"`
	Made time.Time `json:"made,omitzero"`
}

// purposesFile is the stored form of the declared purposes, oldest first.
type purposesFile struct {
	Version int        `json:"version"`
	Trees   []Purposed `json:"trees"`
}

func (w *Worktrees) purposesPath() string { return filepath.Join(w.config.Dir(), purposesName) }

// Declare states what the worktree at path in repo is for. The feature that makes the tree calls it before git makes it, so no upkeep
// meets the tree without its purpose.
func (w *Worktrees) Declare(repo, path string, purpose Purpose) error {
	key, now := recordKey(path), time.Now()
	return fsx.UpdateJSON(w.purposesPath(), 0o600, func(file *purposesFile) error {
		at := slices.IndexFunc(file.Trees, func(known Purposed) bool { return recordKey(known.Path) == key })
		if at >= 0 && file.Trees[at].Purpose == purpose {
			return nil
		}
		file.Version = 1
		file.Trees = slices.DeleteFunc(file.Trees, func(known Purposed) bool {
			return recordKey(known.Path) == key || now.Sub(known.Made) > purposesRest && !fsx.IsDir(known.Path)
		})
		file.Trees = append(file.Trees, Purposed{Purpose: purpose, Path: path, Repo: repo, Made: now})
		file.Trees = file.Trees[max(0, len(file.Trees)-purposesMax):]
		return nil
	})
}

// Undeclare forgets what the worktree at path was for, because it was never made or another tree takes its place.
func (w *Worktrees) Undeclare(path string) {
	key := recordKey(path)
	same := func(known Purposed) bool { return recordKey(known.Path) == key }
	known, err := w.declared()
	if err == nil && !slices.ContainsFunc(known, same) {
		return
	}
	err = fsx.UpdateJSON(w.purposesPath(), 0o600, func(file *purposesFile) error {
		file.Trees = slices.DeleteFunc(file.Trees, same)
		return nil
	})
	if err != nil {
		log.Warn().Str("tree", path).Err(err).Msg("Could not forget what a worktree was for")
	}
}

// declared reads the declared purposes, oldest first.
func (w *Worktrees) declared() ([]Purposed, error) {
	file, err := fsx.ReadJSON[purposesFile](w.purposesPath())
	return file.Trees, err
}

// Purposes is what the worktrees were for when it was read, by folder.
type Purposes struct {
	trees map[string]Purposed
	// unread reports that the declared purposes could not be read, so any tree may be one its owner looks after.
	unread bool
}

// Purposes reads the purpose for every worktree. A declaration from the tree's maker comes first. Without a declaration, the purpose is the
// session that owns the tree in cfg's profile.
func (w *Worktrees) Purposes(cfg *config.Config) *Purposes {
	out := &Purposes{trees: map[string]Purposed{}}
	for _, known := range readRecord(cfg) {
		if known.Session != "" {
			out.trees[recordKey(known.Path)] = Purposed{Purpose: Purpose{Kind: KindSession, Owner: known.Session}, Path: known.Path,
				Repo: known.Repo, Made: known.Made}
		}
	}
	declared, err := w.declared()
	if err != nil {
		log.Warn().Err(err).Msg("Could not read what the worktrees are for")
		out.unread = true
	}
	for _, known := range declared {
		out.trees[recordKey(known.Path)] = known
	}
	return out
}

// Returns the purposed worktree that is the folder path or contains it. When trees nest, it returns the deepest tree. It returns false when
// the purpose is unknown.
func (p *Purposes) Of(path string) (Purposed, bool) {
	if p == nil || len(p.trees) == 0 || path == "" {
		return Purposed{}, false
	}
	for key := recordKey(path); ; key = filepath.Dir(key) {
		if found, ok := p.trees[key]; ok {
			return found, true
		}
		if filepath.Dir(key) == key {
			return Purposed{}, false
		}
	}
}

// managed returns why pruning leaves the worktree at path to its owner, or "" for a tree pruning may judge.
func (p *Purposes) managed(path string) string {
	if p.unread {
		return "what it is for could not be read"
	}
	if found, ok := p.trees[recordKey(path)]; ok && found.Managed {
		return "managed by " + cmp.Or(found.Title, found.Owner)
	}
	return ""
}

// repurposed rewrites the declared trees inside a profile folder that moved from oldDir to newDir and returns the rewritten ones.
func (w *Worktrees) repurposed(oldDir, newDir string) ([]Purposed, error) {
	within := func(known Purposed) bool {
		_, tree := moved(known.Path, oldDir, newDir)
		_, repo := moved(known.Repo, oldDir, newDir)
		return tree || repo
	}
	declared, err := w.declared()
	if err != nil || !slices.ContainsFunc(declared, within) {
		return nil, err
	}
	var out []Purposed
	err = fsx.UpdateJSON(w.purposesPath(), 0o600, func(file *purposesFile) error {
		for i, known := range file.Trees {
			if within(known) {
				file.Trees[i].Path, _ = moved(known.Path, oldDir, newDir)
				file.Trees[i].Repo, _ = moved(known.Repo, oldDir, newDir)
				out = append(out, file.Trees[i])
			}
		}
		return nil
	})
	return out, err
}
