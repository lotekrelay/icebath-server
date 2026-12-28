package skills

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/skills"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// Ask is one thing a registry asks for before it takes a skill.
type Ask struct {
	// Name is the value's key, and Title and About describe it to a person.
	Name, Title, About string
	// Need marks a value the registry requires before it takes a skill
	Need bool
}

// Target is a registry skills can be published to.
type Target struct {
	// Name is the registry's source ID, and Title and About say to a person what it is and what publishing there does.
	Name, Title, About string
	Asks               []Ask
}

// Publisher is implemented by skill sources that take skills from people. The registry looks up its own credentials.
type Publisher interface {
	Source
	Target() Target
	// Lacks says in a sentence what the profile needs before the registry takes a skill from it, or nothing.
	Lacks(ctx context.Context) string
	// Publish submits skill with the values given for the target's asks. It returns the outcome in a sentence, and whether the registry
	// took the skill.
	Publish(ctx context.Context, skill Submission, values map[string]string) (string, bool)
}

// Submission is a local skill that passed the scan.
type Submission struct {
	Dir, Name string
	// Version is the version its frontmatter names, or empty.
	Version string
}

// Misasked is the error for a publish to a target that does not exist, or with the wrong values for its target.
type Misasked struct{ Text string }

func (m *Misasked) Error() string { return m.Text }

// publishers returns the skill sources that take skills, in lookup order.
func (r *run) publishers() ([]Publisher, error) {
	sources, err := r.sources()
	if err != nil {
		return nil, err
	}
	var out []Publisher
	for _, source := range sources {
		if publisher, ok := source.(Publisher); ok {
			out = append(out, publisher)
		}
	}
	return out, nil
}

// Published is a target and anything the profile still lacks for it.
type Published struct {
	Target
	Lacks string
}

// Targets lists the registries a skill can be published to from scope's profile.
func (h *Hub) Targets(ctx context.Context, scope *skills.Scope) ([]Published, error) {
	publishers, err := h.run(scope, nil).publishers()
	if err != nil {
		return nil, err
	}
	out := make([]Published, len(publishers))
	for i, publisher := range publishers {
		out[i] = Published{Target: publisher.Target(), Lacks: publisher.Lacks(ctx)}
	}
	return out, nil
}

// aimed returns the publisher called name, the first one when name is empty, after checking values against what it asks for.
func (r *run) aimed(name string, values map[string]string) (Publisher, error) {
	publishers, err := r.publishers()
	if err != nil {
		return nil, err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	at := slices.IndexFunc(publishers, func(p Publisher) bool { return name == "" || strings.ToLower(p.ID()) == name })
	if at < 0 {
		names := make([]string, len(publishers))
		for i, publisher := range publishers {
			names[i] = publisher.ID()
		}
		return nil, &Misasked{Text: fmt.Sprintf("Skills cannot be published to %q. Publish to %s.", name, strs.Or(names))}
	}
	target := publishers[at].Target()
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if !slices.ContainsFunc(target.Asks, func(ask Ask) bool { return ask.Name == key }) {
			names := make([]string, len(target.Asks))
			for i, ask := range target.Asks {
				names[i] = ask.Name
			}
			return nil, &Misasked{Text: fmt.Sprintf("%s does not take %q. It takes %s.", target.Title, key, strs.And(names))}
		}
	}
	for _, ask := range target.Asks {
		if ask.Need && strings.TrimSpace(values[ask.Name]) == "" {
			return nil, &Misasked{Text: fmt.Sprintf("%s needs %s. %s", target.Title, ask.Name, ask.About)}
		}
	}
	return publishers[at], nil
}

