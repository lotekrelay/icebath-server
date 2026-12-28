package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/references"
	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	referencesv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/references/v1"
)

// codes maps a preview failure to the status a client branches on.
var codes = sync.OnceValue(func() map[preview.Kind]connect.Code {
	return map[preview.Kind]connect.Code{
		preview.Invalid:  connect.CodeInvalidArgument,
		preview.Missing:  connect.CodeNotFound,
		preview.Unlinked: connect.CodeFailedPrecondition,
		preview.Limited:  connect.CodeResourceExhausted,
		preview.Down:     connect.CodeUnavailable,
	}
})

// failed converts a preview error into a Connect error.
func failed(err error) error {
	if fail, ok := errors.AsType[*preview.Failure](err); ok {
		return connect.NewError(codes()[fail.Kind], fail.Detail)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, "The preview took too long. Try again.")
	}
	return connect.NewError(connect.CodeCanceled, "The preview was canceled before it finished.")
}

// stages maps how far along an item is to its wire value.
var stages = sync.OnceValue(func() map[preview.Stage]referencesv1.Stage {
	return map[preview.Stage]referencesv1.Stage{
		preview.Draft:   referencesv1.Stage_STAGE_DRAFT,
		preview.Waiting: referencesv1.Stage_STAGE_WAITING,
		preview.Active:  referencesv1.Stage_STAGE_ACTIVE,
		preview.Done:    referencesv1.Stage_STAGE_DONE,
		preview.Dropped: referencesv1.Stage_STAGE_DROPPED,
	}
})

// Preview previews the item a link points to, read with the credentials the profile lends its previewer.
func (s *service) Preview(ctx context.Context, request *referencesv1.PreviewRequest) (*referencesv1.PreviewResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	card, source, err := s.references.Preview(ctx, cfg, request.GetLink())
	if err != nil {
		return nil, failed(err)
	}
	out := &referencesv1.PreviewResponse{Source: source.Name, SourceTitle: source.Title, Kind: card.Kind, KindTitle: card.KindTitle,
		Name: card.Name, Title: card.Title, State: card.State, Stage: stages()[card.Stage], Author: card.Author, Assignees: card.Assignees,
		Excerpt: card.Excerpt, Url: card.URL, Private: card.Private, UpdatedAt: card.UpdatedAt, Stale: card.Stale,
		Reference: references.Written("@"+source.Prefix+":", card.Target)}
	for _, label := range card.Labels {
		out.Labels = append(out.Labels, &referencesv1.Label{Name: label.Name, Color: label.Color})
	}
	for _, fact := range card.Facts {
		out.Facts = append(out.Facts, &referencesv1.Fact{Name: fact.Name, Title: fact.Title, Value: fact.Value, Number: fact.Number})
	}
	return out, nil
}

// Previewers lists the services with link previews.
func (s *service) Previewers(ctx context.Context, request *referencesv1.PreviewersRequest) (*referencesv1.PreviewersResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &referencesv1.PreviewersResponse{}
	for _, previewer := range s.references.Previewers() {
		about := previewer.Previewed()
		shown := &referencesv1.Previewer{Name: about.Name, Title: about.Title, About: about.About, Example: about.Example, Hosts: about.Hosts}
		if about.Lacks != nil {
			shown.Lacks = about.Lacks(cfg)
		}
		out.Previewers = append(out.Previewers, shown)
	}
	return out, nil
}

// PullRequest previews a pull request in its typed form, read with the credentials the profile lends its previewer.
func (s *service) PullRequest(ctx context.Context, request *referencesv1.PullRequestRequest) (*referencesv1.PullRequestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	pr, err := s.references.PullRequest(ctx, cfg, request.GetOwner(), request.GetRepo(), request.GetNumber(), request.GetLink())
	if err != nil {
		return nil, failed(err)
	}
	return &referencesv1.PullRequestResponse{Owner: pr.Owner, Repo: pr.Repo, Number: pr.Number, Title: pr.Title, State: pr.State,
		Draft: pr.Draft, Merged: pr.Merged, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef, Author: pr.Author, Excerpt: pr.Excerpt, Url: pr.URL,
		Private: pr.Private, Additions: pr.Additions, Deletions: pr.Deletions, ChangedFiles: pr.ChangedFiles, UpdatedAt: pr.UpdatedAt,
		Stale: pr.Stale}, nil
}

// Issue previews an issue in its typed form, read with the credentials the profile lends its previewer.
func (s *service) Issue(ctx context.Context, request *referencesv1.IssueRequest) (*referencesv1.IssueResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	issue, err := s.references.Issue(ctx, cfg, request.GetWorkspace(), request.GetIdentifier(), request.GetLink())
	if err != nil {
		return nil, failed(err)
	}
	out := &referencesv1.IssueResponse{Workspace: issue.Workspace, Identifier: issue.Identifier, Title: issue.Title,
		StateName: issue.StateName, StateType: issue.StateType, Priority: int32(issue.Priority), PriorityLabel: issue.PriorityLabel,
		Assignee: issue.Assignee, TeamKey: issue.TeamKey, TeamName: issue.TeamName, ProjectName: issue.ProjectName, Excerpt: issue.Excerpt,
		Url: issue.URL, UpdatedAt: issue.UpdatedAt, Stale: issue.Stale}
	for _, label := range issue.Labels {
		out.Labels = append(out.Labels, &referencesv1.IssueLabel{Name: label.Name})
	}
	return out, nil
}
