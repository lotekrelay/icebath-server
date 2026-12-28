package references

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	githubconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/references/github/config"
	"github.com/lotekrelay/icebath-server/v2/internal/references/preview"
	"github.com/lotekrelay/icebath-server/v2/internal/terminal"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
	"github.com/lotekrelay/icebath-server/v2/pkg/proc"
)

// GitHub lookup settings.
const (
	githubAPI     = "https://api.github.com"
	githubAgent   = "icebath-pr-preview"
	githubTimeout = 8 * time.Second
	ghTimeout     = 10 * time.Second
	// githubWait is how long a lookup waits for one already in flight: at most two REST calls and one gh call.
	githubWait = 3*githubTimeout + ghTimeout
	// ghKeep is how long the gh command's sign-in, or its absence, is remembered per profile.
	ghKeep = 5 * time.Minute
	// bodyMost bounds a decoded GitHub answer.
	bodyMost = 4 << 20
	// numberMost is the largest pull request number GitHub issues.
	numberMost = 1<<31 - 1
)

// How long GitHub answers are cached. Open and draft pull requests change often, merged and closed pull requests rarely do, a missing one
// rarely appears within minutes, and failures retry soon.
const (
	githubActive  = 5 * time.Minute
	githubSettled = 30 * time.Minute
	githubMissing = 10 * time.Minute
)

// GitHub preview budgets: at most 600 lookups an hour of a signed-in profile's 5,000, and 30 an hour of the 60 GitHub allows one
// address without credentials, shared by every profile.
var (
	githubSigned = preview.Rate{Burst: 30, Refill: 10.0 / 60}
	githubAnon   = preview.Rate{Burst: 10, Refill: 1.0 / 120}
)

// Owner, repository and number checks. Logins are letters, digits and single inner hyphens, at most 39 characters. Repository names are
// letters, digits, dots, hyphens and underscores.
var (
	ownerShape = preview.Compiled(`^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*$`)
	repoShape  = preview.Compiled(`^[A-Za-z0-9._-]{1,100}$`)
)

// ghCredentials are the variables gh reads before its own sign-in. The process environment belongs to whoever started icebath, so they
// never reach a gh started for a profile. The profile's own tokens are read before gh runs.
var ghCredentials = []string{githubconfig.GHTokenEnv, githubconfig.GitHubTokenEnv, "GH_ENTERPRISE_TOKEN",
	"GITHUB_ENTERPRISE_TOKEN", "GH_CONFIG_DIR", "GH_HOST"}

// Failures a GitHub lookup answers with.
var (
	githubLimited = &preview.Failure{Kind: preview.Limited,
		Detail: "GitHub's rate limit was reached, so the pull request preview waits until it resets."}
	githubMissed = &preview.Failure{Kind: preview.Missing,
		Detail: "The pull request does not exist, or this profile's GitHub credentials cannot see it."}
	// publicMissed answers a lookup without credentials for a pull request that does not exist and for one in a private repository
	// alike, so the answer never tells the two apart.
	publicMissed = &preview.Failure{Kind: preview.Missing, Detail: "The pull request does not exist or is not in a public repository."}
	githubDown   = &preview.Failure{Kind: preview.Down, Detail: "GitHub could not be reached for the pull request preview. Try again later."}
)

// checkPull trims owner and repo and returns them when they form a valid pull request with number. Otherwise it returns an Invalid failure.
func checkPull(owner, repo string, number int64) (string, string, error) {
	owner, repo = strings.TrimSpace(owner), strings.TrimSpace(repo)
	switch {
	case len(owner) > 39 || !ownerShape().MatchString(owner):
		return "", "", &preview.Failure{Kind: preview.Invalid, Detail: "The repository owner is not a valid GitHub login."}
	case !repoShape().MatchString(repo) || repo == "." || repo == "..":
		return "", "", &preview.Failure{Kind: preview.Invalid, Detail: "The repository name is not a valid GitHub repository name."}
	case number < 1 || number > numberMost:
		return "", "", &preview.Failure{Kind: preview.Invalid, Detail: "The pull request number must be a whole number from 1 to 2147483647."}
	}
	return owner, repo, nil
}

