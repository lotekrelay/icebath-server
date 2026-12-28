package references

import (
	"context"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/references"
	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
)

// Prefix name of the reference that attaches a pull request.
const prefix = "pr"

// pulls offers @pr, which attaches a pull request by its link, and previews pull request links.
type pulls struct {
	records *preview.Records[record]
	budget  *preview.Budget
	// tokens caches the gh command's sign-in per profile.
	tokens *tokens
}

func Register(registry *references.Registry) {
	registry.Register(&pulls{records: preview.NewRecords[record](), budget: preview.NewBudget(),
		tokens: &tokens{known: map[string]token{}, flights: map[string]*tokenFlight{}}})
}

func (p *pulls) Prefixes(*config.Config) []references.Prefix {
	return []references.Prefix{{Name: prefix, About: "A GitHub pull request: title, state, branches and description",
		Example: "@pr:owner/repo#12", From: "icebath", Expand: p.attach}}
}

func (p *pulls) Previewed() references.Previewed {
	return references.Previewed{Name: "github", Title: "GitHub", About: "GitHub pull requests",
		Example: "https://github.com/owner/repo/pull/12", Hosts: hosts, Prefix: prefix}
}

func (p *pulls) Reads(link string) (string, error) {
	owner, repo, number, ok := pullLink(link)
	if !ok {
		return "", nil
	}
	return p.PullTarget(owner, repo, number)
}

func (p *pulls) Preview(ctx context.Context, cfg *config.Config, target string) (*preview.Card, error) {
	found, err := p.look(ctx, cfg, target, false)
	if err != nil {
		return nil, err
	}
	return found.card(), nil
}

func (p *pulls) PullTarget(owner, repo string, number int64) (string, error) {
	owner, repo, err := checkPull(owner, repo, number)
	if err != nil {
		return "", err
	}
	return target(owner, repo, number), nil
}

func (p *pulls) PullRequest(ctx context.Context, cfg *config.Config, target string) (*preview.PullRequest, error) {
	found, err := p.look(ctx, cfg, target, false)
	if err != nil {
		return nil, err
	}
	return &found.PullRequest, nil
}

// look returns the record for the pull request in written. The record has what cfg's profile can see, or what anyone can see when public
// is set.
func (p *pulls) look(ctx context.Context, cfg *config.Config, written string, public bool) (*record, error) {
	owner, repo, number, ok := pullLink(written)
	if !ok {
		return nil, &preview.Failure{Kind: preview.Invalid, Detail: "Write a pull request as owner/repo#12 or paste its GitHub link."}
	}
	return p.pull(ctx, cfg, owner, repo, number, public)
}

// attach attaches the pull request in ref. Chat app users reach public repositories only, looked up without this profile's GitHub
// credentials, and they get the same answer for a private pull request and a missing pull request.
func (p *pulls) attach(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	found, err := p.look(ctx, ask.Config, ref.Target, ask.Chat)
	if err != nil {
		return "", err
	}
	if ask.Chat && found.Private {
		return "", publicMissed
	}
	return references.Attach(ask, references.SignGit, "Pull request", prefix, found.card()), nil
}