// Publish scans a local skill (under the skills directory or an absolute/~ path) and submits it to target, the first one there is when
// target is empty, if not dangerous. values are what the target asks for.
func (h *Hub) Publish(ctx context.Context, scope *skills.Scope, skillPath, target string, values map[string]string, say Say) (bool, error) {
	r := h.run(scope, say)
	publisher, err := r.aimed(target, values)
	if err != nil {
		return false, err
	}
	dir := fsx.ExpandHome(skillPath)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(scope.Dir(), dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if errors.Is(err, fs.ErrNotExist) {
		r.fail("No SKILL.md found in %s.", dir)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !utf8.Valid(raw) {
		return false, errors.New("SKILL.md is not valid UTF-8 and cannot be published. Save it as UTF-8 and retry.")
	}
	fm, _ := skills.Parse(string(bytes.TrimPrefix(raw, []byte("\uFEFF"))))
	skill := Submission{Dir: dir, Name: filepath.Base(dir)}
	if v, ok := fm["name"]; ok && v != nil {
		skill.Name = fmt.Sprint(v)
	}
	if v, ok := fm["version"]; ok && v != nil {
		skill.Version = strings.TrimSpace(fmt.Sprint(v))
	}
	if !config.Truthy(fm["description"]) {
		r.fail("SKILL.md requires a description field in its frontmatter.")
		return false, nil
	}
	if lacks := publisher.Lacks(ctx); lacks != "" {
		r.fail("%s", lacks)
		return false, nil
	}
	r.line(Heading, "Scanning %s before publishing...", skill.Name)
	result, _, err := r.scan(ctx, skills.ScanRequest{Dir: dir, Source: "self", Skill: true}, "", "")
	if err != nil {
		return false, err
	}
	r.line(Plain, "%s", report(result))
	if result.Verdict == "dangerous" {
		r.line(Bad, "Skill was rated dangerous by the scan and was not published.")
		return false, nil
	}
	r.line(Heading, "Publishing %s to %s...", skill.Name, publisher.Target().Title)
	message, ok := publisher.Publish(ctx, skill, values)
	if !ok {
		r.fail("%s", message)
		return false, nil
	}
	r.line(Good, "%s", message)
	return true, nil
}

// repoShape matches a GitHub repository written as owner/name.
var repoShape = lazyRegexp(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

func (g *githubSource) Target() Target {
	return Target{Name: g.ID(), Title: "GitHub", About: "Opens a pull request that adds the skill to a repository.",
		Asks: []Ask{{Name: "repo", Title: "Repository", About: "Repository the pull request goes to, as owner/name.", Need: true}}}
}

func (g *githubSource) Lacks(ctx context.Context) string {
	if g.r.gh.auth.signedIn(ctx) {
		return ""
	}
	return "Publishing to GitHub requires authentication. Configure a skills hub GitHub token or run gh auth login."
}

func (g *githubSource) Publish(ctx context.Context, skill Submission, values map[string]string) (string, bool) {
	repo := strings.TrimSpace(values["repo"])
	if !repoShape().MatchString(repo) {
		return "The repository must look like owner/name.", false
	}
	return g.r.publish(ctx, skill.Dir, skill.Name, repo)
}

// githubCall executes a GitHub API request and returns status code and body.
func (r *run) githubCall(ctx context.Context, method, path string, timeout time.Duration, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, githubAPI+"/"+path, body)
	if err != nil {
		return 0, nil, err
	}
	for name, value := range r.gh.auth.headers(ctx) {
		req.Header.Set(name, value)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.follow.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, data, err
}

// publish forks target, commits skill files to a new branch under skills/<name>, and opens a pull request.
func (r *run) publish(ctx context.Context, dir, name, target string) (string, bool) {
	status, body, err := r.githubCall(ctx, http.MethodPost, target+"/forks", 30*time.Second, nil)
	if err != nil {
		return "Failed to fork repository (GitHub unreachable): " + strs.Sentence(err.Error()), false
	}
	var fork struct {
		FullName string `json:"full_name"`
	}
	switch status {
	case 200, 202:
		if json.Unmarshal(body, &fork) != nil || fork.FullName == "" {
			return "GitHub fork response did not include repository name.", false
		}
	case 403:
		return "Your GitHub token does not have permission to fork repositories.", false
	default:
		return fmt.Sprintf("Failed to fork %s (GitHub status %d).", target, status), false
	}
	branch := "main"
	if status, body, err := r.githubCall(ctx, http.MethodGet, target, 15*time.Second, nil); err == nil && status == 200 {
		var info struct {
			DefaultBranch string `json:"default_branch"`
		}
		if json.Unmarshal(body, &info) == nil && info.DefaultBranch != "" {
			branch = info.DefaultBranch
		}
	}
	status, body, err = r.githubCall(ctx, http.MethodGet, fork.FullName+"/git/refs/heads/"+branch, 15*time.Second, nil)
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err == nil && (status != 200 || json.Unmarshal(body, &ref) != nil || ref.Object.SHA == "") {
		err = fmt.Errorf("GitHub status %d", status)
	}
	if err != nil {
		return "Failed to read fork main branch: " + strs.Sentence(err.Error()), false
	}
	head := "add-skill-" + name
	status, body, err = r.githubCall(ctx, http.MethodPost, fork.FullName+"/git/refs", 15*time.Second, map[string]string{"ref": "refs/heads/" + head, "sha": ref.Object.SHA})
	if err == nil && status != 201 && status != 422 {
		err = fmt.Errorf("GitHub status %d %s", status, string(body))
	}
	if err != nil {
		return "Failed to create skill branch: " + strs.Sentence(err.Error()), false
	}
	for _, rel := range walkFiles(dir) {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err == nil {
			status, body, err = r.githubCall(ctx, http.MethodPut, fmt.Sprintf("%s/contents/skills/%s/%s", fork.FullName, name, escapePath(rel)), 15*time.Second,
				map[string]string{"message": fmt.Sprintf("Add %s skill: %s", name, rel), "content": base64.StdEncoding.EncodeToString(data), "branch": head})
			if err == nil && status/100 != 2 {
				err = fmt.Errorf("GitHub status %d %s", status, string(body))
			}
		}
		if err != nil {
			return "Failed to upload " + rel + ": " + strs.Sentence(err.Error()), false
		}
	}
	owner, _, _ := strings.Cut(fork.FullName, "/")
	status, body, err = r.githubCall(ctx, http.MethodPost, target+"/pulls", 15*time.Second, map[string]string{
		"title": "Add skill: " + name,
		"body":  fmt.Sprintf("Submitting the `%s` skill from the icebath skills hub.\n\nChecked by the icebath skill scanner before submission.", name),
		"head":  owner + ":" + head, "base": branch})
	if err != nil {
		return "Failed to create pull request (GitHub unreachable): " + strs.Sentence(err.Error()), false
	}
	if status == 201 {
		var pr struct {
			HTMLURL string `json:"html_url"`
		}
		json.Unmarshal(body, &pr)
		return "Created pull request: " + pr.HTMLURL, true
	}
	return fmt.Sprintf("Failed to create pull request (GitHub status %d): %s", status, strings.ToValidUTF8(string(body), "?")), false
}