// pull returns the record of owner/repo#number that cfg's profile can see. Credentials, in order: the profile's GH_TOKEN or GITHUB_TOKEN,
// the gh command's sign-in (remembered for five minutes), GitHub without credentials for public repositories, and gh itself when no token
// could be read but gh is installed, since its own credential store may still reach a private repository.
//
// With public set it returns the record that anyone can see. It asks GitHub without the profile's or gh's credentials, and the request
// counts against the shared budget for lookups without credentials. A private repository's pull request gives the same publicMissed answer
// as a missing pull request, so someone without access to the profile learns nothing about its private repositories and spends none of its
// quota. Public and profile lookups have separate cache entries, so an answer read with credentials never answers a public lookup.
func (p *pulls) pull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, public bool) (*record, error) {
	owner, repo, err := checkPull(owner, repo, number)
	if err != nil {
		return nil, err
	}
	key := cfg.Profile() + "\x00" + strings.ToLower(owner) + "/" + strings.ToLower(repo) + "#" + strconv.FormatInt(number, 10)
	missed := githubMissed
	if public {
		key, missed = "public\x00"+key, publicMissed
	}
	return p.records.Look(ctx, key, githubWait, githubDown, func(ctx context.Context, expired *record) (*record, *preview.Failure,
		time.Duration) {
		token := ""
		if !public {
			token = p.githubToken(ctx, cfg)
		}
		var raw rawPull
		err := p.fetchPull(ctx, cfg, owner, repo, number, token, public, &raw)
		if err == nil {
			found, ok := raw.record(owner, repo, number)
			if ok && public && found.Private {
				return nil, publicMissed, githubMissing
			}
			if ok {
				keep := githubActive
				if found.State == merged || found.State == closed {
					keep = githubSettled
				}
				return found, nil, keep
			}
			err = &preview.Upstream{}
		}
		u, _ := err.(*preview.Upstream)
		switch {
		case u == nil:
			return nil, githubDown, preview.ErrorKeep
		case u.Limited && expired != nil:
			// Never cached: the next lookup after the cooldown or refill goes upstream again.
			stale := *expired
			stale.Stale = true
			return &stale, nil, 0
		case u.Limited:
			return nil, githubLimited, 0
		case u.Status == 404:
			// GitHub answers 404 for a private repository the credentials cannot see.
			return nil, missed, githubMissing
		case u.Status == 401 || u.Status == 403:
			// Rejected credentials are retried soon, so a fixed token or sign-in takes effect quickly.
			return nil, missed, preview.ErrorKeep
		}
		return nil, githubDown, preview.ErrorKeep
	})
}

// githubKey returns the budget a lookup is charged to: the profile's own when it signs in, one shared budget otherwise, since GitHub's
// limit without credentials is per address.
func githubKey(cfg *config.Config, token string) (string, preview.Rate) {
	if token != "" {
		return "github\x00signed\x00" + cfg.Profile(), githubSigned
	}
	return "github\x00anon", githubAnon
}

// fetchPull runs one lookup, normally one upstream call, into raw. A second call follows only an answer that blames the credentials:
// a rejected (401) or denied (403) token is retried without it, and with no token a repository GitHub hides (404 or 403) is asked of
// gh, unless the lookup is public, which never reaches gh's credentials. Rate limits, server errors and network failures never fan out.
func (p *pulls) fetchPull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, token string, public bool,
	raw *rawPull) error {
	key, r := githubKey(cfg, token)
	if !p.budget.Admit(key, r) {
		return preview.LimitedFor(429, 0)
	}
	if token != "" {
		err := p.budget.Call(key, func() error { return p.restPull(ctx, cfg, owner, repo, number, token, raw) })
		u, ok := err.(*preview.Upstream)
		if !ok {
			return err
		}
		if u.Status == 401 && envToken(cfg) == "" {
			// A revoked gh sign-in: forget it so the next lookup asks gh again.
			p.tokens.forget(cfg.Profile())
		}
		if u.Status != 401 && !denied(u) {
			return err
		}
	}
	anon, anonRate := githubKey(cfg, "")
	if token != "" {
		// Charged to the signed-in budget above, the retry without credentials still stays inside the shared budget and cooldown.
		if !p.budget.Admit(anon, anonRate) {
			return preview.LimitedFor(429, 0)
		}
	} else if p.budget.Cooling(anon) {
		return preview.LimitedFor(429, 0)
	}
	err := p.budget.Call(anon, func() error { return p.restPull(ctx, cfg, owner, repo, number, "", raw) })
	if u, ok := err.(*preview.Upstream); ok && token == "" && !public && (u.Status == 404 || denied(u)) && ghPath(cfg) != "" {
		return p.budget.Call(anon, func() error { return ghPull(ctx, cfg, owner, repo, number, raw) })
	}
	return err
}

