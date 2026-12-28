package references

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	linearconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/references/linear/config"
	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
)

// Linear lookup settings.
const (
	linearAPI     = "https://api.linear.app/graphql"
	linearAgent   = "icebath-linear-preview"
	linearTimeout = 8 * time.Second
	linearWait    = 3 * linearTimeout
	linearURL     = "https://linear.app/"
	// answerMost bounds a decoded Linear answer.
	answerMost = 4 << 20
	// labelsMost is the most labels an issue has in its typed form. Its card has all of them.
	labelsMost = 3
)

// How long Linear answers are cached. Open issues change often, completed and canceled issues rarely do, a missing one rarely appears
// within minutes, and failures, including Linear not being set up, retry soon so setting it up takes effect quickly.
const (
	linearActive  = 5 * time.Minute
	linearSettled = 30 * time.Minute
	linearMissing = 10 * time.Minute
)

// linearBudget is the preview budget for one profile's Linear key.
var linearBudget = preview.Rate{Burst: 30, Refill: 10.0 / 60}

// linearQuery asks for the issue and the organization the key belongs to, so another workspace's issue never answers for a link.
const linearQuery = "query LinearIssuePreview($id: String!) { organization { urlKey } issue(id: $id) { identifier title description " +
	"url priority priorityLabel updatedAt state { name type } creator { name displayName } assignee { name displayName } " +
	"team { key name } project { name } labels(first: 20) { nodes { name color } } } }"

