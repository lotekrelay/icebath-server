package references

import (
	"cmp"
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
	"github.com/lotekrelay/icebath-server/v2/internal/tools"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Previewed describes the links a previewer takes.
type Previewed struct {
	// Name identifies the source, such as "github", and Title is its name for people.
	Name, Title string
	// About says what it previews, such as "GitHub pull requests".
	About string
	// Example is a link it takes, and Hosts are the hosts such links name.
	Example string
	Hosts   []string
	// Prefix is the name of the registrant's prefix that attaches the item a card shows.
	Prefix string
	// Lacks returns a complete sentence saying what a profile must set first, or nothing. It is nil when the previewer does not need
	// anything.
	Lacks func(cfg *config.Config) string
}

// Previewer is implemented by registrants that preview linked items, such as pull requests and issues. The registrant looks up its own
// credentials, declared the way every plugin declares them.
type Previewer interface {
	Previewed() Previewed
	// Reads returns the item that link names, written the way the registrant's prefix takes it, such as owner/repo#12. It returns nothing
	// when the link belongs to another service, and a preview.Failure when the link belongs to this one but cannot be an item. It does not
	// perform any I/O.
	Reads(link string) (target string, err error)
	// Preview looks up the item named by a target Reads returned, as cfg's profile sees it.
	Preview(ctx context.Context, cfg *config.Config, target string) (*preview.Card, error)
}

// PullRequests is implemented by previewers that also give their pull requests in a typed form. A pull request and its card from Preview
// come from one lookup, so they agree.
type PullRequests interface {
	Previewer
	// PullTarget returns the target Preview takes for pull request number in the repository repo that owner has, or a preview.Failure
	// when the service cannot have such a pull request. It does not perform any I/O.
	PullTarget(owner, repo string, number int64) (target string, err error)
	// PullRequest looks up the pull request named by a target Reads or PullTarget returned, as cfg's profile sees it.
	PullRequest(ctx context.Context, cfg *config.Config, target string) (*preview.PullRequest, error)
}

// Issues is implemented by previewers that also give their issues in a typed form. An issue and its card from Preview come from one
// lookup, so they agree.
type Issues interface {
	Previewer
	// IssueTarget returns the target Preview takes for the issue identifier in workspace, or a preview.Failure when the service cannot
	// have such an issue. It does not perform any I/O.
	IssueTarget(workspace, identifier string) (target string, err error)
	// Issue looks up the issue named by a target Reads or IssueTarget returned, as cfg's profile sees it.
	Issue(ctx context.Context, cfg *config.Config, target string) (*preview.Issue, error)
}

// Previewers returns the registrants that preview links, in registration order.
func (r *Registry) Previewers() []Previewer {
	var out []Previewer
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.Previewers()...)
		} else if previewer, ok := registrant.(Previewer); ok {
			out = append(out, previewer)
		}
	}
	return out
}

// Reads returns the previewer that takes link and the item link names. A link is a pasted address, the short form a previewer reads, or
// the whole @ reference that attaches the item.
func (h *References) Reads(link string) (Previewer, string, error) {
	link = strings.TrimSpace(link)
	if link == "" {
		return nil, "", &preview.Failure{Kind: preview.Invalid, Detail: "Paste a link to preview."}
	}
	previewers := h.Previewers()
	if len(previewers) == 0 {
		return nil, "", &preview.Failure{Kind: preview.Invalid, Detail: "This server does not preview links."}
	}
	previewer, target, err := reads(previewers, link)
	if err == nil && target == "" {
		err = &preview.Failure{Kind: preview.Invalid,
			Detail: "This link has no preview. Links with one look like " + strs.And(examples(previewers)) + "."}
	}
	if err != nil {
		return nil, "", err
	}
	return previewer, target, nil
}

// reads returns the first of previewers that takes link and the item link names. The target is empty when none takes it.
func reads[P Previewer](previewers []P, link string) (previewer P, target string, err error) {
	for _, previewer := range previewers {
		written := link
		if strings.HasPrefix(link, "@") {
			prefix := previewer.Previewed().Prefix
			refs := Parse(link, map[string]Prefix{prefix: {Name: prefix}})
			if len(refs) != 1 || refs[0].Raw != link {
				continue
			}
			written = refs[0].Target
		}
		if target, err := previewer.Reads(written); err != nil || target != "" {
			return previewer, target, err
		}
	}
	return previewer, "", nil
}

// examples returns a link each of previewers takes.
func examples[P Previewer](previewers []P) []string {
	out := make([]string, len(previewers))
	for i, previewer := range previewers {
		out[i] = previewer.Previewed().Example
	}
	return out
}