// denied reports whether u is a permission answer rather than a rate limit.
func denied(u *preview.Upstream) bool { return u.Status == 403 && !u.Limited }

// restPull asks GitHub's REST API for the pull request, with token in the Authorization header when it is set. The token never
// appears anywhere else: not in an error, a log line or a record.
func (p *pulls) restPull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, token string, raw *rawPull) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+"/repos/"+owner+"/"+repo+"/pulls/"+
		strconv.FormatInt(number, 10), nil)
	if err != nil {
		return &preview.Upstream{}
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", githubAgent)
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := httpx.Client(cfg.Getenv, githubTimeout).Do(request)
	if err != nil {
		return &preview.Upstream{}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		return &preview.Upstream{Status: response.StatusCode, Limited: githubLimitedAnswer(response.StatusCode, response.Header),
			Cool: githubCooldown(response.StatusCode, response.Header)}
	}
	if reserve, ok := githubReserve(response.Header); ok {
		key, _ := githubKey(cfg, token)
		p.budget.CoolFor(key, reserve)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, bodyMost)).Decode(raw); err != nil {
		return &preview.Upstream{}
	}
	return nil
}

// githubLimitedAnswer reports whether status and h are a rate-limit answer: 429, or 403 with Retry-After or no requests remaining.
func githubLimitedAnswer(status int, h http.Header) bool {
	return status == http.StatusTooManyRequests || status == http.StatusForbidden &&
		(h.Get("Retry-After") != "" || strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0")
}

// githubCooldown returns how long to stay away after a rate-limit answer. It uses Retry-After, or the time until X-RateLimit-Reset when
// Retry-After is missing, and clamps the result.
func githubCooldown(status int, h http.Header) time.Duration {
	if !githubLimitedAnswer(status, h) {
		return 0
	}
	if after, ok := httpx.RetryAfter(h.Get("Retry-After")); ok {
		return preview.Clamp(after)
	}
	return githubReset(h)
}

// githubReset returns the time until X-RateLimit-Reset (epoch seconds), clamped, or the shortest cooldown when it is absent.
func githubReset(h http.Header) time.Duration {
	reset, err := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 64)
	if err != nil {
		return preview.CoolLeast
	}
	return preview.Clamp(time.Until(time.Unix(0, int64(reset*float64(time.Second)))))
}

// githubReserve returns a cooldown once a successful answer leaves less than a tenth of the quota.
func githubReserve(h http.Header) (time.Duration, bool) {
	remaining, err1 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Remaining")), 64)
	limit, err2 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Limit")), 64)
	if err1 != nil || err2 != nil || limit <= 0 || remaining >= limit*preview.ReserveShare {
		return 0, false
	}
	return githubReset(h), true
}