// Workspace keys and identifiers as they appear in https://linear.app/<workspace>/issue/<KEY-N>.
var (
	workspaceShape  = preview.Compiled(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	identifierShape = preview.Compiled(`^[A-Za-z][A-Za-z0-9]{0,9}-[1-9][0-9]{0,9}$`)
)

// priorities lists the names for Linear's priority numbers. 0 is an issue without a priority, 1 is the most urgent and 4 is the least
// urgent.
var priorities = []string{"No priority", "Urgent", "High", "Medium", "Low"}

// stateOf returns the type of an issue's workflow state as its typed form has it, and how far along the issue is, for kind, the type Linear
// gives. A duplicate counts as canceled, and an issue in a state with an unknown type counts as unstarted.
func stateOf(kind string) (string, preview.Stage) {
	switch kind = strings.ToLower(strings.TrimSpace(kind)); kind {
	case "triage", "backlog", "unstarted":
		return kind, preview.Waiting
	case "started":
		return kind, preview.Active
	case "completed":
		return kind, preview.Done
	case "canceled", "duplicate":
		return "canceled", preview.Dropped
	}
	return "unstarted", preview.Unknown
}

// Reasons a Linear answer blames something other than the issue.
const (
	// unconfigured: no key, a rejected key.
	unconfigured = "unconfigured"
	// mismatch: the key belongs to another workspace.
	mismatch = "mismatch"
	// ambiguous: not found, and the answer did not include its workspace.
	ambiguous = "ambiguous"
)

// Failures a Linear lookup answers with.
var (
	linearLimited = &preview.Failure{Kind: preview.Limited,
		Detail: "Linear's rate limit was reached, so the issue preview waits until it resets."}
	linearUnlinked = &preview.Failure{Kind: preview.Unlinked,
		Detail: "Linear is not connected for this profile. Set LINEAR_API_KEY to a Linear API key."}
	linearMissed = &preview.Failure{Kind: preview.Missing, Detail: "The issue does not exist, or this profile's Linear key cannot see it."}
	linearDown   = &preview.Failure{Kind: preview.Down, Detail: "Linear could not be reached for the issue preview. Try again later."}
)

// checkIssue returns workspace trimmed and identifier in upper case when they form a valid issue, or an Invalid failure.
func checkIssue(workspace, identifier string) (string, string, error) {
	workspace, identifier = strings.TrimSpace(workspace), strings.TrimSpace(identifier)
	if !workspaceShape().MatchString(workspace) {
		return "", "", &preview.Failure{Kind: preview.Invalid, Detail: "The workspace is not a valid Linear workspace key."}
	}
	if !identifierShape().MatchString(identifier) {
		return "", "", &preview.Failure{Kind: preview.Invalid, Detail: "The issue identifier must look like ENG-12."}
	}
	return workspace, strings.ToUpper(identifier), nil
}

// linearSecret returns the profile's own LINEAR_API_KEY. Another profile's launch environment never answers.
func linearSecret(cfg *config.Config) string {
	value, _ := cfg.LookupEnv(linearconfig.APIKeyEnv)
	return strings.TrimSpace(value)
}

// look returns the record of the issue in written, read with cfg's profile's LINEAR_API_KEY. Linear resolves an identifier inside the
// key's own organization, so an answer from another workspace is refused rather than shown.
func (i *issues) look(ctx context.Context, cfg *config.Config, written string) (*record, error) {
	workspace, identifier, _, ok := issueLink(written)
	if !ok {
		return nil, &preview.Failure{Kind: preview.Invalid, Detail: "Write an issue as workspace/ENG-12 or paste its Linear link."}
	}
	workspace, identifier, err := checkIssue(workspace, identifier)
	if err != nil {
		return nil, err
	}
	key := cfg.Profile() + "\x00" + strings.ToLower(workspace) + "\x00" + identifier
	return i.records.Look(ctx, key, linearWait, linearDown, func(ctx context.Context, expired *record) (*record, *preview.Failure,
		time.Duration) {
		answer, err := i.fetchIssue(ctx, cfg, workspace, identifier)
		if err == nil {
			found := answer.record(workspace, identifier)
			keep := linearActive
			if found.stage == preview.Done || found.stage == preview.Dropped {
				keep = linearSettled
			}
			return found, nil, keep
		}
		u, _ := err.(*preview.Upstream)
		switch {
		case u == nil:
			return nil, linearDown, preview.ErrorKeep
		case u.Limited && expired != nil:
			stale := *expired
			stale.Stale = true
			return &stale, nil, 0
		case u.Limited:
			return nil, linearLimited, 0
		case u.Reason == unconfigured || u.Status == 401 || u.Status == 403:
			return nil, linearUnlinked, preview.ErrorKeep
		case u.Status == 404:
			return nil, linearMissed, linearMissing
		}
		return nil, linearDown, preview.ErrorKeep
	})
}

// fetchIssue asks Linear with the profile's key, charged to the profile's Linear budget, and checks the answer's workspace.
func (i *issues) fetchIssue(ctx context.Context, cfg *config.Config, workspace, identifier string) (*linearData, error) {
	secret := linearSecret(cfg)
	if secret == "" {
		return nil, &preview.Upstream{Status: 404, Reason: unconfigured}
	}
	budget := "linear\x00key\x00" + cfg.Profile()
	if !i.budget.Admit(budget, linearBudget) {
		return nil, preview.LimitedFor(429, 0)
	}
	var data *linearData
	err := i.budget.Call(budget, func() error {
		var err error
		data, err = i.linearCall(ctx, cfg, budget, identifier, secret)
		return err
	})
	if err != nil {
		return nil, err
	}
	return data, data.checked(workspace)
}

// linearCall posts the issue query with secret in the Authorization header: a personal API key goes bare, and an OAuth value already
// starting "Bearer " is kept unchanged. The key never appears anywhere else.
func (i *issues) linearCall(ctx context.Context, cfg *config.Config, budget, identifier, secret string) (*linearData, error) {
	payload, err := json.Marshal(map[string]any{"query": linearQuery, "variables": map[string]string{"id": identifier}})
	if err != nil {
		return nil, &preview.Upstream{}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, linearAPI, bytes.NewReader(payload))
	if err != nil {
		return nil, &preview.Upstream{}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", linearAgent)
	request.Header.Set("Authorization", secret)
	response, err := httpx.Client(cfg.Getenv, linearTimeout).Do(request)
	if err != nil {
		return nil, &preview.Upstream{}
	}
	defer response.Body.Close()
	var answer linearAnswer
	if response.StatusCode != http.StatusOK {
		// Linear reports GraphQL failures such as rate limits and rejected keys as 400 with an errors list.
		if response.StatusCode == http.StatusTooManyRequests {
			return nil, preview.LimitedFor(429, linearCooldown(response.Header))
		}
		if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&answer) == nil && len(answer.Errors) > 0 {
			if found := linearError(answer.Errors, response.Header); found.Limited || found.Status != 0 {
				return nil, found
			}
		}
		status := response.StatusCode
		if status != 401 && status != 403 {
			status = max(status, 500)
		}
		return nil, &preview.Upstream{Status: status}
	}
	if reserve, ok := linearReserve(response.Header); ok {
		i.budget.CoolFor(budget, reserve)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, answerMost)).Decode(&answer); err != nil {
		return nil, &preview.Upstream{}
	}
	if answer.Data != nil && (answer.Data.Issue != nil || answer.Data.Organization != nil) {
		return answer.Data, nil
	}
	if len(answer.Errors) > 0 {
		return nil, linearError(answer.Errors, response.Header)
	}
	if answer.Data != nil {
		return answer.Data, nil
	}
	return nil, &preview.Upstream{}
}