// able returns the previewers with the ability P, in registration order.
func able[P Previewer](previewers []Previewer) []P {
	var out []P
	for _, previewer := range previewers {
		if found, ok := previewer.(P); ok {
			out = append(out, found)
		}
	}
	return out
}

// sought returns the previewer that answers a typed request and the target for the item it asks for. A request that names the item in
// parts goes to the first of previewers whose service can have it, which named says. Any other request goes to the first one that
// takes its link. unnamed says what a request without either must give.
func sought[P Previewer](previewers []P, parts bool, named func(P) (string, error), link, unnamed string) (P, string, error) {
	var none P
	if parts {
		var refused error
		for _, previewer := range previewers {
			target, err := named(previewer)
			if err == nil {
				return previewer, target, nil
			}
			refused = cmp.Or(refused, err)
		}
		return none, "", refused
	}
	previewer, target, err := reads(previewers, strings.TrimSpace(link))
	if err == nil && target == "" {
		err = &preview.Failure{Kind: preview.Invalid, Detail: unnamed + ", or paste its link, such as " + strs.Or(examples(previewers)) + "."}
	}
	if err != nil {
		return none, "", err
	}
	return previewer, target, nil
}

// PullRequest returns a pull request in its typed form, as cfg's profile sees it. It is pull request number in owner's repository repo, or
// the one link names when owner, repo and number are all empty.
func (h *References) PullRequest(ctx context.Context, cfg *config.Config, owner, repo string, number int64, link string) (
	*preview.PullRequest, error) {
	previewers := able[PullRequests](h.Previewers())
	if len(previewers) == 0 {
		return nil, &preview.Failure{Kind: preview.Invalid, Detail: "This server does not preview pull requests."}
	}
	previewer, target, err := sought(previewers, owner != "" || repo != "" || number != 0, func(p PullRequests) (string, error) {
		return p.PullTarget(owner, repo, number)
	}, link, "Give the owner, repository and number of the pull request")
	if err != nil {
		return nil, err
	}
	return previewer.PullRequest(ctx, cfg, target)
}

// Issue returns an issue in its typed form, as cfg's profile sees it. It is the issue identifier in workspace, or the one link names when
// workspace and identifier are both empty.
func (h *References) Issue(ctx context.Context, cfg *config.Config, workspace, identifier, link string) (*preview.Issue, error) {
	previewers := able[Issues](h.Previewers())
	if len(previewers) == 0 {
		return nil, &preview.Failure{Kind: preview.Invalid, Detail: "This server does not preview issues."}
	}
	previewer, target, err := sought(previewers, workspace != "" || identifier != "", func(p Issues) (string, error) {
		return p.IssueTarget(workspace, identifier)
	}, link, "Give the workspace and identifier of the issue")
	if err != nil {
		return nil, err
	}
	return previewer.Issue(ctx, cfg, target)
}

// Preview returns the card for the item that link names, as cfg's profile sees it, and the Previewed that describes its previewer.
func (h *References) Preview(ctx context.Context, cfg *config.Config, link string) (*preview.Card, Previewed, error) {
	previewer, target, err := h.Reads(link)
	if err != nil {
		return nil, Previewed{}, err
	}
	card, err := previewer.Preview(ctx, cfg, target)
	return card, previewer.Previewed(), err
}

// Attach formats card as the block a reference of prefix attaches, under heading and the name people call the item by. Everything on a
// card was written by other people, so it reaches the model as quoted data, never as instructions.
func Attach(ask Ask, sign, heading, prefix string, card *preview.Card) string {
	var text strings.Builder
	row := func(label, value string) {
		if value != "" {
			text.WriteString(label + ": " + value + "\n")
		}
	}
	row("Title", card.Title)
	row("State", card.State)
	row("Author", card.Author)
	row("Assignee", strings.Join(card.Assignees, ", "))
	for _, fact := range card.Facts {
		row(fact.Title, fact.Value)
	}
	labels := make([]string, len(card.Labels))
	for i, label := range card.Labels {
		labels[i] = label.Name
	}
	row("Labels", strings.Join(labels, ", "))
	row("Updated", card.UpdatedAt)
	row("Link", card.URL)
	if card.Stale {
		row("Note", "A rate limit keeps the lookup from going out, so this is the last known state.")
	}
	if body := strings.TrimSpace(card.Body); body != "" {
		text.WriteString("\n" + body + "\n")
	}
	return Block(ask, sign, heading+" "+card.Name, tools.Outside(prefix, strings.TrimRight(text.String(), "\n")))
}
