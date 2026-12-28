package references

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/references"
	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
)

// Prefix name of the reference that attaches an issue.
const prefix = "linear"

// issues offers @linear, which attaches an issue by its link, and previews issue links.
type issues struct {
	records *preview.Records[record]
	budget  *preview.Budget
}

func Register(registry *references.Registry) {
	registry.Register(&issues{records: preview.NewRecords[record](), budget: preview.NewBudget()})
}

func (i *issues) Prefixes(*config.Config) []references.Prefix {
	return []references.Prefix{{Name: prefix, About: "A Linear issue: title, state, assignee and description",
		Example: "@linear:workspace/ENG-12", From: "icebath", Expand: i.attach, Lacks: lacks}}
}

func (i *issues) Previewed() references.Previewed {
	return references.Previewed{Name: "linear", Title: "Linear", About: "Linear issues",
		Example: "https://linear.app/workspace/issue/ENG-12", Hosts: hosts, Prefix: prefix, Lacks: lacks}
}

// lacks says what is missing when cfg's profile does not have a Linear key, and returns "" otherwise.
func lacks(cfg *config.Config) string {
	if cfg != nil && linearSecret(cfg) == "" {
		return "Linear issues need LINEAR_API_KEY set for this profile."
	}
	return ""
}

// Reads takes the short form only when it is a valid issue, since any path with two parts looks like the short form.
func (i *issues) Reads(link string) (string, error) {
	workspace, identifier, pasted, ok := issueLink(link)
	if !ok {
		return "", nil
	}
	target, err := i.IssueTarget(workspace, identifier)
	if err != nil && !pasted {
		return "", nil
	}
	return target, err
}

func (i *issues) Preview(ctx context.Context, cfg *config.Config, target string) (*preview.Card, error) {
	found, err := i.look(ctx, cfg, target)
	if err != nil {
		return nil, err
	}
	return found.card(), nil
}

func (i *issues) IssueTarget(workspace, identifier string) (string, error) {
	workspace, identifier, err := checkIssue(workspace, identifier)
	if err != nil {
		return "", err
	}
	return target(workspace, identifier), nil
}

func (i *issues) Issue(ctx context.Context, cfg *config.Config, target string) (*preview.Issue, error) {
	found, err := i.look(ctx, cfg, target)
	if err != nil {
		return nil, err
	}
	return &found.Issue, nil
}

// attach attaches the Linear issue named by ref. Chat app users cannot attach Linear issues, since the lookup uses this profile's
// Linear key and every Linear workspace is private.
func (i *issues) attach(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	if ask.Chat {
		return "", errors.New("Chat app users cannot attach Linear issues, because they are read with this profile's Linear key.")
	}
	card, err := i.Preview(ctx, ask.Config, ref.Target)
	if err != nil {
		return "", err
	}
	return references.Attach(ask, references.SignOther, "Linear issue", prefix, card), nil
}