// linearError returns the failure a GraphQL errors list stands for.
func linearError(errs []graphError, h http.Header) *preview.Upstream {
	var codes []string
	var text strings.Builder
	for _, e := range errs {
		codes = append(codes, strings.ToUpper(e.Extensions.Code))
		text.WriteString(strings.ToLower(e.Message + " " + e.Extensions.Shown + " "))
	}
	said := text.String()
	switch {
	case slices.Contains(codes, "RATELIMITED") || strings.Contains(said, "rate limit"):
		return preview.LimitedFor(429, linearCooldown(h))
	case slices.Contains(codes, "AUTHENTICATION_ERROR") || strings.Contains(said, "authentication"):
		return &preview.Upstream{Status: 401}
	case slices.Contains(codes, "FORBIDDEN"):
		return &preview.Upstream{Status: 403}
	case strings.Contains(said, "not found") || strings.Contains(said, "could not find"):
		return &preview.Upstream{Status: 404, Reason: ambiguous}
	}
	return &preview.Upstream{}
}

// linearCooldown returns Retry-After, or the time until Linear's request quota resets when Retry-After is missing, and clamps the result.
func linearCooldown(h http.Header) time.Duration {
	if after, ok := httpx.RetryAfter(h.Get("Retry-After")); ok {
		return preview.Clamp(after)
	}
	return linearReset(h)
}

// linearReset returns the time until X-RateLimit-Requests-Reset, clamped. Linear sends epoch milliseconds.
func linearReset(h http.Header) time.Duration {
	reset, err := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Requests-Reset")), 64)
	if err != nil {
		return preview.CoolLeast
	}
	if reset > 1e12 {
		reset /= 1000
	}
	return preview.Clamp(time.Until(time.Unix(0, int64(reset*float64(time.Second)))))
}

// linearReserve returns a cooldown once a successful answer leaves less than a tenth of the request quota.
func linearReserve(h http.Header) (time.Duration, bool) {
	remaining, err1 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Requests-Remaining")), 64)
	limit, err2 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Requests-Limit")), 64)
	if err1 != nil || err2 != nil || limit <= 0 || remaining >= limit*preview.ReserveShare {
		return 0, false
	}
	return linearReset(h), true
}

// linearAnswer is a GraphQL answer to linearQuery.
type linearAnswer struct {
	Data   *linearData  `json:"data"`
	Errors []graphError `json:"errors"`
}

type graphError struct {
	Message    string `json:"message"`
	Extensions struct {
		Code  string `json:"code"`
		Shown string `json:"userPresentableMessage"`
	} `json:"extensions"`
}

type linearData struct {
	Organization *struct {
		URLKey string `json:"urlKey"`
	} `json:"organization"`
	Issue *linearIssue `json:"issue"`
}

type linearUser struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