// envToken returns the profile's own GH_TOKEN or GITHUB_TOKEN. Another profile's launch environment never answers.
func envToken(cfg *config.Config) string {
	for _, name := range []string{githubconfig.GHTokenEnv, githubconfig.GitHubTokenEnv} {
		if value, ok := cfg.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// githubToken returns the profile's token, or the gh command's sign-in for github.com, or "" when both are missing.
func (p *pulls) githubToken(ctx context.Context, cfg *config.Config) string {
	if token := envToken(cfg); token != "" {
		return token
	}
	return p.tokens.read(ctx, cfg.Profile(), func(ctx context.Context) string { return ghToken(ctx, cfg) })
}

// ghEnv returns the environment for a gh started for cfg's profile: the process environment without GitHub credentials or gh settings, plus
// the profile's own GH_CONFIG_DIR, so a profile never signs in as whoever started icebath.
func ghEnv(cfg *config.Config) map[string]string {
	env := maps.Clone(cfg.ProcessEnv())
	for name := range env {
		for _, credential := range ghCredentials {
			if strings.EqualFold(name, credential) {
				delete(env, name)
			}
		}
	}
	if dir, ok := cfg.LookupEnv("GH_CONFIG_DIR"); ok && strings.TrimSpace(dir) != "" {
		env["GH_CONFIG_DIR"] = strings.TrimSpace(dir)
	}
	env["GH_PROMPT_DISABLED"] = "1"
	return env
}

// ghPath returns the gh command icebath manages or finds on PATH, or "" when there is none.
func ghPath(cfg *config.Config) string {
	found, err := exec.LookPath(packages.Lookup(packages.GH, ghEnv(cfg)))
	if err != nil {
		return ""
	}
	return found
}

// ghRun runs gh with args for cfg's profile within the gh time limit and returns its output and whether it exited cleanly.
func ghRun(ctx context.Context, cfg *config.Config, args ...string) (stdout, stderr string, ok bool) {
	gh := ghPath(cfg)
	if gh == "" {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, args...)
	cmd.Env = proc.Environ(ghEnv(cfg))
	terminal.NewSession(cmd)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := terminal.SignalGroup(cmd.Process.Pid, true); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	return out.String(), errs.String(), err == nil
}

// ghToken returns the gh command's sign-in token for github.com, or "".
func ghToken(ctx context.Context, cfg *config.Config) string {
	out, _, ok := ghRun(ctx, cfg, "auth", "token", "--hostname", "github.com")
	if !ok {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(line)
}

// ghPull asks gh for the pull request on github.com, whatever host gh is set up for.
func ghPull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, raw *rawPull) error {
	out, errs, ok := ghRun(ctx, cfg, "api", "--hostname", "github.com", "repos/"+owner+"/"+repo+"/pulls/"+strconv.FormatInt(number, 10))
	if !ok {
		said := errs + out
		switch {
		case strings.Contains(said, "HTTP 429") || strings.Contains(strings.ToLower(said), "rate limit"):
			return preview.LimitedFor(429, preview.CoolLeast)
		case strings.Contains(said, "HTTP 404") || strings.Contains(said, "Not Found"):
			return &preview.Upstream{Status: 404}
		}
		return &preview.Upstream{}
	}
	if err := json.Unmarshal([]byte(out), raw); err != nil {
		return &preview.Upstream{}
	}
	return nil
}

// States of a pull request.
const (
	open   = "open"
	draft  = "draft"
	merged = "merged"
	closed = "closed"
)

// rawPull is the part of GitHub's pull request answer a record reads.
type rawPull struct {
	Title    string  `json:"title"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	Merged   bool    `json:"merged"`
	MergedAt *string `json:"merged_at"`
	Head     struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
			Private  bool   `json:"private"`
		} `json:"repo"`
	} `json:"base"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body      *string `json:"body"`
	HTMLURL   string  `json:"html_url"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
	Labels []struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	} `json:"labels"`
	Additions    *int64 `json:"additions"`
	Deletions    *int64 `json:"deletions"`
	ChangedFiles *int64 `json:"changed_files"`
	UpdatedAt    string `json:"updated_at"`
}

// record is what icebath keeps of a pull request: its typed form, and what only its card and its reference show.
type record struct {
	preview.PullRequest
	assignees []string
	labels    []preview.Label
	// body is the description, at most preview.BodyMost characters.
	body string
}

// record normalizes raw, or reports false when GitHub's answer has no title.
func (raw *rawPull) record(owner, repo string, number int64) (*record, bool) {
	title := strings.TrimSpace(raw.Title)
	if title == "" {
		return nil, false
	}
	state := open
	switch {
	case raw.Merged || raw.MergedAt != nil && *raw.MergedAt != "":
		state = merged
	case strings.EqualFold(raw.State, "closed"):
		state = closed
	case raw.Draft:
		state = draft
	}
	if canonOwner, canonRepo, ok := strings.Cut(raw.Base.Repo.FullName, "/"); ok && canonOwner != "" && canonRepo != "" {
		owner, repo = canonOwner, canonRepo
	}
	out := &record{PullRequest: preview.PullRequest{Owner: owner, Repo: repo, Number: number, Title: title, State: state, Draft: raw.Draft,
		Merged: state == merged, HeadRef: raw.Head.Ref, BaseRef: raw.Base.Ref, Author: raw.User.Login, Private: raw.Base.Repo.Private,
		Additions: raw.Additions, Deletions: raw.Deletions, ChangedFiles: raw.ChangedFiles, UpdatedAt: raw.UpdatedAt,
		URL: "https://github.com/" + owner + "/" + repo + "/pull/" + strconv.FormatInt(number, 10)}}
	if raw.HTMLURL != "" {
		out.URL = raw.HTMLURL
	}
	for _, assignee := range raw.Assignees {
		if assignee.Login != "" {
			out.assignees = append(out.assignees, assignee.Login)
		}
	}
	for _, label := range raw.Labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			out.labels = append(out.labels, preview.Label{Name: name, Color: preview.Color(label.Color)})
		}
	}
	if raw.Body != nil {
		out.Excerpt, out.body = preview.Excerpt(*raw.Body), preview.Head(*raw.Body, preview.BodyMost)
	}
	return out, true
}

// card returns the card that shows r.
func (r *record) card() *preview.Card {
	name := target(r.Owner, r.Repo, r.Number)
	out := &preview.Card{Kind: "pull_request", KindTitle: "Pull request", Target: name, Name: name, Title: r.Title, Author: r.Author,
		Assignees: r.assignees, Labels: r.labels, Excerpt: r.Excerpt, Body: r.body, URL: r.URL, Private: r.Private, UpdatedAt: r.UpdatedAt,
		Stale: r.Stale}
	switch r.State {
	case merged:
		out.State, out.Stage = "Merged", preview.Done
	case closed:
		out.State, out.Stage = "Closed", preview.Dropped
	case draft:
		out.State, out.Stage = "Draft", preview.Draft
	default:
		out.State, out.Stage = "Open", preview.Active
	}
	if r.HeadRef != "" {
		out.Facts = append(out.Facts, preview.Fact{Name: "head_branch", Title: "From branch", Value: r.HeadRef})
	}
	if r.BaseRef != "" {
		out.Facts = append(out.Facts, preview.Fact{Name: "base_branch", Title: "Into branch", Value: r.BaseRef})
	}
	for _, count := range []struct {
		name, title string
		number      *int64
	}{{"additions", "Lines added", r.Additions}, {"deletions", "Lines removed", r.Deletions},
		{"changed_files", "Files changed", r.ChangedFiles}} {
		if count.number != nil {
			out.Facts = append(out.Facts, preview.Fact{Name: count.name, Title: count.title, Value: strconv.FormatInt(*count.number, 10),
				Number: count.number})
		}
	}
	return out
}

// token is a remembered gh sign-in, or "" when gh was not signed in.
type token struct {
	value string
	at    time.Time
}

// tokenFlight is a gh sign-in read in progress. The profile's other lookups wait for it.
type tokenFlight struct {
	done  chan struct{}
	value string
}

// tokens remembers the gh sign-in per profile. Its lock guards only the maps. gh runs outside it, so one profile's slow gh never holds up
// another profile's lookup, and one profile's concurrent lookups share a single gh run.
type tokens struct {
	mu      sync.Mutex
	known   map[string]token
	flights map[string]*tokenFlight
}

// read returns the remembered sign-in of profile, or runs ask once for every concurrent caller and remembers its answer.
func (t *tokens) read(ctx context.Context, profile string, ask func(ctx context.Context) string) string {
	t.mu.Lock()
	if known, ok := t.known[profile]; ok && time.Since(known.at) < ghKeep {
		t.mu.Unlock()
		return known.value
	}
	if f, ok := t.flights[profile]; ok {
		t.mu.Unlock()
		timer := time.NewTimer(2 * ghTimeout)
		defer timer.Stop()
		select {
		case <-f.done:
			return f.value
		case <-timer.C:
			return ""
		case <-ctx.Done():
			return ""
		}
	}
	f := &tokenFlight{done: make(chan struct{})}
	t.flights[profile] = f
	t.mu.Unlock()
	value := ask(context.WithoutCancel(ctx))
	t.mu.Lock()
	if t.flights[profile] == f {
		delete(t.flights, profile)
		t.known[profile] = token{value: value, at: time.Now()}
	}
	t.mu.Unlock()
	f.value = value
	close(f.done)
	return value
}

// forget drops the remembered sign-in of profile.
func (t *tokens) forget(profile string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.known, profile)
}