type linearIssue struct {
	Identifier    string   `json:"identifier"`
	Title         string   `json:"title"`
	Description   *string  `json:"description"`
	URL           string   `json:"url"`
	Priority      *float64 `json:"priority"`
	PriorityLabel string   `json:"priorityLabel"`
	UpdatedAt     string   `json:"updatedAt"`
	State         *struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"state"`
	Creator  *linearUser `json:"creator"`
	Assignee *linearUser `json:"assignee"`
	Team     *struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	} `json:"team"`
	Project *struct {
		Name string `json:"name"`
	} `json:"project"`
	Labels *struct {
		Nodes []struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		} `json:"nodes"`
	} `json:"labels"`
}

// checked refuses an answer when its issue is not proven to belong to workspace. Another workspace's key answers with its own issue under
// the same identifier, and an answer without its workspace fails closed.
func (d *linearData) checked(workspace string) error {
	key := ""
	if d.Organization != nil {
		key = strings.TrimSpace(d.Organization.URLKey)
	}
	switch {
	case key != "" && !strings.EqualFold(key, workspace):
		return &preview.Upstream{Status: 404, Reason: mismatch}
	case key == "":
		return &preview.Upstream{Status: 404, Reason: ambiguous}
	case d.Issue == nil || strings.TrimSpace(d.Issue.Identifier) == "":
		return &preview.Upstream{Status: 404}
	}
	return nil
}

// record is what icebath keeps of an issue: its typed form, and what only its card and its reference show.
type record struct {
	preview.Issue
	stage   preview.Stage
	creator string
	// labels are all the labels Linear gave, and preview.Issue.Labels the first of them.
	labels []preview.Label
	// body is the description, at most preview.BodyMost characters.
	body string
}

// record normalizes a checked answer.
func (d *linearData) record(workspace, identifier string) *record {
	issue := d.Issue
	out := &record{Issue: preview.Issue{Workspace: strings.ToLower(workspace), Identifier: identifier, Title: strings.TrimSpace(issue.Title),
		PriorityLabel: strings.TrimSpace(issue.PriorityLabel), UpdatedAt: strings.TrimSpace(issue.UpdatedAt), URL: strings.TrimSpace(issue.URL)}}
	if d.Organization != nil && strings.TrimSpace(d.Organization.URLKey) != "" {
		out.Workspace = strings.TrimSpace(d.Organization.URLKey)
	}
	if found := strings.ToUpper(strings.TrimSpace(issue.Identifier)); identifierShape().MatchString(found) {
		out.Identifier = found
	}
	kind := ""
	if issue.State != nil {
		out.StateName, kind = strings.TrimSpace(issue.State.Name), issue.State.Type
	}
	out.StateType, out.stage = stateOf(kind)
	if issue.Priority != nil {
		out.Priority = min(4, max(0, int(*issue.Priority)))
	}
	out.PriorityLabel = cmp.Or(out.PriorityLabel, priorities[out.Priority])
	out.creator, out.Assignee = issue.Creator.called(), issue.Assignee.called()
	if issue.Team != nil {
		out.TeamKey, out.TeamName = strings.TrimSpace(issue.Team.Key), strings.TrimSpace(issue.Team.Name)
	}
	if issue.Project != nil {
		out.ProjectName = strings.TrimSpace(issue.Project.Name)
	}
	if issue.Labels != nil {
		for _, node := range issue.Labels.Nodes {
			if name := strings.TrimSpace(node.Name); name != "" {
				out.labels = append(out.labels, preview.Label{Name: name, Color: preview.Color(node.Color)})
			}
		}
	}
	out.Labels = out.labels[:min(labelsMost, len(out.labels))]
	if issue.Description != nil {
		out.Excerpt, out.body = preview.Excerpt(*issue.Description), preview.Head(*issue.Description, preview.BodyMost)
	}
	if !strings.HasPrefix(out.URL, linearURL) {
		out.URL = linearURL + out.Workspace + "/issue/" + out.Identifier
	}
	return out
}

// called returns the name to show for u, or nothing when u is nil.
func (u *linearUser) called() string {
	if u == nil {
		return ""
	}
	return cmp.Or(strings.TrimSpace(u.Name), strings.TrimSpace(u.DisplayName))
}

// card returns the card that shows r.
func (r *record) card() *preview.Card {
	out := &preview.Card{Kind: "issue", KindTitle: "Issue", Target: target(r.Workspace, r.Identifier), Name: r.Identifier, Title: r.Title,
		State: r.StateName, Stage: r.stage, Author: r.creator, Labels: r.labels, Excerpt: r.Excerpt, Body: r.body, URL: r.URL,
		UpdatedAt: r.UpdatedAt, Stale: r.Stale,
		// Every Linear workspace is private.
		Private: true}
	if r.Assignee != "" {
		out.Assignees = []string{r.Assignee}
	}
	priority := int64(r.Priority)
	out.Facts = append(out.Facts, preview.Fact{Name: "priority", Title: "Priority", Value: r.PriorityLabel, Number: &priority})
	for _, fact := range []preview.Fact{{Name: "team", Title: "Team", Value: cmp.Or(r.TeamName, r.TeamKey)},
		{Name: "team_key", Title: "Team key", Value: r.TeamKey}, {Name: "project", Title: "Project", Value: r.ProjectName}} {
		if fact.Value != "" {
			out.Facts = append(out.Facts, fact)
		}
	}
	return out
}
